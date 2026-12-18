---------------------------- MODULE LoginKeeper ----------------------------
EXTENDS Integers

CONSTANTS Logins

VARIABLES
  logins,
  hasCred,
  podLogin,
  turnState,
  lastDispatchValid

vars == <<logins, hasCred, podLogin, turnState, lastDispatchValid>>

States == {"needs_human", "ready", "cooling"}
TurnStates == {"queued", "running", "done"}

Init ==
  /\ logins = [l \in Logins |-> "needs_human"]
  /\ hasCred = [l \in Logins |-> FALSE]
  /\ podLogin = "none"
  /\ turnState = "queued"
  /\ lastDispatchValid = TRUE

KeeperPublishCred(l) ==
  /\ hasCred' = [hasCred EXCEPT ![l] = TRUE]
  /\ logins' = IF logins[l] = "cooling" THEN logins ELSE [logins EXCEPT ![l] = "ready"]
  /\ UNCHANGED <<podLogin, turnState, lastDispatchValid>>

KeeperNeedsLogin(l) ==
  /\ logins' = [logins EXCEPT ![l] = "needs_human"]
  /\ hasCred' = [hasCred EXCEPT ![l] = FALSE]
  /\ UNCHANGED <<podLogin, turnState, lastDispatchValid>>

DeliverAndDispatch(l) ==
  /\ turnState = "queued"
  /\ logins[l] = "ready"
  /\ hasCred[l]
  /\ podLogin' = l
  /\ turnState' = "running"
  /\ lastDispatchValid' = (logins[l] = "ready" /\ hasCred[l])
  /\ UNCHANGED <<logins, hasCred>>

TurnComplete ==
  /\ turnState = "running"
  /\ podLogin \in Logins
  /\ turnState' = "done"
  /\ UNCHANGED <<logins, hasCred, podLogin, lastDispatchValid>>

TurnLimited ==
  /\ turnState = "running"
  /\ podLogin \in Logins
  /\ logins' = [logins EXCEPT ![podLogin] = "cooling"]
  /\ turnState' = "queued"
  /\ UNCHANGED <<hasCred, podLogin, lastDispatchValid>>

TurnAuthRequired ==
  /\ turnState = "running"
  /\ podLogin \in Logins
  /\ logins' = [logins EXCEPT ![podLogin] = "needs_human"]
  /\ hasCred' = [hasCred EXCEPT ![podLogin] = FALSE]
  /\ turnState' = "queued"
  /\ UNCHANGED <<podLogin, lastDispatchValid>>

EndCooling(l) ==
  /\ logins[l] = "cooling"
  /\ logins' = [logins EXCEPT ![l] = IF hasCred[l] THEN "ready" ELSE "needs_human"]
  /\ UNCHANGED <<hasCred, podLogin, turnState, lastDispatchValid>>

CredExpire(l) ==
  /\ hasCred[l]
  /\ hasCred' = [hasCred EXCEPT ![l] = FALSE]
  /\ logins' = IF logins[l] = "ready" THEN [logins EXCEPT ![l] = "needs_human"] ELSE logins
  /\ UNCHANGED <<podLogin, turnState, lastDispatchValid>>

SubmitNewTurn ==
  /\ turnState = "done"
  /\ turnState' = "queued"
  /\ UNCHANGED <<logins, hasCred, podLogin, lastDispatchValid>>

Next ==
  \/ \E l \in Logins : KeeperPublishCred(l)
  \/ \E l \in Logins : KeeperNeedsLogin(l)
  \/ \E l \in Logins : DeliverAndDispatch(l)
  \/ TurnComplete
  \/ TurnLimited
  \/ TurnAuthRequired
  \/ \E l \in Logins : EndCooling(l)
  \/ \E l \in Logins : CredExpire(l)
  \/ SubmitNewTurn

Spec == Init /\ [][Next]_vars

TypeOK ==
  /\ logins \in [Logins -> States]
  /\ hasCred \in [Logins -> BOOLEAN]
  /\ podLogin \in (Logins \cup {"none"})
  /\ turnState \in TurnStates
  /\ lastDispatchValid \in BOOLEAN

ReadyRequiresFreshCred ==
  \A l \in Logins : (logins[l] = "ready") => hasCred[l]

NeedsHumanHasNoCred ==
  \A l \in Logins : (logins[l] = "needs_human") => ~hasCred[l]

EveryDispatchValid ==
  lastDispatchValid

=============================================================================
