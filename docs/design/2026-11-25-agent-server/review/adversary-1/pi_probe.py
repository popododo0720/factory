#!/usr/bin/env python3
"""Probe of the real pi 0.83.0 artifacts the design cites. Fetches with curl
into a separate data directory and prints the lines that matter.
Run: python3 -I /tmp/interrogate-1/pi_probe.py /tmp/interrogate-1/dl /path/to/design
"""
import os
import re
import subprocess
import sys

DL, DESIGN = sys.argv[1], sys.argv[2].rstrip("/")
CA = "https://unpkg.com/@earendil-works/pi-coding-agent@0.83.0/"
URLS = {
    "ca_sdk.md": CA + "docs/sdk.md",
    "ca_extensions.md": CA + "docs/extensions.md",
    "ca_providers.md": CA + "docs/providers.md",
    "ca_README.md": CA + "README.md",
    "ca_config.js": CA + "dist/config.js",
    "ca_auth-storage.js": CA + "dist/core/auth-storage.js",
    "ca_resolve-config-value.js": CA + "dist/core/resolve-config-value.js",
    "plf_README.md": "https://unpkg.com/proper-lockfile@4.1.2/README.md",
}
os.makedirs(DL, exist_ok=True)
for name, url in URLS.items():
    out = os.path.join(DL, name)
    code = subprocess.run(["curl", "-sS", "-L", "--max-time", "30", "-o", out, "-w", "%{http_code}", url],
                          capture_output=True, text=True).stdout
    print("fetched %s -> HTTP %s, %d bytes" % (url, code, os.path.getsize(out)))


def lines(path):
    with open(path, encoding="utf-8", errors="replace") as f:
        return f.read().split("\n")


def show(name, pat, base=DL, limit=8, width=190):
    n = 0
    for i, l in enumerate(lines(os.path.join(base, name))):
        if re.search(pat, l):
            print("    %s:%d: %s" % (name, i + 1, l.strip()[:width]))
            n += 1
            if n >= limit:
                break
    return n


print()
print("[1] what the design mounts, where, and into which pods")
show("examples/values.yaml", r"mountPath|maxPods omitted", DESIGN)
show("sketch/domain.go", r"Login is one logged-in credential directory|mounted into$|every pod that uses it", DESIGN)
show("sketch/server.go", r"login volume \(shared by", DESIGN)
show("examples/usage.sh", r"one login serves every pi pod", DESIGN)
show("rationale.md", r"시크릿·로그인·생성 권한은 \*\*만든 쪽 이내", DESIGN, width=140)

print()
print("[2] pi: that same directory is pi's whole agentDir, not only auth.json")
show("ca_config.js", r"return join\(getAgentDir\(\), \"(auth\.json|settings\.json|models\.json|prompts|sessions|tools|bin)\"\)")
print("    --- docs/sdk.md: what DefaultResourceLoader loads from agentDir")
ls = lines(os.path.join(DL, "ca_sdk.md"))
for i, l in enumerate(ls):
    if l.startswith("`agentDir` is used by `DefaultResourceLoader` for:"):
        for j in range(i, i + 11):
            print("    ca_sdk.md:%d: %s" % (j + 1, ls[j]))
show("ca_sdk.md", r"DefaultResourceLoader` discovers extensions from")
show("ca_extensions.md", r"^\| `~/\.pi/agent/extensions/")
show("ca_README.md", r"`~/\.pi/agent/AGENTS\.md` \(global\)|Replace the default system prompt with")

print()
print("[3] pi: a value inside auth.json itself is executed as a shell command by whoever reads it")
show("ca_providers.md", r"Shell command:|\"key\": \"!")
show("ca_auth-storage.js", r"resolveConfigValue\(credential\.key")
show("ca_resolve-config-value.js", r"startsWith\(\"!\"\)|execSync\(command|executes the rest as a shell command")

print()
print("[4] pi: the directory has to be writable by every pod (token refresh + lock dir live in it)")
show("ca_auth-storage.js", r"writeFileSync\(this\.authPath, next|lockfile\.lock\(this\.authPath")
show("plf_README.md", r"utilizes the `mkdir` strategy")

print()
writable = True
loads_code = True
print("CONCLUSION (derived from the lines above):")
print("  any pi agent that mounts the login (every pi agent that can call a model) can write")
print("  <mount>/extensions/x.ts, <mount>/AGENTS.md, <mount>/SYSTEM.md, <mount>/settings.json or a")
print("  \"!cmd\" key into <mount>/auth.json; every other pi pod that mounts the same login loads/executes it")
print("  inside its own pod, with its own granted Secrets and its own FACTORY_TOKEN.")
