# The loop's pass is not one step: it reads Connected, runs Schedule, reads
# RunningTurns, and only then Tells. Anything can happen in between, so a Tell
# can carry state that is older than the store, also onto a connection that
# replaced the one the pass saw (Quench, PR #38 r2).
# This check reuses the rules of sync.py and replaces its one-step "tell" and
# "dispatch" with the four steps of a pass.
#   python3 -I stale.py [turns=2] [byrun|byconn] [variant of sync.py, e.g. nodedupe: must FAIL]
#     byrun    Tell lands on whatever connection the run has now   (PR #38 today)
#     byconn   Tell lands only on the connection the pass saw      (the proposed conn id)
# Besides the properties of sync.py it reports whether "the runner starts a
# turn whose abort is already committed" can happen, and how a Running turn
# with an abort request can end (sync.py: the first turn_end stored decides).
import sys, os
from collections import deque
src = open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "sync.py")).read()
argv, sys.argv = sys.argv, [sys.argv[0]] + sys.argv[1:2] + sys.argv[3:4]   # sync.py reads the turn count and its own variant
exec(src.split("\nseen = {init()}")[0])                            # its rules, not its main loop
MODE = argv[2] if len(argv) > 2 else "byrun"
# state: (core, pass, gen). pass: None | ("c", gen) saw the connection | ("s", gen) after Schedule
# | ("t", gen, want) after RunningTurns. gen counts connections of the run.
def start(): return (init(), None, 0)
def step(s, repair=False):
    core, p, gen = s
    db, ab, conn, told, chan, recv, run, stopping, spool, acked, starts, bud = core
    out = []
    for name, y in good(core):
        if name in ("tell", "dispatch"): continue                  # the pass does these, below
        out.append((name, (y, p, gen + 1 if name == "reconnect" else gen)))
    rt = running_turn(db)
    want = None if rt is None else (("stop", rt) if ab else ("turn", rt))
    if p is None and conn:
        if not repair or (rt is None and Q in db) or (want is not None and want != told):
            out.append(("pass:connected", (core, ("c", gen), gen)))
    elif p is not None and p[0] == "c":                             # Schedule, one transaction, fresh rows
        if rt is None and Q in db:
            i = db.index(Q)
            out.append(("pass:dispatch", ((setdb(db, i, R), False) + core[2:], ("s", p[1]), gen)))
        else:
            out.append(("pass:schedule", (core, ("s", p[1]), gen)))
    elif p is not None and p[0] == "s":                             # RunningTurns
        out.append(("pass:running", (core, None if want is None else ("t", p[1], want), gen)))
    elif p is not None:                                             # Tell
        _, saw, w = p
        lands = conn and (MODE == "byrun" or saw == gen)
        if lands and told != w:
            out.append(("pass:tell", ((db, ab, conn, w, chan + (w,)) + core[5:], None, gen)))
        else:
            out.append(("pass:tell-nothing", (core, None, gen)))
    if not repair:
        for name, y in bad(core):
            out.append((name, (y, None if name == "run-ends" else p, gen)))   # Tell is keyed by run
    return out
def settle(s):
    seen = {s}; q = deque([s]); ends = []
    while q:
        x = q.popleft()
        c = x[0]
        # worst case, as in sync.py: the adapter of an aborted turn never finishes on its own
        nx = [(n, y) for n, y in step(x, repair=True) if not (n in ("finish", "finish-late") and c[1] and c[6] == running_turn(c[0]))]
        if not nx: ends.append(x)
        for _, y in nx:
            if y not in seen: seen.add(y); q.append(y)
    return ends
seen = {start()}; q = deque([start()]); parent = {start(): None}; problems = []; late = None; stale = [None, None]
ended = {}  # how a Running turn with an abort request ended -> the first path found
def trace(s):
    out = []
    while parent[s]: out.append(parent[s][0]); s = parent[s][1]
    return " > ".join(reversed(out))
while q:
    s = q.popleft()
    db, ab, conn, told, chan, recv, run, stopping, spool, acked, starts, bud = s[0]
    if max(starts) > 1: problems.append(("a turn started twice", s))
    if run is not None and db[run] != R: problems.append(("the runner runs a turn the server has ended", s))
    if len({t for t, _ in spool}) != len(spool): problems.append(("two turn_end records for one turn", s))
    if late is None and chan and chan[0][0] == "turn" and chan[0][1] not in recv and ab and db[chan[0][1]] == R:
        late = s
    p = s[1]
    if p is not None and p[0] == "t" and p[2][0] == "turn" and ab and conn and told != p[2] and db[p[2][1]] == R:
        if (MODE == "byrun" or p[1] == s[2]) and stale[0] is None: stale[0] = s      # same connection as the pass saw
        if p[1] != s[2] and MODE == "byrun" and stale[1] is None: stale[1] = s        # a newer connection
    try:
        nxt = step(s)
    except Violation as v:
        problems.append((str(v), s)); continue
    for name, y in nxt:
        rt = running_turn(db)
        if rt is not None and ab and y[0][0][rt][0] == "D" and y[0][0][rt] not in ended:
            ended[y[0][0][rt]] = trace(s) + " > " + name
        if y not in seen:
            seen.add(y); parent[y] = (name, s); q.append(y)
for s in list(seen):
    try:
        for e in settle(s):
            if any(x[0] != "D" for x in e[0][0]): problems.append(("a turn never ends", s)); break
            if e[0][6] is not None: problems.append(("the runner keeps running", s)); break
    except Violation as v:
        problems.append((str(v), s))
print(f"tell={MODE} turns={N} states={len(seen)} problems={len(problems)}")
shown = set()
for what, s in problems:
    if what not in shown:
        shown.add(what); print(" ", what, "| shortest path:", trace(s))
for i, what in enumerate(("the pass Tells `turn T` after T's abort committed", "the same, onto a connection newer than the one the pass saw")):
    print("  " + what + ":", "cannot happen" if stale[i] is None else "happens | shortest path: " + trace(stale[i]) + " > pass:tell")
for k, what in (("Da", "aborted"), ("Dc", "completed"), ("Df", "failed")):
    print(f"  a Running turn with an abort request ends {what}:", "cannot happen" if k not in ended else "happens | shortest path: " + ended[k])
print("  the runner is about to start a turn whose abort is committed:",
      "cannot happen" if late is None else "happens | shortest path: " + trace(late) + " > runner-read")
