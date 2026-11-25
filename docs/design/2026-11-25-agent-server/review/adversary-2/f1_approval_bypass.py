import sys; sys.path.insert(0, "/tmp/interrogate-2")
from model import World, req
w = World()
# usage.sh: lead yes/yes, builder under lead: standing yes, disposable approval
_, lead = w.spawn("human", req(None, "lead", ("standing","always"), ["git-token"], "claude", "yes", "yes"))
_, builder = w.spawn("human", req(lead, "builder", ("standing","always"), [], "claude", "approval", "yes"))
print("builder direct disposable:", w.spawn(builder, req(builder, "tmp-scraper", ("onetask","scrape"), login="claude")))
# builder mints a standing child whose policy EQUALS its own (allowed: does not exceed)
k, proxy = w.spawn(builder, req(builder, "proxy", ("standing","on_demand"), [], "claude", "approval", "no"))
print("builder mints proxy:", k, proxy)
# builder may write to its descendant: tell proxy to run the disposable
print("builder Send to proxy allowed:", w.send(builder, proxy, "factory run tmp-scraper ...") is not None)
k, ap = w.spawn(proxy, req(proxy, "tmp-scraper", ("onetask","scrape"), login="claude"))
print("proxy disposable ->", k, ap, "approver =", w.approvals[ap]["approver"], "(builder itself)")
print("builder approves:", w.decide(builder, ap, True))
print("lead ever asked?", any(a["approver"] == lead for a in w.approvals.values()))
for k2 in w.approvals: print(k2, w.approvals[k2]["approver"], w.approvals[k2]["state"])
