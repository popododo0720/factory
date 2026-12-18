------------------------ MODULE WatchCircuitBreaker ------------------------
EXTENDS Integers

CONSTANTS Hashes, MaxRepeat, MaxTrips

VARIABLES
  state,
  workerBusy,
  evalActive,
  lastHash,
  streak,
  tripCount,
  escalations,
  workerCanReadEval

vars == <<state, workerBusy, evalActive, lastHash, streak, tripCount, escalations, workerCanReadEval>>

States == {"idle", "checking", "evaluating", "tripped", "paused"}

Init ==
  /\ state = "idle"
  /\ workerBusy = FALSE
  /\ evalActive = FALSE
  /\ lastHash = ""
  /\ streak = 0
  /\ tripCount = 0
  /\ escalations = 0
  /\ workerCanReadEval = FALSE

StartCheck ==
  /\ state = "idle"
  /\ ~workerBusy
  /\ state' = "checking"
  /\ workerBusy' = TRUE
  /\ UNCHANGED <<evalActive, lastHash, streak, tripCount, escalations, workerCanReadEval>>

CheckComplete ==
  /\ state = "checking"
  /\ state' = "evaluating"
  /\ workerBusy' = FALSE
  /\ evalActive' = TRUE
  /\ UNCHANGED <<lastHash, streak, tripCount, escalations, workerCanReadEval>>

CheckFail(h) ==
  /\ state = "checking"
  /\ LET nextStreak == IF lastHash = h THEN streak + 1 ELSE 1
     IN
       /\ (nextStreak < MaxRepeat \/ tripCount < MaxTrips)
       /\ lastHash' = h
       /\ streak' = nextStreak
       /\ workerBusy' = FALSE
       /\ IF nextStreak >= MaxRepeat
            THEN
              /\ state' = "tripped"
              /\ tripCount' = tripCount + 1
              /\ escalations' = escalations + 1
            ELSE
              /\ state' = "idle"
              /\ UNCHANGED <<tripCount, escalations>>
       /\ UNCHANGED <<evalActive, workerCanReadEval>>

EvalPass ==
  /\ state = "evaluating"
  /\ state' = "idle"
  /\ evalActive' = FALSE
  /\ lastHash' = ""
  /\ streak' = 0
  /\ UNCHANGED <<workerBusy, tripCount, escalations, workerCanReadEval>>

EvalFail(h) ==
  /\ state = "evaluating"
  /\ LET nextStreak == IF lastHash = h THEN streak + 1 ELSE 1
     IN
       /\ (nextStreak < MaxRepeat \/ tripCount < MaxTrips)
       /\ lastHash' = h
       /\ streak' = nextStreak
       /\ evalActive' = FALSE
       /\ IF nextStreak >= MaxRepeat
            THEN
              /\ state' = "tripped"
              /\ tripCount' = tripCount + 1
              /\ escalations' = escalations + 1
            ELSE
              /\ state' = "idle"
              /\ UNCHANGED <<tripCount, escalations>>
       /\ UNCHANGED <<workerBusy, workerCanReadEval>>

Reset ==
  /\ state \in {"idle", "tripped", "paused"}
  /\ state' = "idle"
  /\ lastHash' = ""
  /\ streak' = 0
  /\ UNCHANGED <<workerBusy, evalActive, tripCount, escalations, workerCanReadEval>>

Pause ==
  /\ state \in {"idle", "tripped"}
  /\ state' = "paused"
  /\ UNCHANGED <<workerBusy, evalActive, lastHash, streak, tripCount, escalations, workerCanReadEval>>

ExternalTurnStart ==
  /\ ~workerBusy
  /\ state # "checking"
  /\ workerBusy' = TRUE
  /\ UNCHANGED <<state, evalActive, lastHash, streak, tripCount, escalations, workerCanReadEval>>

ExternalTurnEnd ==
  /\ workerBusy
  /\ state # "checking"
  /\ workerBusy' = FALSE
  /\ UNCHANGED <<state, evalActive, lastHash, streak, tripCount, escalations, workerCanReadEval>>

Next ==
  \/ StartCheck
  \/ CheckComplete
  \/ \E h \in Hashes : CheckFail(h)
  \/ EvalPass
  \/ \E h \in Hashes : EvalFail(h)
  \/ Reset
  \/ Pause
  \/ ExternalTurnStart
  \/ ExternalTurnEnd

Spec == Init /\ [][Next]_vars

TypeOK ==
  /\ state \in States
  /\ workerBusy \in BOOLEAN
  /\ evalActive \in BOOLEAN
  /\ lastHash \in (Hashes \cup {""})
  /\ streak \in 0..MaxRepeat
  /\ tripCount \in 0..MaxTrips
  /\ escalations \in 0..MaxTrips
  /\ workerCanReadEval \in BOOLEAN

NoWatchCycleWhenTrippedOrPaused ==
  (state \in {"tripped", "paused"}) => ~evalActive

SingleActivePhase ==
  /\ (evalActive <=> (state = "evaluating"))
  /\ ((state = "checking") => workerBusy)

SealedEvalIsolation ==
  ~workerCanReadEval

CircuitBreakerExactThreshold ==
  /\ ((state = "tripped") => (streak = MaxRepeat /\ lastHash # ""))
  /\ ((state \in {"idle", "checking", "evaluating"}) => (streak < MaxRepeat))

EscalationExactOncePerTrip ==
  escalations = tripCount

StreakHashConsistency ==
  (streak = 0) <=> (lastHash = "")

=============================================================================
