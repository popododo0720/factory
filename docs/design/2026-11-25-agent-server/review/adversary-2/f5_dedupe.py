# Store.AppendEvents "is idempotent on (turn, seq): replays from a runner are dropped."
# Event.Turn: "" for agent-level records. Event.Seq: numbered by the runner per turn.
# adapter rules: only "delta" is live-only; every other line (incl. "ready", which has no turn_id) is durable.
store, seen = [], set()
def append(ev):
    k = (ev["turn"], ev["seq"])
    if k in seen: return "DROPPED"
    seen.add(k); store.append(ev); return "stored"
evs = [
  dict(agent="ag_lead",   turn="",      seq=1, src="adapter", type="ready"),
  dict(agent="ag_review", turn="",      seq=1, src="adapter", type="ready"),        # other agent's pod
  dict(agent="ag_review", turn="",      seq=1, src="adapter", type="ready"),        # same agent, next on_demand pod (new runner)
  dict(agent="ag_lead",   turn="tu_01", seq=0, src="server",  type="turn_input"),
  dict(agent="ag_lead",   turn="tu_01", seq=1, src="adapter", type="context"),
  dict(agent="ag_lead",   turn="tu_01", seq=0, src="server",  type="context_change"),
  dict(agent="ag_lead",   turn="tu_01", seq=0, src="server",  type="turn_abort"),
]
for e in evs: print(f'{e["agent"]:10} {e["turn"] or "-":6} seq={e["seq"]} {e["src"]:7} {e["type"]:15} -> {append(e)}')
print("stored", len(store), "of", len(evs))
