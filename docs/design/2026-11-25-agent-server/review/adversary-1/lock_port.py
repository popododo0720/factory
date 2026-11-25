#!/usr/bin/env python3
"""Line-for-line Python port of the two lock paths in
pi-coding-agent@0.83.0/dist/core/auth-storage.js, run against a real
directory with real mkdir locks (proper-lockfile's strategy) and two real
processes. It is a port, not pi itself (no node on this machine).

  holder  = withLockAsync(): mkdir <auth.json>.lock, await oauth.refresh() (network), write, rmdir
  starter = `new AuthStorage()` in a pod that starts meanwhile:
            constructor -> reload() -> withLock() -> acquireLockSyncWithRetry():
            maxAttempts = 10, delayMs = 20, then throw ELOCKED;
            reload() catches everything: "Preserve the last valid in-memory snapshot" (= {} at startup)

Run: python3 -I /tmp/interrogate-1/lock_port.py /tmp/interrogate-1/lockdemo
"""
import json
import os
import shutil
import subprocess
import sys
import time

BASE = sys.argv[1]

HOLDER = r'''
import os, sys, time, json
auth, hold = sys.argv[1], float(sys.argv[2])
os.mkdir(auth + ".lock")                    # lockfile.lock(this.authPath, {stale: 30000, ...})
time.sleep(hold)                            # await fn(current)  ->  await oauth.refresh(current)
d = json.load(open(auth)); d["anthropic"]["access"] = "rotated"
open(auth, "w").write(json.dumps(d))        # writeFileSync(this.authPath, next)
os.rmdir(auth + ".lock")                    # release()
'''


class ELOCKED(Exception):
    pass


def acquire_lock_sync_with_retry(path):     # auth-storage.js acquireLockSyncWithRetry
    max_attempts, delay_ms = 10, 20
    for attempt in range(1, max_attempts + 1):
        try:
            os.mkdir(path + ".lock")        # lockfile.lockSync(path, {realpath: false})
            return lambda: os.rmdir(path + ".lock")
        except FileExistsError:
            if attempt == max_attempts:
                raise ELOCKED("Lock file is already being held")
            start = time.time()
            while (time.time() - start) * 1000 < delay_ms:
                pass                        # "Sleep synchronously"


class AuthStorage:
    def __init__(self, path):
        self.path, self.data = path, {}     # data = {};
        self.reload()

    def reload(self):                       # auth-storage.js reload()
        try:
            release = acquire_lock_sync_with_retry(self.path)
            try:
                content = open(self.path).read()
            finally:
                release()
            self.data = json.loads(content)
        except Exception:
            pass                            # "Preserve the last valid in-memory snapshot."

    def read(self, provider):               # read(): this.data[provider], no re-read of the file
        return self.data.get(provider)


for hold in (0.05, 0.4, 1.5):
    shutil.rmtree(BASE, ignore_errors=True)
    os.makedirs(BASE)
    auth = os.path.join(BASE, "auth.json")
    open(auth, "w").write(json.dumps({"anthropic": {"type": "oauth", "access": "a", "refresh": "r", "expires": 0}}))
    h = subprocess.Popen([sys.executable, "-I", "-c", HOLDER, auth, str(hold)])
    while not os.path.isdir(auth + ".lock") and h.poll() is None:
        time.sleep(0.001)
    t0 = time.time()
    s = AuthStorage(auth)                   # a second pod starts its adapter now
    waited = (time.time() - t0) * 1000
    cred = s.read("anthropic")
    h.wait()
    print("other pod holds the refresh lock for %4.0f ms | starting pod waited %3.0f ms | credential seen by the starting pod: %s"
          % (hold * 1000, waited, "NONE (logged-out view, although auth.json is valid)" if cred is None else cred["type"]))
shutil.rmtree(BASE, ignore_errors=True)
