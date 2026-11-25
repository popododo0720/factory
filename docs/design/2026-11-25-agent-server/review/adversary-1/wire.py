#!/usr/bin/env python3
"""Prototypes of the pod <-> server wire exactly as the sketches type it.
Run: python3 -I /tmp/interrogate-1/wire.py <replay|config|dedupe>
"""
import json
import sqlite3
import sys

# json fields copied from sketch/adapter_protocol.go (Event, Command) and sketch/runner.go
EVENT_FIELDS = {"type", "turn_id", "protocol", "step", "channel", "text", "reasoning", "usage",
                "call_id", "parent_call_id", "name", "args", "result", "is_error", "system_prompt",
                "tools", "model", "kind", "detail", "outcome", "final_text", "error", "retry_after_s"}
FROM_RUNNER_FIELDS = {"seq", "event"}
COMMAND_FIELDS = {"type", "turn_id", "session_id", "input"}


def adapter_event(**kw):
    assert set(kw) <= EVENT_FIELDS, set(kw) - EVENT_FIELDS
    return kw


def from_runner(seq, ev):
    m = {"seq": seq, "event": ev}
    assert set(m) <= FROM_RUNNER_FIELDS
    return json.dumps(m)


def project(rows):
    """domain.Project / ProjectTimeline: Step and ToolCall Started/Ended from Event.At"""
    out = {}
    for at, m in rows:
        e = m["event"]
        if e["type"] == "step_start":
            out["step_start"] = at
        if e["type"] == "step_end":
            out["step_end"] = at
        if e["type"] == "tool_start":
            out["tool_start"] = at
        if e["type"] == "tool_end":
            out["tool_end"] = at
    return out


def sc_replay():
    # what really happens in the pod (seconds)
    truth = [(10, adapter_event(type="step_start", turn_id="tu_01", step=1)),
             (12, adapter_event(type="tool_start", turn_id="tu_01", step=1, call_id="c1", name="bash")),
             (72, adapter_event(type="tool_end", turn_id="tu_01", call_id="c1")),
             (75, adapter_event(type="step_end", turn_id="tu_01", step=1, text="done")),
             (76, adapter_event(type="turn_end", turn_id="tu_01", outcome="completed"))]
    for name, down in (("server up the whole time", None), ("server restarted, down from t=5s to t=300s", (5, 300))):
        spool, stored, seq = [], [], 0
        for t, ev in truth:
            seq += 1
            line = from_runner(seq, ev)            # the ONLY bytes that leave the pod
            if down and down[0] <= t < down[1]:
                spool.append(line)                 # runner.go:27-28 keep on disk until acked
            else:
                stored.append((float(t), json.loads(line)))   # Event.At: server clock on insert
        if down:
            for i, line in enumerate(spool):       # runner.go:23 replay spooled events
                stored.append((down[1] + 0.001 * i, json.loads(line)))
        p = project(stored)
        print("%s:" % name)
        print("   events stored: %d of %d (nothing missing)" % (len(stored), len(truth)))
        print("   step duration  shown by `factory log`: %7.3f s   (really 65 s)" % (p["step_end"] - p["step_start"]))
        print("   tool duration  shown by `factory log`: %7.3f s   (really 60 s)" % (p["tool_end"] - p["tool_start"]))
        print("   timeline: model %.3f s, tools %.3f s           (really 5 s, 60 s)" % (
            (p["step_end"] - p["step_start"]) - (p["tool_end"] - p["tool_start"]), p["tool_end"] - p["tool_start"]))


def sc_config():
    for mode in ("always", "on_demand (asked again 2 min later, sleepAfterIdle 10m)", "on_demand (asked again 11 min later)"):
        agent = {"model": "anthropic/claude-opus-5-5", "instructions": "v1: review only"}
        audit = []

        def build_pod():        # server.BuildPod: env FACTORY_MODEL, FACTORY_INSTRUCTIONS_FILE at pod creation
            return {"FACTORY_MODEL": agent["model"], "INSTRUCTIONS_FILE_CONTENT": agent["instructions"]}

        def turn(pod, turn_id, prev):
            cmd = {"type": "turn", "turn_id": turn_id, "session_id": "se_1", "input": "go"}
            assert set(cmd) <= COMMAND_FIELDS          # nothing else can be sent to the adapter
            snap = adapter_event(type="context", turn_id=turn_id,
                                 system_prompt=pod["INSTRUCTIONS_FILE_CONTENT"], model=pod["FACTORY_MODEL"])
            if prev is not None and (prev["system_prompt"], prev["model"]) != (snap["system_prompt"], snap["model"]):
                audit.append(("server", "context_change", "model %s -> %s, prompt changed=%s" % (
                    prev["model"], snap["model"], prev["system_prompt"] != snap["system_prompt"])))   # domain.DiffContext
            return snap

        pod = build_pod()
        s1 = turn(pod, "tu_01", None)
        agent.update(model="openai/gpt-x", instructions="v2: may push to main")    # Service.UpdateAgent
        audit.append(("server", "agent_changed", "model, instructions"))
        if mode.endswith("11 min later)"):
            pod = build_pod()       # Plan.StopPods (idle past SleepAfterIdle) then Plan.StartPods
        s2 = turn(pod, "tu_02", s1)
        print("pod mode %s" % mode)
        print("   audit after the change:", audit)
        print("   config in SQLite: %s / %r" % (agent["model"], agent["instructions"]))
        print("   turn tu_02 ran with: %s / %r   -> %s" % (
            s2["model"], s2["system_prompt"],
            "STALE, and the server-written record says it changed" if s2["model"] != agent["model"] else "current"))


def sc_dedupe():
    db = sqlite3.connect(":memory:")
    # domain.Event fields; server.go:150 "AppendEvents is idempotent on (turn, seq)"
    db.execute("create table events(id integer primary key autoincrement, agent text, turn text, source text, seq integer, type text)")
    db.execute("create unique index dedupe on events(turn, seq)")

    def append(agent, turn, source, seq, typ):
        cur = db.execute("insert or ignore into events(agent,turn,source,seq,type) values(?,?,?,?,?)",
                         (agent, turn, source, seq, typ))
        return "stored" if cur.rowcount else "DROPPED as replay"

    print("server records carry no runner seq (domain.go:252 'adapter records: numbered by the runner per turn'):")
    for a, t, s, q, ty in (("lead", "", "server", 0, "agent_created"),
                           ("lead", "", "server", 0, "pod_started"),
                           ("builder", "", "server", 0, "agent_created"),
                           ("lead", "tu_01", "server", 0, "turn_input"),
                           ("lead", "tu_01", "adapter", 1, "context"),
                           ("lead", "tu_01", "server", 0, "context_change"),
                           ("lead", "tu_01", "server", 0, "turn_abort"),
                           ("lead", "tu_01", "adapter", 1, "context")):
        print("   %-8s turn=%-6r %-7s seq=%d %-15s -> %s" % (a, t, s, q, ty, append(a, t, s, q, ty)))
    print("stored:", [r[0] for r in db.execute("select type from events order by id")])


{"replay": sc_replay, "config": sc_config, "dedupe": sc_dedupe}[sys.argv[1]]()
