# Exhaustive check of the dispatch/sync protocol of the L sketch (2nd version:
# a Running turn is ended only by its runner's turn_end or by the end of its
# pod run; abort of a Running turn is a request).
# One agent, N turns, pod runs one after another. Every interleaving of the
# actions is explored; then from every reachable state only repair actions run
# to a fixpoint, and nothing may be stuck.
#   python3 -I sync.py [turns=2] [variant=sketch]
# variants that must FAIL: nodedupe, noghostend, abortatonce
import sys
from collections import deque
N = int(sys.argv[1]) if len(sys.argv) > 1 else 2
VARIANT = sys.argv[2] if len(sys.argv) > 2 else "sketch"
Q, R = "Q", "R"
# db: per turn Q, R, or done with its outcome: "Dc" completed, "Da" aborted, "Df" failed.
# ab: the Running turn has an abort request.
# conn, told: the connection and the last state told on it (None = nothing).
# chan: commands in flight. recv: turn ids the runner received in this pod run (on disk).
# run, stopping: the turn the runner runs, and whether it is ending it.
# spool/acked: turn_end records of this run as (turn, outcome), and how many the server acked.
# An abort is a request: the first turn_end the server stores decides the outcome, whatever it says.
# starts: how often each turn was started. bud: budget of (drops, aborts, runner restarts, run ends).
def init():
    return (tuple([Q]*N), False, False, None, (), frozenset(), None, False, (), 0, tuple([0]*N), (2, 2, 1, 1))
def setdb(db, i, v): return db[:i] + (v,) + db[i+1:]
def running_turn(db):
    r = [i for i, s in enumerate(db) if s == R]
    assert len(r) <= 1, "two running turns in the db"
    return r[0] if r else None
class Violation(Exception): pass
def good(s):
    db, ab, conn, told, chan, recv, run, stopping, spool, acked, starts, bud = s
    out = []
    if not conn:
        return [("reconnect", (db, ab, True, None, (), recv, run, stopping, spool, acked, starts, bud))]
    rt = running_turn(db)
    # one scheduling step: dispatch the oldest queued turn when none runs (needs a connected pod)
    if rt is None and Q in db:
        i = db.index(Q)
        out.append(("dispatch", (setdb(db, i, R), False, conn, told, chan, recv, run, stopping, spool, acked, starts, bud)))
    # tell the connection the desired state, once
    if rt is not None:
        want = ("stop", rt) if ab else ("turn", rt)
        if told != want:
            out.append(("tell", (db, ab, conn, want, chan + (want,), recv, run, stopping, spool, acked, starts, bud)))
    # the runner reads a command
    if chan:
        (kind, t), rest = chan[0], chan[1:]
        nrecv, nrun, nstop, nspool, nstarts = recv, run, stopping, spool, starts
        if kind == "turn":
            if VARIANT == "nodedupe" or t not in recv:
                if run is not None and run != t:
                    raise Violation("a turn command arrived while another turn runs")
                nrecv, nrun, nstop = recv | {t}, t, False
                nstarts = starts[:t] + (starts[t]+1,) + starts[t+1:]
        else:  # stop t
            if run == t:
                nstop = True
            elif t not in recv and VARIANT != "noghostend":
                nrecv, nspool = recv | {t}, spool + ((t, "a"),)  # never started: the runner ends it itself
        out.append(("runner-read", (db, ab, conn, told, rest, nrecv, nrun, nstop, nspool, acked, nstarts, bud)))
    # the turn ends: by itself (completed), or because the runner stopped it (aborted). An adapter
    # that was told to stop may still finish first: its turn_end says completed.
    if run is not None:
        for name, o in ((("stopped", "a"), ("finish-late", "c")) if stopping else (("finish", "c"),)):
            out.append((name, (db, ab, conn, told, chan, recv, None, False, spool + ((run, o),), acked, starts, bud)))
    # one spooled turn_end is stored (the turn ends in the same transaction) and acked
    if acked < len(spool):
        t, o = spool[acked]
        ndb, nab = (setdb(db, t, "D" + o), False) if db[t] == R else (db, ab)
        out.append(("deliver", (ndb, nab, conn, told, chan, recv, run, stopping, spool, acked + 1, starts, bud)))
    return out
def bad(s):
    db, ab, conn, told, chan, recv, run, stopping, spool, acked, starts, (drops, aborts, restarts, ends) = s
    out = []
    rt = running_turn(db)
    if conn and drops:  # connection drop or server restart
        out.append(("drop", (db, ab, False, None, (), recv, run, stopping, spool, acked, starts, (drops-1, aborts, restarts, ends))))
        if acked < len(spool):  # stored, but the ack is lost with the connection
            t, o = spool[acked]
            ndb, nab = (setdb(db, t, "D" + o), False) if db[t] == R else (db, ab)
            out.append(("store-then-drop", (ndb, nab, False, None, (), recv, run, stopping, spool, acked, starts, (drops-1, aborts, restarts, ends))))
    if aborts:
        for i, st in enumerate(db):
            if st == Q:
                out.append((f"abort-queued{i}", (setdb(db, i, "Da"), ab, conn, told, chan, recv, run, stopping, spool, acked, starts, (drops, aborts-1, restarts, ends))))
            elif st == R and not ab:
                if VARIANT == "abortatonce":
                    out.append((f"abort-running{i}", (setdb(db, i, "Da"), False, conn, told, chan, recv, run, stopping, spool, acked, starts, (drops, aborts-1, restarts, ends))))
                else:
                    out.append((f"abort-running{i}", (db, True, conn, told, chan, recv, run, stopping, spool, acked, starts, (drops, aborts-1, restarts, ends))))
    if restarts:  # the runner process restarts inside the pod run: a received turn without turn_end gets one
        nspool = spool + ((run, "a" if stopping else "f"),) if run is not None else spool  # R3
        out.append(("runner-restart", (db, ab, conn, told, chan, recv, None, False, nspool, acked, starts, (drops, aborts, restarts-1, ends))))
    if ends:  # the pod run ends (operator, lost-run deadline, abort deadline): its Running turn ends with it; a new run starts empty
        ndb = setdb(db, rt, "Da" if ab else "Df") if rt is not None else db
        out.append(("run-ends", (ndb, False, False, None, (), frozenset(), None, False, (), 0, starts, (drops, aborts, restarts, ends-1))))
    return out
def settle(s):
    seen = {s}; q = deque([s]); ends = []
    while q:
        x = q.popleft()
        # Worst case for "every turn ends": the adapter of an aborted turn never finishes on its
        # own, so the protocol has to stop it. (Finishing on its own is explored above, and allowed.)
        nx = [(n, y) for n, y in good(x) if not (n in ("finish", "finish-late") and x[1] and x[6] == running_turn(x[0]))]
        if not nx: ends.append(x)
        for _, y in nx:
            if y not in seen: seen.add(y); q.append(y)
    return ends
seen = {init()}; q = deque([init()]); parent = {init(): None}; problems = []
ended = {}  # how a Running turn with an abort request ended -> the first path found
def note_end(s, name, y):
    rt = running_turn(s[0])
    if rt is not None and s[1] and y[0][rt][0] == "D" and y[0][rt] not in ended:
        ended[y[0][rt]] = trace(s) + " > " + name
def report_ends():
    names = {"Dc": "completed", "Da": "aborted", "Df": "failed"}
    for k in ("Da", "Dc", "Df"):
        print(f"  a Running turn with an abort request ends {names[k]}:", "cannot happen" if k not in ended else "happens | shortest path: " + ended[k])
def trace(s):
    out = []
    while parent[s]: out.append(parent[s][0]); s = parent[s][1]
    return " > ".join(reversed(out))
while q:
    s = q.popleft()
    db, ab, conn, told, chan, recv, run, stopping, spool, acked, starts, bud = s
    if max(starts) > 1: problems.append(("a turn started twice", s))
    if run is not None and db[run] != R: problems.append(("the runner runs a turn the server has ended", s))
    if len({t for t, _ in spool}) != len(spool): problems.append(("two turn_end records for one turn", s))
    try:
        nxt = good(s) + bad(s)
    except Violation as v:
        problems.append((str(v), s)); continue
    for name, y in nxt:
        note_end(s, name, y)
        if y not in seen:
            seen.add(y); parent[y] = (name, s); q.append(y)
for s in list(seen):
    try:
        for e in settle(s):
            if any(x[0] != "D" for x in e[0]): problems.append(("a turn never ends", s)); break
            if e[6] is not None: problems.append(("the runner keeps running", s)); break
    except Violation as v:
        problems.append((str(v), s))
print(f"variant={VARIANT} turns={N} states={len(seen)} problems={len(problems)}")
shown = set()
for what, s in problems:
    if what not in shown:
        shown.add(what); print(" ", what, "| shortest path:", trace(s))
report_ends()
