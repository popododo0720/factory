import re, sys
vals = open(sys.argv[1]).read(); sdk = open(sys.argv[2]).read(); readme = open(sys.argv[3]).read()
mp = re.search(r"mountPath:\s*(\S+)", vals).group(1)
print("values.yaml pi login mountPath:", mp, "(shared by every pi pod of the group; maxPods unlimited)")
blk = sdk[sdk.index("`agentDir` is used by"):]; blk = blk[:blk.index("\n\n", 30)]
print("pi 0.83.0 docs/sdk.md:\n" + blk)
for pat in [r".*extensions are loaded by the `ResourceLoader`.*", r".*~/.pi/agent/SYSTEM.md.*", r"Sessions auto-save to .*"]:
    m = re.search(pat, sdk + readme, re.I); print(" >", m.group(0).strip())
print("=> mount", mp, "== pi agentDir ~/.pi/agent:", mp.endswith("/.pi/agent"))
