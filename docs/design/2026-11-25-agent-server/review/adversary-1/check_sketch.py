#!/usr/bin/env python3
"""Mechanical cross-checks of the sketch files against each other and the prose.
Reads the design directory, writes nothing. Run: python3 -I check_sketch.py <design-dir>
"""
import re
import sys

D = sys.argv[1].rstrip("/")
F = {n: open(D + "/" + n, encoding="utf-8").read().split("\n") for n in (
    "sketch/domain.go", "sketch/server.go", "sketch/adapter_protocol.go", "sketch/runner.go",
    "examples/usage.sh", "examples/values.yaml", "rationale.md", "module-map.md")}


def grep(name, pat):
    return [(i + 1, l.strip()) for i, l in enumerate(F[name]) if re.search(pat, l)]


def show(name, pat, limit=6):
    hits = grep(name, pat)
    for n, l in hits[:limit]:
        print("    %s:%d: %s" % (name, n, l[:170]))
    return hits


def struct(name, typ):
    """return [(field names, type, tag, line)] of a Go struct in the sketch"""
    lines = F[name]
    start = None
    for i, l in enumerate(lines):
        if re.match(r"\s*(type\s+)?%s\s+struct\s*\{" % typ, l):
            start = i
            one = re.match(r".*struct\s*\{(.*)\}\s*(//.*)?$", l)
            if one and one.group(1).strip():
                body = one.group(1).strip()
                m = re.match(r"([\w, ]+?)\s+(\S+)$", body)
                return [(m.group(1), m.group(2), "", i + 1)]
            break
    out = []
    if start is None:
        return out
    for j in range(start + 1, len(lines)):
        l = lines[j].split("//")[0].rstrip()
        if l.strip() == "}":
            break
        m = re.match(r"\s*([A-Z][\w, ]*?)\s+([\w\.\*\[\]]+)\s*(`[^`]*`)?\s*$", l)
        if m:
            out.append((m.group(1), m.group(2), m.group(3) or "", j + 1))
    return out


def tags(fields):
    return [re.search(r'json:"([^",]+)', t).group(1) for _, _, t, _ in fields if 'json:"' in t]


print("=" * 78)
print("CHECK 1  wire formats carry no time, but the projections need per-event times")
ev = tags(struct("sketch/adapter_protocol.go", "Event"))
fr = tags(struct("sketch/runner.go", "FromRunner"))
tr = tags(struct("sketch/runner.go", "ToRunner"))
cmd = tags(struct("sketch/adapter_protocol.go", "Command"))
print("  adapter.Event json fields :", ev)
print("  runner.FromRunner fields  :", fr)
timeish = [t for t in ev + fr if re.search(r"(^|_)(at|ts|time|started|ended|timestamp)(_|$)", t)]
print("  time-like fields on the pod->server path:", timeish)
need = []
for typ in ("Step", "ToolCall", "Span", "Event"):
    for names, ty, _, ln in struct("sketch/domain.go", typ):
        if ty == "time.Time":
            need.append("%s.%s (domain.go:%d)" % (typ, names, ln))
print("  time.Time fields the server must fill from those events:", need)
show("sketch/runner.go", r"keeps them on disk until the server acks|replay spooled")
show("rationale.md", r"디스크에 쌓았다가 다시 보낸다")
show("examples/usage.sh", r"durations")
print("  VERDICT:", "CONTRADICTION - no clock travels with a spooled event" if not timeish and need else "ok")

print("=" * 78)
print("CHECK 2  how a changed model / instructions reaches a running pod")
print("  AgentPatch fields         :", [n for n, _, _, _ in struct("sketch/server.go", "AgentPatch")])
print("  adapter.Command fields    :", cmd)
print("  runner.ToRunner fields    :", tr)
show("sketch/runner.go", r'Type\s+string.*"turn"')
show("sketch/adapter_protocol.go", r"FACTORY_MODEL|FACTORY_INSTRUCTIONS_FILE")
show("sketch/runner.go", r"Config comes from")
plan = [n for n, _, _, _ in struct("sketch/domain.go", "Plan")]
print("  domain.Plan fields        :", plan)
show("sketch/domain.go", r"StartPods\s|StopPods\s")
show("sketch/domain.go", r"AlwaysOn PodMode")
show("rationale.md", r"Reloader")
show("rationale.md", r"지시문을 바꾸고 다시 물으면")
carriers = [t for t in cmd + tr if t in ("model", "instructions", "config")]
print("  message fields that can carry model/instructions to a live pod:", carriers)
print("  Plan fields that restart a pod that is up and not idle        :",
      [p for p in plan if re.search(r"Restart|Replace|Recreate", p)])
print("  VERDICT:", "CONTRADICTION - no path" if not carriers else "ok")

print("=" * 78)
print("CHECK 3  'exactly one' / 'never both' stated in comments vs the types")
for name, pat in (("sketch/server.go", r"exactly one field is set|never both"),
                  ("sketch/domain.go", r"Exactly one variant|set when From is an agent")):
    show(name, pat)
wr = struct("sketch/server.go", "WaitResult")
print("  WaitResult fields:", [(n, t) for n, t, _, _ in wr])
ptr = [n for n, t, _, _ in wr if t.startswith("*")]
combos = [(a, b) for a in ("nil", "set") for b in ("nil", "set")]
legal = [c for c in combos if c.count("set") == 1]
print("  value space of (%s): %d combinations, %d legal -> %d illegal states representable: %s" % (
    ", ".join(ptr), len(combos), len(legal), len(combos) - len(legal), [c for c in combos if c not in legal]))
sp = grep("sketch/server.go", r"^\s*Spawn\(")
print("  Spawn signature:", sp[0][1])
print("  -> (*Agent, *Approval) is the same 2-pointer product; (nil,nil,nil) and (set,set,nil) representable")
tu = {n: t for n, t, _, _ in struct("sketch/domain.go", "Turn")}
print("  Turn.From: %s, Turn.ParentTurn: %s -> independent fields; From=human with ParentTurn set, or From=agent with nil, representable"
      % (tu.get("From"), tu.get("ParentTurn")))
print("  closed-interface style used elsewhere in the same file:",
      [l for _, l in grep("sketch/domain.go", r"^type \w+ interface\{ is")])

print("=" * 78)
print("CHECK 4  `factory ask` twice 'continues the conversation' vs Service.Send")
show("examples/usage.sh", r"conversation continues")
show("sketch/server.go", r'session == ""')
svc_start = [i for i, l in enumerate(F["sketch/server.go"]) if l.startswith("type Service interface")][0]
svc_end = [i for i, l in enumerate(F["sketch/server.go"]) if i > svc_start and l.startswith("}")][0]
methods = [re.match(r"\s*(\w+)\(", l).group(1) for l in F["sketch/server.go"][svc_start:svc_end] if re.match(r"\s*[A-Z]\w+\(", l)]
print("  Service methods:", methods)
sess = [l.strip() for l in F["sketch/server.go"][svc_start:svc_end] if re.match(r"\s*[A-Z]\w+\(", l) and re.search(r"\)\s*\(?.*Session", l.split(")", 1)[1] if ")" in l else "")]
print("  Service methods that return a Session or a list of sessions:", sess)
flags = sorted(set(re.findall(r"(?<=\s)--[a-z][a-z-]*", "\n".join(F["examples/usage.sh"]))))
print("  CLI flags used anywhere in usage.sh:", flags)
print("  VERDICT:", "CONTRADICTION - second `ask` passes no session, Send(\"\") starts a new one, and no API lists sessions"
      if not sess and "--session" not in flags else "ok")

print("=" * 78)
print("CHECK 5  after WaitTurn hands an approval to the lead, how does the lead get the child's answer")
show("sketch/server.go", r"decide it, then wait again")
show("examples/usage.sh", r"as the result of its `factory ask`")
verbs = set()
for l in F["examples/usage.sh"]:
    m = re.match(r"\s*factory\s+([a-z-]+)(\s+(create|ls|add|open))?", l.split("#")[0])
    if m:
        verbs.add((m.group(1) + " " + (m.group(3) or "")).strip())
m = re.search(r"\(([a-z/]+)\)", [l for _, l in grep("sketch/adapter_protocol.go", r"FACTORY_SERVER_URL")][0])
verbs |= set(m.group(1).split("/"))
print("  every CLI verb in usage.sh + adapter_protocol.go:", sorted(verbs))
show("rationale.md", r"usage.sh` 가 전체다")
print("  verbs that wait on an existing turn (wait/resume/result):", sorted(v for v in verbs if re.search(r"wait|resume|result", v)))
print("  `ask` = Send (creates a NEW turn) + WaitTurn -> re-running it does not re-wait the first turn")
print("  VERDICT:", "GAP - the anti-deadlock return path drops the original answer on the CLI as sketched"
      if not [v for v in verbs if re.search(r"wait|resume|result", v)] else "ok")

print("=" * 78)
print("CHECK 6  who sends the approval 'message' turn to a lead that is not waiting")
show("sketch/server.go", r"else through a turn")
show("rationale.md", r"아니면 메시지로 \|")
show("sketch/domain.go", r"From\s+Principal|agent AgentID // empty|ServerTurnInput")
ctors = [l for _, l in grep("sketch/domain.go", r"^func \w+Principal\(")]
print("  Principal constructors:", [re.match(r"func (\w+)", c).group(1) for c in ctors])
show("sketch/domain.go", r"Agent: target is itself")
print("  candidates for Turn.From of that turn: UserPrincipal (the human did not send it), AgentPrincipal(requester)")
print("  (a child writing to its parent: CanAct allows only strict descendants). No third variant exists.")

print("=" * 78)
print("CHECK 7  one owner per piece of state: Login.MaxPods")
show("sketch/domain.go", r"MaxPods int")
show("sketch/server.go", r"MaxPods int")
show("module-map.md", r"하네스 등록, 한도")
show("sketch/server.go", r"Called at start and when the file changes")
snap = [n for n, _, _, _ in struct("sketch/domain.go", "Snapshot")]
print("  domain.Snapshot fields (all Schedule can see):", snap)
print("  harness manifest visible to Schedule:", [s for s in snap if re.search(r"Harness|Config", s)])
print("  VERDICT:", "TWO OWNERS - Schedule can only read the copy stored on the Login row"
      if not [s for s in snap if re.search(r"Harness|Config", s)] else "ok")

print("=" * 78)
print("CHECK 8  stale / contradicting statements")
show("sketch/domain.go", r'ServerAgentDeleted')
show("sketch/domain.go", r"No timer is involved")
show("rationale.md", r"타이머 없음")
print("  -- Parent / lead / creator")
show("sketch/domain.go", r"Parent\s+\*AgentID // nil")
show("rationale.md", r"^리드 = ")
show("examples/usage.sh", r"create builder --parent lead")
print("  -- pi adapter language vs 'depends only on proto/adapter' (a Go package)")
show("examples/values.yaml", r'adapter: \["node"')
show("module-map.md", r"`harness/pi` 는 `proto/adapter` 만 본다")
show("sketch/adapter_protocol.go", r"^package adapter|only thing a plugin author")
show("rationale.md", r"pi 어댑터는 pi의 SDK를 직접")
