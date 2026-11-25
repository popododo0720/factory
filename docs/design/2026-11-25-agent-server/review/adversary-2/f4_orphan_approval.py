import sys; sys.path.insert(0, "/tmp/interrogate-2")
from model import World, req
w = World()
_, lead = w.spawn("human", req(None, "lead", ("standing","always"), [], "claude", "approval", "yes"))
# lead runs a disposable D that may mint standing helpers (policy <= lead's: allowed)
k, ap0 = w.spawn(lead, req(lead, "D", ("onetask","survey 3 repos"), [], "claude", "approval", "yes"))
D = w.decide("human", ap0, True)
# D mints a standing helper H, hands it work with Send (returns at once), H asks for a disposable
_, H = w.spawn(D, req(D, "H", ("standing","on_demand"), [], "claude", "approval", "no"))
w.send(D, H, "scrape pages")
k, ap = w.spawn(H, req(H, "tmp", ("onetask","scrape"), login="claude"))
print("H's request:", k, ap, "approver =", w.approvals[ap]["approver"], "= D, a OneTask agent")
print("D not in WaitTurn -> 'else through a turn': a 2nd turn for a OneTask agent:", w.send("server", D, f"approve {ap}?", True))
# D's only turn ends -> DeleteDone deletes D and its subtree (incl. standing H)
w.turns[[t for t,v in w.turns.items() if v['agent']==D][0]]["state"] = "done"
w.delete(D)
print("D deleted:", w.agents[D]["deleted"], " H (standing, minted) deleted:", w.agents[H]["deleted"])
print("approval", ap, "state after deletion:", w.approvals[ap]["state"], "(nothing in Plan/DeleteAgent touches approvals)")
new = w.decide("human", ap, True)
print("human approves later -> created", new, "with parent", w.agents[new]["parent"],
      "deleted parent:", w.agents[w.agents[new]["parent"]]["deleted"])
