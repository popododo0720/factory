"""Literal model of the rules in sketch/domain.go + sketch/server.go.
Each rule is coded from its doc comment; nothing is added."""
import sys
ORD = {"no": 0, "approval": 1, "yes": 2}

class World:
    def __init__(s):
        s.agents = {}      # id -> dict
        s.approvals = {}   # id -> dict
        s.turns = {}       # id -> dict
        s.n = 0
    def nid(s, p):
        s.n += 1; return f"{p}_{s.n:02d}"
    # Tree
    def parent(s, a): return s.agents[a]["parent"]
    def is_desc(s, c, anc):
        p = s.parent(c)
        while p is not None:
            if p == anc: return True
            p = s.agents[p]["parent"]
        return False
    def subtree(s, a):
        out = [a]
        for k, v in s.agents.items():
            if v["parent"] == a and v["deleted"] is False: out += s.subtree(k)
        return out

    # CanAct: Human: always. Agent: target is itself (read) or strict descendant (read/write).
    def can_act(s, by, target, write):
        if by == "human": return True
        if target == by: return not write
        return s.is_desc(target, by)

    # DecideSpawn, rules as listed in domain.go
    def decide_spawn(s, by, req):
        if by != "human":
            if req["parent"] != by: return ("refused", "agent may create only under itself")
            cr = s.agents[by]
            if not set(req["grants"]["secrets"]) <= set(cr["grants"]["secrets"]): return ("refused", "grants")
            if req["grants"]["login"] not in ("", cr["grants"]["login"]): return ("refused", "login")
            for k in ("disposable", "standing"):
                if ORD[req["spawn"][k]] > ORD[cr["spawn"][k]]: return ("refused", "spawn policy")
            perm = cr["spawn"]["disposable" if req["lifetime"][0] == "onetask" else "standing"]
            if perm == "no": return ("refused", "no permission")
            if perm == "approval":
                lead = cr["parent"] if cr["parent"] is not None else "human"
                return ("needs_approval", lead)   # Approver = creator's lead
            return ("allowed",)
        return ("allowed",)  # "a human may create roots and children anywhere"

    def create(s, req, by):
        aid = s.nid("ag")
        s.agents[aid] = dict(req, deleted=False, by=by)
        if req["lifetime"][0] == "onetask":  # server sends Task as its only turn
            s.send("server", aid, req["lifetime"][1], skip_auth=True)
        return aid

    # Service.Spawn
    def spawn(s, by, req):
        d = s.decide_spawn(by, req)
        if d[0] == "allowed": return ("agent", s.create(req, by))
        if d[0] == "needs_approval":
            ap = s.nid("ap")
            s.approvals[ap] = dict(by=by, approver=d[1], req=req, state="pending")
            return ("approval", ap)
        return ("refused", d[1])

    # Service.Decide: only the approver (or the human, who may always act)
    def decide(s, by, ap, ok):
        a = s.approvals[ap]
        if by not in (a["approver"], "human"): return "forbidden"
        a["state"] = "approved" if ok else "denied"
        if ok:  # "the server performs the original request as the requester"
            return s.create(a["req"], a["by"])

    def send(s, by, to, inp, skip_auth=False):
        if not skip_auth and not s.can_act(by, to, True): return None
        t = s.nid("tu"); s.turns[t] = dict(agent=to, frm=by, state="queued", input=inp)
        return t

    def delete(s, a):  # DeleteAgent: deletes the subtree
        for x in s.subtree(a): s.agents[x]["deleted"] = True

def req(parent, name, lifetime=("standing", "on_demand"), secrets=(), login="", disp="no", stand="no"):
    return dict(parent=parent, name=name, lifetime=lifetime,
                grants=dict(secrets=list(secrets), login=login), spawn=dict(disposable=disp, standing=stand))
