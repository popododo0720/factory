# Schedule() as described: StartPods for queued OnDemand turns if capacity and a login is free
# (pods holding a login counted from PodLogin; MaxPods from harness manifest);
# FailTurns only for agent-originated turns "at capacity"; otherwise Requeue with WaitReason.
MAX_RUNNING_PODS = 6
logins = {"lg_01": dict(group="g", max_pods=1, state="ready")}   # build step 4's maxPods:1 fake harness
agents = {"P": dict(parent=None, pod="always", login_group="g"),
          "C": dict(parent="P", pod="on_demand", login_group="g")}  # child Grants subset of parent: same group
pods_up, pod_login = {"P": True}, {"P": "lg_01"}
turns = {"t1": dict(agent="P", frm="human", state="running"),          # P's turn is blocked in `factory ask C`
         "t2": dict(agent="C", frm="P", state="queued", reason=None)}  # agent-originated

def schedule():
    plan = dict(start=[], requeue={}, fail={})
    for tid, t in turns.items():
        if t["state"] != "queued": continue
        a = agents[t["agent"]]
        if pods_up.get(t["agent"]): continue
        if sum(pods_up.values()) + len(plan["start"]) >= MAX_RUNNING_PODS:
            if t["frm"] != "human": plan["fail"][tid] = "capacity"
            else: plan["requeue"][tid] = "capacity"
            continue
        free = [l for l, L in logins.items() if L["group"] == a["login_group"] and L["state"] == "ready"
                and (L["max_pods"] == 0 or list(pod_login.values()).count(l) < L["max_pods"])]
        if not free: plan["requeue"][tid] = "login_unavailable"; continue
        plan["start"].append((t["agent"], free[0]))
    return plan

for tick in range(1, 6):
    p = schedule()
    for tid, r in p["requeue"].items(): turns[tid]["reason"] = r
    for tid in p["fail"]: turns[tid]["state"] = "done"
    print(f"tick {tick}: plan={p}  t1={turns['t1']['state']} t2={turns['t2']['state']}/{turns['t2']['reason']}")
print("deadlock:", turns["t1"]["state"] == "running" and turns["t2"]["state"] == "queued")
