import sys; sys.path.insert(0, "/tmp/interrogate-2")
from model import World, req
w = World()
_, lead = w.spawn("human", req(None, "lead", ("standing","always"), [], "claude", "yes", "yes"))
_, d = w.spawn(lead, req(lead, "clicker", ("onetask","check payment page"), login="claude"))
first = [t for t, v in w.turns.items() if v["agent"] == d]
print("turns after create:", first)
# Service.Send has no Lifetime check; CanAct(lead, d, write) holds (strict descendant)
t2 = w.send(lead, d, "also check the refund page")
print("second Send accepted:", t2, "-> turns of OneTask agent:", [t for t, v in w.turns.items() if v["agent"] == d])
# turn 1 finishes; Plan.DeleteDone = "OneTask agents whose turn is Done"
w.turns[first[0]]["state"] = "done"
delete_done = [a for a, v in w.agents.items() if v["lifetime"][0] == "onetask" and not v["deleted"]
               and any(t["agent"] == a and t["state"] == "done" for t in w.turns.values())]
print("Plan.DeleteDone:", delete_done)
for a in delete_done: w.delete(a)
print("agent deleted:", w.agents[d]["deleted"], "; turn", t2, "state:", w.turns[t2]["state"],
      "-> WaitTurn(", t2, ") by lead never returns Done (no rule ends turns of deleted agents)")
