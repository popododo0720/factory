import re, sys, os
D = sys.argv[1]; rd = lambda p: open(os.path.join(D, p), encoding="utf-8").read()
srv, dom, use, mm, rat = rd("sketch/server.go"), rd("sketch/domain.go"), rd("examples/usage.sh"), rd("module-map.md"), rd("rationale.md")
def show(label, text, pat):
    for i, l in enumerate(text.splitlines(), 1):
        if re.search(pat, l): print(f"  {label}:{i}: {l.strip()}")
print("[A] harness state owner")
show("server.go", srv, r"CRUD for .*harnesses|registered in ONE place|no API or CLI")
show("module-map.md", mm, r"^\| 하네스 등록")
print("[B] agent deletion reasons")
show("domain.go", dom, r"ServerAgentDeleted")
show("domain.go", dom, r"No timer is involved")
show("rationale.md", rat, r"타이머 없음")
print("[C] context_change trust label")
show("domain.go", dom, r"SourceServer: written by the server about its own actions|cannot forge these|ServerContextChange")
show("adapter_protocol.go", rd("sketch/adapter_protocol.go"), r"context: the full system prompt")
print("[D] usage.sh agents and login group (Grants.LoginGroup \"\" = no login; child grants subset of creator)")
cmds = re.sub(r"\\\n", " ", use)
for l in cmds.splitlines():
    m = re.match(r"\s*factory (agent create|spawn|run) (\S+)", l)
    if m: print(f"  {m.group(2):13} login-group={(re.search(r'--login-group (\S+)', l) or [None,'<none>'])[1]}")
show("domain.go", dom, r'LoginGroup string')
