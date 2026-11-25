#!/usr/bin/env python3
"""Executable transcription of the rules stated in the agent-server design.

Every rule below quotes where it comes from (file:line of the design).
Nothing is added that the design does not state; where the design is silent
the model does nothing (that silence is sometimes the finding).

Run:  python3 -I /tmp/interrogate-1/model.py <scenario>
"""
import sys

ORDER = {"no": 0, "approval": 1, "yes": 2}   # domain.go:92-96
HUMAN = None                                  # Principal{} = the human (domain.go:25-27)


class Agent:
    def __init__(s, id, parent, harness, lifetime, secrets=(), login_group="", spawn=("no", "no")):
        s.id, s.parent, s.harness, s.lifetime = id, parent, harness, lifetime
        s.secrets, s.login_group = set(secrets), login_group
        s.spawn = {"disposable": spawn[0], "standing": spawn[1]}
        s.deleted = False
        s.created_by = None

    def kind(s):
        return s.lifetime[0]            # "standing" | "onetask"

    def pod_mode(s):
        return s.lifetime[1] if s.lifetime[0] == "standing" else None


class World:
    def __init__(s, max_depth=3, max_children=8, max_running_pods=6, sleep_after_idle=10):
        # examples/values.yaml:18-22
        s.lim = dict(max_depth=max_depth, max_children=max_children,
                     max_running_pods=max_running_pods, sleep_after_idle=sleep_after_idle)
        s.agents, s.approvals, s.turns, s.events = {}, {}, {}, []
        s.harness = {"pi": 0}                # name -> login.maxPods (0 = no limit) server.go:36-38
        s.logins = {}                        # id -> dict(harness, group, state, until)
        s.pods_up, s.pod_login, s.last_busy = {}, {}, {}
        s.now = 0
        s._n = 0

    # ---- tree (domain.go:168-173)
    def live(s, a):
        return a in s.agents and not s.agents[a].deleted

    def children(s, a):
        return [x.id for x in s.agents.values() if x.parent == a and not x.deleted]

    def depth(s, a):
        d = 0
        while s.agents[a].parent is not None:
            a = s.agents[a].parent
            d += 1
        return d

    def is_descendant(s, child, anc):
        p = s.agents[child].parent
        while p is not None:
            if p == anc:
                return True
            p = s.agents[p].parent
        return False

    def subtree(s, a):
        out = [a]
        for c in [x.id for x in s.agents.values() if x.parent == a]:
            out += s.subtree(c)
        return out

    def log(s, typ, agent, **kw):
        s.events.append(dict(id=len(s.events) + 1, source="server", type=typ, agent=agent, **kw))

    def nid(s, p):
        s._n += 1
        return "%s_%02d" % (p, s._n)

    # ---- domain.CanAct (domain.go:161-165)
    # "Human: always. Agent: target is itself (read) or a strict descendant (read/write)."
    def can_act(s, by, target, write):
        if by is HUMAN:
            return True
        if by == target:
            return not write
        return s.is_descendant(target, by)

    # ---- domain.DecideSpawn (domain.go:117-129), bullet by bullet
    def decide_spawn(s, by, req):
        parent = req["parent"]
        # "the harness must be registered"
        if req["harness"] not in s.harness:
            return ("refused", "harness not registered")
        # "depth and child-count limits from Limits"
        if parent is not None:
            if s.depth(parent) + 1 > s.lim["max_depth"]:
                return ("refused", "max depth")
            if len(s.children(parent)) >= s.lim["max_children"]:
                return ("refused", "max children")
        # "a human may create roots and children anywhere"
        if by is HUMAN:
            return ("allowed", None)
        # "an agent may create agents only under itself"
        if parent != by:
            return ("refused", "agents create only under themselves")
        c = s.agents[by]
        # "child Grants are a subset of the creator's, child SpawnPolicy does not exceed it"
        if not set(req["secrets"]) <= c.secrets:
            return ("refused", "secret not held by creator")
        if req["login_group"] not in ("", c.login_group):
            return ("refused", "login group not held by creator")
        for k in ("disposable", "standing"):
            if ORDER[req["spawn"][k]] > ORDER[c.spawn[k]]:
                return ("refused", "spawn policy exceeds creator's")
        # "Lifetime OneTask -> creator's Spawn.Disposable applies, Standing -> Spawn.Standing"
        perm = c.spawn["disposable" if req["lifetime"][0] == "onetask" else "standing"]
        if perm == "no":
            return ("refused", "creator may not spawn this lifetime")
        if perm == "approval":
            # domain.go:135 "the creator's lead: its parent agent, or the human for a root"
            return ("needs_approval", c.parent)
        return ("allowed", None)

    def _create(s, by, req, approved_by="-"):
        a = Agent(req["name"], req["parent"], req["harness"], req["lifetime"],
                  req["secrets"], req["login_group"],
                  (req["spawn"]["disposable"], req["spawn"]["standing"]))
        a.created_by = by
        s.agents[a.id] = a
        s.log("agent_created", a.id, by=by, parent=req["parent"], approved_by=approved_by)
        if a.kind() == "onetask":
            # domain.go:65-66 "The server sends Task as its only turn"
            s.send(by, a.id, a.lifetime[1], _server=True)
        return a

    # ---- Service.Spawn (server.go:62-63)
    def spawn(s, by, name, parent, lifetime, harness="pi", secrets=(), login_group="",
              spawn=("no", "no")):
        req = dict(name=name, parent=parent, harness=harness, lifetime=lifetime,
                   secrets=tuple(secrets), login_group=login_group,
                   spawn={"disposable": spawn[0], "standing": spawn[1]})
        d = s.decide_spawn(by, req)
        if d[0] == "refused":
            return ("refused", d[1])
        if d[0] == "needs_approval":
            ap = s.nid("ap")
            s.approvals[ap] = dict(id=ap, by=by, approver=d[1], request=req, state="pending")
            s.log("spawn_requested", by, approval=ap, approver=d[1])
            return ("approval", ap)
        return ("agent", s._create(by, req).id)

    # ---- Service.Decide (server.go:82) + domain.go:143-144
    # "On approve the server performs the original request as the requester;
    #  the approver never re-types it."  rationale.md:70 "서버가 원래 요청을 그대로 실행"
    def decide(s, by, ap_id, approve):
        ap = s.approvals[ap_id]
        if by is not HUMAN and by != ap["approver"]:
            return ("refused", "not the approver")
        ap["state"] = "approved" if approve else "denied"
        s.log("spawn_decided", ap["by"], approval=ap_id, by=by, approve=approve)
        if approve:
            return ("agent", s._create(ap["by"], ap["request"], approved_by=by).id)
        return ("denied", None)

    # ---- Service.Send (server.go:70)
    def send(s, by, to, text, _server=False):
        if not _server and not s.can_act(by, to, True):
            return None
        t = s.nid("tu")
        parent_turn = None
        if by is not HUMAN:
            # domain.go:197 "set when From is an agent: the caller's running turn"
            run = [x for x in s.turns.values() if x["agent"] == by and x["state"] == "running"]
            parent_turn = run[0]["id"] if run else None
        s.turns[t] = dict(id=t, agent=to, frm=by, parent_turn=parent_turn, input=text,
                          state="queued", reason="pod_starting", created=s.now, outcome=None)
        s.log("turn_input", to, turn=t, by=by)
        return t

    # ---- Service.DeleteAgent (server.go:66 "deletes the subtree")
    def delete_agent(s, by, a):
        for x in s.subtree(a):
            s.agents[x].deleted = True
            s.pods_up.pop(x, None)
            s.pod_login.pop(x, None)
            s.log("agent_deleted", x, by=by)

    # ---- domain.Schedule (domain.go:383-399), field comment by field comment
    def login_for(s, a):
        ag = s.agents[a]
        if ag.login_group == "":
            return ("none", None)
        for lid, lg in sorted(s.logins.items()):
            if lg["harness"] != ag.harness or lg["group"] != ag.login_group:
                continue
            if lg["state"] != "ready":
                continue
            mp = s.harness[ag.harness]
            held = sum(1 for v in s.pod_login.values() if v == lid)   # domain.go:347-348
            if mp == 0 or held < mp:
                return ("ok", lid)
        return ("unavailable", None)   # domain.go:233 WaitLogin

    def schedule(s):
        plan = dict(start=[], stop=[], dispatch=[], requeue={}, fail={}, delete_done=[])
        up = dict(s.pods_up)
        # StopPods: "OnDemand pods idle past SleepAfterIdle"
        for a in list(up):
            ag = s.agents[a]
            busy = any(t["agent"] == a and t["state"] in ("running", "queued") for t in s.turns.values())
            if ag.pod_mode() == "on_demand" and not busy and \
                    s.now - s.last_busy.get(a, 0) > s.lim["sleep_after_idle"]:
                plan["stop"].append(a)
                del up[a]
        n = len(up)
        held = dict(s.pod_login)
        for a in plan["stop"]:
            held.pop(a, None)

        def try_start(a, turn):
            nonlocal n
            if n >= s.lim["max_running_pods"]:
                if turn is not None:
                    if turn["frm"] is not HUMAN:
                        # "agent-originated turns fail fast at capacity"
                        plan["fail"][turn["id"]] = "capacity"
                    else:
                        plan["requeue"][turn["id"]] = "capacity"
                return False
            ag = s.agents[a]
            st, lid = ("none", None)
            if ag.login_group != "":
                st = "unavailable"
                for l, lg in sorted(s.logins.items()):
                    if lg["harness"] == ag.harness and lg["group"] == ag.login_group and lg["state"] == "ready":
                        mp = s.harness[ag.harness]
                        if mp == 0 or sum(1 for v in held.values() if v == l) < mp:
                            st, lid = "ok", l
                            break
            if st == "unavailable":
                if turn is not None:
                    plan["requeue"][turn["id"]] = "login_unavailable"
                return False
            plan["start"].append((a, lid))
            if lid:
                held[a] = lid
            n += 1
            return True

        # StartPods: "AlwaysOn agents without a pod, and OnDemand agents with a queued turn"
        for a, ag in s.agents.items():
            if not ag.deleted and ag.pod_mode() == "always" and a not in up:
                try_start(a, None)
        for t in sorted(s.turns.values(), key=lambda x: x["created"]):
            if t["state"] != "queued":
                continue
            a = t["agent"]
            if not s.live(a):
                continue          # the design states no rule for a queued turn of a deleted agent
            if a in up:
                # Dispatch: "pod is connected: send the turn to its runner" (one turn at a time,
                # adapter_protocol.go:55)
                if not any(x["agent"] == a and x["state"] == "running" for x in s.turns.values()) \
                        and not any(s.turns[d]["agent"] == a for d in plan["dispatch"]):
                    plan["dispatch"].append(t["id"])
            elif s.agents[a].pod_mode() != "always" and not any(p[0] == a for p in plan["start"]):
                try_start(a, t)
        # DeleteDone: "OneTask agents whose turn is Done"
        for a, ag in s.agents.items():
            if not ag.deleted and ag.kind() == "onetask" and \
                    any(t["agent"] == a and t["state"] == "done" for t in s.turns.values()):
                plan["delete_done"].append(a)
        return plan

    def apply(s, plan):
        for a in plan["stop"]:
            s.pods_up.pop(a, None)
            s.pod_login.pop(a, None)
            s.log("pod_stopped", a, why="idle")
        for a, lid in plan["start"]:
            s.pods_up[a] = True
            if lid:
                s.pod_login[a] = lid
            s.last_busy[a] = s.now
            s.log("pod_started", a, login=lid)
        for t in plan["dispatch"]:
            s.turns[t]["state"] = "running"
        for t, why in plan["requeue"].items():
            s.turns[t]["reason"] = why
        for t, why in plan["fail"].items():
            s.turns[t].update(state="done", outcome="failed:" + why)
        for a in plan["delete_done"]:
            s.delete_agent("server", a)

    def tick(s, minutes=0):
        s.now += minutes
        p = s.schedule()
        s.apply(p)
        return p

    def end_turn(s, t, outcome="completed"):
        s.turns[t].update(state="done", outcome=outcome)
        s.last_busy[s.turns[t]["agent"]] = s.now

    def show_turn(s, t):
        x = s.turns[t]
        return "%s -> %s  state=%s%s%s" % (
            t, x["agent"], x["state"],
            ("(" + x["reason"] + ")") if x["state"] == "queued" else "",
            (" outcome=" + x["outcome"]) if x["outcome"] else "")


STANDING_ALWAYS = ("standing", "always")
STANDING_OD = ("standing", "on_demand")


def base_world(**kw):
    """usage.sh:12-22: lead (root, always, yes/yes) and builder (child of lead,
    always, standing=yes, disposable=approval)."""
    w = World(**kw)
    w.logins["lg_01"] = dict(harness="pi", group="claude", state="ready")
    w.spawn(HUMAN, "lead", None, STANDING_ALWAYS, secrets=["git-token"], login_group="claude",
            spawn=("yes", "yes"))
    w.spawn(HUMAN, "builder", "lead", STANDING_ALWAYS, login_group="claude",
            spawn=("approval", "yes"))
    return w


# =============================================================================
def sc_launder():
    print("== A. builder is configured exactly as in examples/usage.sh:19-22")
    print("   (spawn-disposable=approval, spawn-standing=yes). Its lead is 'lead'.")
    w = base_world()
    print("control: builder runs `factory run tmp0` itself ->", w.spawn("builder", "tmp0", "builder", ("onetask", "scrape")))
    r = w.spawn("builder", "proxy", "builder", STANDING_OD, login_group="claude", spawn=("approval", "no"))
    print("step 1: builder spawns standing child 'proxy' with spawn-disposable=approval ->", r)
    made = []
    for i in range(1, 6):
        r = w.spawn("proxy", "tmp%d" % i, "proxy", ("onetask", "scrape page %d" % i), login_group="claude")
        ap = r[1]
        d = w.decide("builder", ap, True)
        made.append(d[1])
        print("step 2.%d: proxy runs `factory run tmp%d` -> %s approver=%r ; builder runs `factory approve %s` -> %s"
              % (i, i, r, w.approvals[ap]["approver"], ap, d))
    by_lead = [e for e in w.events if e["type"] == "spawn_decided" and e["by"] == "lead"]
    by_builder = [e for e in w.events if e["type"] == "spawn_decided" and e["by"] == "builder"]
    print("RESULT disposables created inside builder's subtree:", made)
    print("RESULT spawn_decided records by lead   :", len(by_lead))
    print("RESULT spawn_decided records by builder:", len(by_builder))
    print("RESULT approval ap_.. from the control request still pending, never needed:",
          [a["state"] for a in w.approvals.values() if a["by"] == "builder"])

    print()
    print("== B. same, but builder has BOTH permissions = approval (lead approves one standing child once)")
    w = World()
    w.logins["lg_01"] = dict(harness="pi", group="claude", state="ready")
    w.spawn(HUMAN, "lead", None, STANDING_ALWAYS, login_group="claude", spawn=("yes", "yes"))
    w.spawn(HUMAN, "builder", "lead", STANDING_ALWAYS, login_group="claude", spawn=("approval", "approval"))
    r = w.spawn("builder", "proxy", "builder", STANDING_OD, login_group="claude", spawn=("approval", "approval"))
    print("builder requests standing child 'proxy' ->", r, "approver =", w.approvals[r[1]]["approver"])
    print("lead approves once ->", w.decide("lead", r[1], True))
    n_disp = n_stand = 0
    for i in range(1, 4):
        r = w.spawn("proxy", "d%d" % i, "proxy", ("onetask", "x"), login_group="claude")
        w.decide("builder", r[1], True); n_disp += 1
        r = w.spawn("proxy", "s%d" % i, "proxy", STANDING_ALWAYS, login_group="claude", spawn=("approval", "approval"))
        w.decide("builder", r[1], True); n_stand += 1
    print("RESULT after that single approval: %d disposables and %d always-on standing agents created," % (n_disp, n_stand))
    print("RESULT decided by lead: %d, decided by builder: %d" % (
        len([e for e in w.events if e["type"] == "spawn_decided" and e["by"] == "lead"]),
        len([e for e in w.events if e["type"] == "spawn_decided" and e["by"] == "builder"])))

    print()
    print("== C. no proxy at all: Standing{OnDemand} + ask + rm is a disposable without the Disposable permission")
    w = base_world()
    r = w.spawn("builder", "tmp-scraper", "builder", STANDING_OD, login_group="claude")
    print("builder: factory spawn tmp-scraper --pod on-demand ->", r)
    t = w.send("builder", "tmp-scraper", "scrape 3 pages")
    print("builder: factory ask tmp-scraper ... -> turn", t, "allowed by CanAct:", w.can_act("builder", "tmp-scraper", True))
    w.delete_agent("builder", "tmp-scraper")
    print("builder: factory rm tmp-scraper -> deleted:", w.agents["tmp-scraper"].deleted)
    print("RESULT approvals requested:", len(w.approvals), " (the same task via `factory run` needs one)")


def sc_creator_vs_parent():
    print("Invariants (domain.go:84, :99): child SpawnPolicy never exceeds its PARENT's; child Grants subset of its PARENT's.")
    print("Rule (domain.go:118,122): a human may create children anywhere; the check is against the CREATOR.")
    w = World()
    w.logins["lg_01"] = dict(harness="pi", group="claude", state="ready")
    w.spawn(HUMAN, "lead", None, STANDING_ALWAYS, secrets=["git-token"], login_group="claude",
            spawn=("approval", "no"))
    r = w.spawn(HUMAN, "deployer", "lead", STANDING_OD, secrets=["git-token", "prod-db"],
                login_group="claude", spawn=("yes", "yes"))
    print("human: factory agent create deployer --parent lead --secret prod-db --spawn-disposable yes --spawn-standing yes ->", r)
    lead, dep = w.agents["lead"], w.agents["deployer"]
    print("INVARIANT child.Grants subset of parent.Grants :", dep.secrets <= lead.secrets,
          " child=%s parent=%s" % (sorted(dep.secrets), sorted(lead.secrets)))
    print("INVARIANT child.Spawn <= parent.Spawn          :",
          all(ORDER[dep.spawn[k]] <= ORDER[lead.spawn[k]] for k in dep.spawn),
          " child=%s parent=%s" % (dep.spawn, lead.spawn))
    print("CanAct(lead, deployer, write) =", w.can_act("lead", "deployer", True),
          " -> lead may Send turns to and UpdateAgent(instructions) an agent that holds prod-db and spawns freely")
    t = w.send("lead", "deployer", "run: factory run x 'anything' ; echo $PROD_DB")
    print("lead: factory ask deployer ... -> turn", t)
    r = w.spawn("deployer", "x", "deployer", ("onetask", "anything"), secrets=["prod-db"])
    print("deployer (on lead's instruction): factory run x --secret prod-db ->", r,
          "  approvals asked of anyone:", len(w.approvals))
    print("control: lead itself: factory run x2 ->", w.spawn("lead", "x2", "lead", ("onetask", "anything")),
          "(needs the human);  lead with --secret prod-db ->",
          w.spawn("lead", "x3", "lead", ("onetask", "a"), secrets=["prod-db"]))


def sc_login_deadlock():
    print("Harness 'cc' registered with login.maxPods: 1 (server.go:36-38), one login in group 'g'.")
    w = World()
    w.harness["cc"] = 1
    w.logins["lg_cc"] = dict(harness="cc", group="g", state="ready")
    w.spawn(HUMAN, "main", None, STANDING_OD, harness="cc", login_group="g", spawn=("yes", "yes"))
    t1 = w.send(HUMAN, "main", "fix issue 12")
    w.tick(); w.tick()
    print("human: factory ask main ->", w.show_turn(t1), " pod_login =", w.pod_login)
    print("main: factory spawn reviewer --pod on-demand ->",
          w.spawn("main", "reviewer", "main", STANDING_OD, harness="cc", login_group="g"))
    t2 = w.send("main", "reviewer", "review PR 31")
    print("main: factory ask reviewer (blocks in WaitTurn) -> turn", t2)
    for i in range(600):
        p = w.tick(minutes=1)
    print("after 600 ticks / 600 simulated minutes:")
    print("  ", w.show_turn(t1), " <- holds the only login, blocked in WaitTurn(%s)" % t2)
    print("  ", w.show_turn(t2), " <- waits for the login main's pod holds")
    print("   pods_up=%s pods<max=%s  last plan: start=%s fail=%s requeue=%s" % (
        sorted(w.pods_up), len(w.pods_up) < w.lim["max_running_pods"], p["start"], p["fail"], p["requeue"]))
    print("RESULT DEADLOCK:", w.turns[t1]["state"] == "running" and w.turns[t2]["state"] == "queued")
    print()
    print("Variant: an always-on agent of the same harness never releases the login even when idle")
    w = World()
    w.harness["cc"] = 1
    w.logins["lg_cc"] = dict(harness="cc", group="g", state="ready")
    w.spawn(HUMAN, "main", None, STANDING_ALWAYS, harness="cc", login_group="g")
    w.spawn(HUMAN, "other", None, STANDING_OD, harness="cc", login_group="g")
    w.tick()
    t = w.send(HUMAN, "other", "hello")
    for i in range(600):
        w.tick(minutes=1)
    print("   main has no turn at all; pod_login =", w.pod_login)
    print("  ", w.show_turn(t))
    print("RESULT STARVED FOREVER:", w.turns[t]["state"] == "queued")


def sc_stale_approval():
    print("== A. approval decided after the requesting turn is gone")
    w = base_world()
    w.tick()
    tl = w.send(HUMAN, "lead", "ship it"); w.tick()
    tb = w.send("lead", "builder", "scrape these pages"); w.tick()
    r = w.spawn("builder", "tmp-scraper", "builder", ("onetask", "scrape 3 pages"), login_group="claude")
    ap = r[1]
    print("builder: factory run tmp-scraper ->", r, " (blocks in WaitApproval)")
    print("lead's WaitTurn(%s) returns approval %s. lead aborts the builder turn instead of deciding." % (tb, ap))
    w.end_turn(tb, "aborted")            # Service.Abort (server.go:71); no rule touches the Approval
    w.end_turn(tl, "completed")
    print("  ", w.show_turn(tb), "| approval state:", w.approvals[ap]["state"],
          "(ApprovalState has only pending/approved/denied, domain.go:153-159)")
    print("later: human runs `factory approve %s` ->" % ap, w.decide(HUMAN, ap, True))
    w.tick(); w.tick()
    tt = [t for t in w.turns.values() if t["agent"] == "tmp-scraper"][0]
    print("  ", w.show_turn(tt["id"]), " from=%s parent_turn=%s" % (tt["frm"], tt["parent_turn"]))
    print("RESULT a turn is RUNNING on behalf of builder while builder has no running turn:",
          tt["state"] == "running" and not any(t["agent"] == "builder" and t["state"] == "running" for t in w.turns.values()))
    print("RESULT ParentTurn of that turn (domain.go:197 says: the caller's running turn):", tt["parent_turn"])

    print()
    print("== B. approval decided after the requester was deleted")
    w = base_world()
    r = w.spawn("builder", "release-bot", "builder", STANDING_ALWAYS, login_group="claude")
    w2 = base_world()
    w2.agents["builder"].spawn["standing"] = "approval"
    r = w2.spawn("builder", "release-bot", "builder", STANDING_ALWAYS, login_group="claude")
    ap = r[1]
    print("builder (standing=approval): factory spawn release-bot --pod always ->", r)
    w2.delete_agent(HUMAN, "builder")
    print("human: factory agent rm builder -> deleted:", w2.agents["builder"].deleted,
          "| approval", ap, "state:", w2.approvals[ap]["state"])
    print("lead: factory approvals ->", [a["id"] for a in w2.approvals.values() if a["state"] == "pending" and a["approver"] == "lead"])
    print("lead: factory approve %s ->" % ap, w2.decide("lead", ap, True))
    w2.tick()
    a = w2.agents["release-bot"]
    print("RESULT live agent %r, parent %r (deleted=%s), pod up: %s" % (
        a.id, a.parent, w2.agents[a.parent].deleted, a.id in w2.pods_up))
    print("RESULT live agents: %s ; lead's live children: %s ; release-bot listed under any live parent: %s" % (
        sorted(x for x in w2.agents if w2.live(x)), w2.children("lead"),
        any("release-bot" in w2.children(x) for x in w2.agents if w2.live(x))))

    print()
    print("== C. MaxChildren is checked when the request is made, the create happens at approval")
    w = base_world()
    aps = []
    for i in range(12):
        r = w.spawn("builder", "tmp%d" % i, "builder", ("onetask", "t"), login_group="claude")
        aps.append(r)
    print("builder issues 12 `factory run` requests in parallel ->", sorted(set(x[0] for x in aps)),
          "x", len(aps), " (children of builder at each check: 0)")
    for kind, ap in aps:
        w.decide("lead", ap, True)
    print("lead approves all. children of builder: %d  MaxChildren: %d" % (
        len(w.children("builder")), w.lim["max_children"]))
    print("control: 9th direct spawn under a parent with 8 children ->", end=" ")
    w = base_world()
    for i in range(8):
        w.spawn("lead", "c%d" % i, "lead", STANDING_OD)
    print(w.spawn("lead", "c8", "lead", STANDING_OD))


def sc_onetask_second_turn():
    w = base_world()
    w.tick()
    tl = w.send(HUMAN, "lead", "check checkout page"); w.tick()
    r = w.spawn("lead", "clicker", "lead", ("onetask", "open checkout, screenshot"), login_group="claude")
    t1 = [t["id"] for t in w.turns.values() if t["agent"] == "clicker"][0]
    print("lead: factory run clicker ... ->", r, " only turn:", t1)
    print("CanAct(lead, clicker, write) =", w.can_act("lead", "clicker", True))
    t2 = w.send("lead", "clicker", "also check the cart page")
    print("lead: factory ask clicker 'also check the cart page' -> turn", t2, "(Service.Send accepts any agent it CanAct on)")
    w.tick(); w.tick()
    w.end_turn(t1)
    w.tick()
    for i in range(100):
        w.tick(minutes=1)
    print("  ", w.show_turn(t1))
    print("  ", w.show_turn(t2), "| agent clicker deleted:", w.agents["clicker"].deleted)
    print("   pod of clicker up:", "clicker" in w.pods_up)
    print("RESULT turn %s is not Done and never will be (agent deleted, pod gone); WaitTurn(%s) never returns: %s" % (
        t2, t2, w.turns[t2]["state"] != "done" and w.agents["clicker"].deleted))


def sc_always_over_cap():
    print("examples/values.yaml: maxRunningPods=6, maxChildren=8. builder has spawn-standing=yes (usage.sh:21).")
    w = base_world()
    w.tick()
    for i in range(1, 7):
        r = w.spawn("builder", "bot%d" % i, "builder", STANDING_ALWAYS, login_group="claude")
        w.tick()
        print("builder: factory spawn bot%d --pod always -> %s   pods up: %d/%d" % (
            i, r[0], len(w.pods_up), w.lim["max_running_pods"]))
    always = [a for a, g in w.agents.items() if g.pod_mode() == "always" and not g.deleted]
    nopod = [a for a in always if a not in w.pods_up]
    print("RESULT always-on agents: %d, with a pod: %d, WITHOUT a pod: %s" % (len(always), len(always) - len(nopod), nopod))
    w.spawn(HUMAN, "reviewer", None, STANDING_OD, login_group="claude")
    th = w.send(HUMAN, "reviewer", "review PR 31")
    tl = w.send(HUMAN, "lead", "x"); w.tick()
    w.spawn("lead", "clicker", "lead", ("onetask", "screenshot"), login_group="claude")
    ta = [t["id"] for t in w.turns.values() if t["agent"] == "clicker"][0]
    for i in range(1000):
        w.tick(minutes=1)
    print("after 1000 simulated minutes, no human action:")
    print("   human turn  :", w.show_turn(th))
    print("   lead's run  :", w.show_turn(ta))
    print("RESULT approvals anyone was asked for:", len(w.approvals))


def sc_idle_capacity():
    print("maxRunningPods=6, sleepAfterIdle=10m (values.yaml). lead + builder always on.")
    w = base_world()
    w.tick()
    tl = w.send(HUMAN, "lead", "big task"); w.tick()
    names = ["reviewer", "tester", "docs", "linter", "bench"]
    for i, n in enumerate(names):
        w.spawn("lead", n, "lead", STANDING_OD, login_group="claude")
        t = w.send("lead", n, "do your part")
        w.tick(minutes=1); w.tick()
        if w.turns[t]["state"] == "running":
            w.end_turn(t)
        idle = [a for a in w.pods_up if w.agents[a].pod_mode() == "on_demand" and
                not any(x["agent"] == a and x["state"] == "running" for x in w.turns.values())]
        print("t=%2dm lead: factory ask %-8s -> %-40s pods up %d/6, idle on-demand pods: %d" % (
            w.now, n, w.show_turn(t).split("  ", 1)[1], len(w.pods_up), len(idle)))


def sc_login_switch():
    print("pi-like harness (maxPods 0). group 'claude' has two logins lg_1, lg_2. Agent 'lead' is always-on.")
    for variant in ("dispatch-when-connected", "hold-while-own-login-not-ready"):
        w = World()
        w.logins["lg_1"] = dict(harness="pi", group="claude", state="ready")
        w.logins["lg_2"] = dict(harness="pi", group="claude", state="ready")
        w.spawn(HUMAN, "lead", None, STANDING_ALWAYS, login_group="claude")
        w.tick()
        t = w.send(HUMAN, "lead", "work")
        attempts = 0
        switched = False
        for minute in range(300):
            p = w.tick(minutes=1)
            # hold variant: do not dispatch to a pod whose mounted login is cooling
            if variant.startswith("hold") and w.logins[w.pod_login["lead"]]["state"] != "ready":
                if w.turns[t]["state"] == "running":
                    w.turns[t]["state"] = "queued"
                    w.turns[t]["reason"] = "login_unavailable"
            if w.turns[t]["state"] == "running":
                attempts += 1
                # adapter: turn_end{outcome: limited, retry_after_s: 5h}
                # OnTurnEnd (domain.go:401-406): login -> Cooling, turn "requeued onto another login"
                w.logins[w.pod_login["lead"]]["state"] = "cooling"
                w.turns[t]["state"] = "queued"
                w.turns[t]["reason"] = "login_unavailable"
            if w.pod_login.get("lead") == "lg_2":
                switched = True
            # the only Plan fields that change a pod: StartPods / StopPods
            assert not p["stop"] and not [x for x in p["start"] if x[0] == "lead"]
        print("variant %-32s after 300 min: pod_login=%s lg_1=%s lg_2=%s  turn: %s  dispatches on lg_1: %d  ever on lg_2: %s" % (
            variant, w.pod_login, w.logins["lg_1"]["state"], w.logins["lg_2"]["state"],
            w.show_turn(t).split("  ", 1)[1], attempts, switched))
    print("RESULT the Plan (StartPods: always-on WITHOUT a pod / on-demand with a queued turn; StopPods: on-demand idle)")
    print("       never emits a pod change for 'lead', so the turn never reaches the ready login lg_2.")


SCENARIOS = {
    "launder": sc_launder,
    "creator-vs-parent": sc_creator_vs_parent,
    "login-deadlock": sc_login_deadlock,
    "stale-approval": sc_stale_approval,
    "onetask-second-turn": sc_onetask_second_turn,
    "always-over-cap": sc_always_over_cap,
    "idle-capacity": sc_idle_capacity,
    "login-switch": sc_login_switch,
}

if __name__ == "__main__":
    if len(sys.argv) != 2 or sys.argv[1] not in SCENARIOS:
        print("usage: model.py <%s>" % "|".join(SCENARIOS))
        sys.exit(2)
    SCENARIOS[sys.argv[1]]()
