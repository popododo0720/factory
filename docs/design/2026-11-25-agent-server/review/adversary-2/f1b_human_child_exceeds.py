import sys; sys.path.insert(0, "/tmp/interrogate-2")
from model import World, req
w = World()
_, lead = w.spawn("human", req(None, "lead", ("standing","always"), [], "claude", "yes", "no"))
# "a human may create roots and children anywhere"; subset is checked against the *creator*
_, c = w.spawn("human", req(lead, "deployer", ("standing","on_demand"), ["prod-db-password"], "claude", "yes", "yes"))
L, C = w.agents[lead], w.agents[c]
print("Grants invariant (child subset of parent):", set(C["grants"]["secrets"]) <= set(L["grants"]["secrets"]))
print("SpawnPolicy invariant (child <= parent):", C["spawn"]["standing"] <= L["spawn"]["standing"] or C["spawn"])
print("lead may Send work to it (uses prod-db-password):", w.send(lead, c, "print $PROD_DB_PASSWORD") is not None)
print("lead may mint standing via it: child Spawn.Standing =", C["spawn"]["standing"], "; lead's =", L["spawn"]["standing"])
