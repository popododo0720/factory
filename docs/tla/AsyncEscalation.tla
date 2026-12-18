---- MODULE AsyncEscalation ----
EXTENDS Integers, FiniteSets

CONSTANTS
  Agents,
  MaxRunningPods,
  MaxSeq

Parent(a) ==
  CASE a = "L3" -> "L2"
    [] a = "L4" -> "L3"
    [] OTHER -> "none"

ASSUME MaxRunningPods \in Nat /\ MaxRunningPods >= 1
ASSUME MaxSeq \in Nat /\ MaxSeq >= 1

TurnIDs == 1..MaxSeq
TurnStates == {"unused", "queued", "running", "completed", "failed"}
WaitReasons == {"none", "pod_starting", "capacity", "login_not_ready"}
LoginStates == {"ready", "cooling", "needs_human"}

VARIABLES
  pods,
  login,
  nextSeq,
  turns,
  done

vars == <<pods, login, nextSeq, turns, done>>

ActiveIDs == {t \in TurnIDs : turns[t].state /= "unused"}
RunningOf(a) == {t \in ActiveIDs : turns[t].agent = a /\ turns[t].state = "running"}
OpenOf(a) == {t \in ActiveIDs : turns[t].agent = a /\ turns[t].state \in {"queued", "running"}}
QueuedList == {t \in ActiveIDs : turns[t].state = "queued"}

Busy(a) == RunningOf(a) /= {}
Idle(a) == a \in pods /\ OpenOf(a) = {}

BlockedWaitingSync(a) ==
  \E child \in ActiveIDs :
    turns[child].from = a /\ turns[child].async = FALSE /\ turns[child].state = "queued"

Evictable(a) ==
  a \in pods /\ ~Busy(a) /\
  (OpenOf(a) = {} \/
   (\E t \in OpenOf(a) : turns[t].state = "queued" /\ turns[t].reason = "login_not_ready"))

TypeOK ==
  /\ pods \subseteq Agents
  /\ login \in LoginStates
  /\ nextSeq \in 1..(MaxSeq + 1)
  /\ done \in BOOLEAN
  /\ \A t \in TurnIDs :
       /\ turns[t].agent \in Agents
       /\ turns[t].from \in (Agents \cup {"human"})
       /\ turns[t].async \in BOOLEAN
       /\ turns[t].state \in TurnStates
       /\ turns[t].reason \in WaitReasons

PodLimitRespected ==
  Cardinality(pods) <= MaxRunningPods

AsyncNeverDropped ==
  \A t \in ActiveIDs :
    (turns[t].async = TRUE) => (turns[t].state /= "failed")

NoBlockingDeadlock ==
  (\E a \in Agents : BlockedWaitingSync(a)) =>
    \/ login /= "ready"
    \/ (\E a \in Agents : Busy(a) /\ ~BlockedWaitingSync(a))
    \/ (\E a \in Agents, t \in QueuedList :
          turns[t].agent = a /\
          ((turns[t].async = FALSE /\ turns[t].from \in Agents /\ ~(a \in pods) /\ turns[t].reason = "none") \/
           (a \in pods /\ ~Busy(a))))

Init ==
  /\ pods = {}
  /\ login = "ready"
  /\ nextSeq = 1
  /\ turns = [t \in TurnIDs |-> [agent |-> "L2", from |-> "human", async |-> TRUE, state |-> "unused", reason |-> "none"]]
  /\ done = FALSE

SubmitHuman(a) ==
  /\ ~done
  /\ nextSeq <= MaxSeq
  /\ turns' = [turns EXCEPT ![nextSeq] = [agent |-> a, from |-> "human", async |-> FALSE, state |-> "queued", reason |-> "none"]]
  /\ nextSeq' = nextSeq + 1
  /\ UNCHANGED <<pods, login, done>>

SubmitSync(from, to) ==
  /\ ~done
  /\ nextSeq <= MaxSeq
  /\ Busy(from)
  /\ to \in Agents
  /\ Parent(to) = from
  /\ turns' = [turns EXCEPT ![nextSeq] = [agent |-> to, from |-> from, async |-> FALSE, state |-> "queued", reason |-> "none"]]
  /\ nextSeq' = nextSeq + 1
  /\ UNCHANGED <<pods, login, done>>

SubmitAsyncReport(from) ==
  /\ ~done
  /\ nextSeq <= MaxSeq
  /\ Busy(from)
  /\ Parent(from) \in Agents
  /\ turns' = [turns EXCEPT ![nextSeq] = [agent |-> Parent(from), from |-> from, async |-> TRUE, state |-> "queued", reason |-> "none"]]
  /\ nextSeq' = nextSeq + 1
  /\ UNCHANGED <<pods, login, done>>

SubmitAsyncDown(from, to) ==
  /\ ~done
  /\ nextSeq <= MaxSeq
  /\ Busy(from)
  /\ to \in Agents
  /\ Parent(to) = from
  /\ turns' = [turns EXCEPT ![nextSeq] = [agent |-> to, from |-> from, async |-> TRUE, state |-> "queued", reason |-> "none"]]
  /\ nextSeq' = nextSeq + 1
  /\ UNCHANGED <<pods, login, done>>

ScheduleDispatch(t) ==
  /\ ~done
  /\ t \in QueuedList
  /\ LET a == turns[t].agent IN
     /\ ~Busy(a)
     /\ \A older \in QueuedList : ~(turns[older].agent = a /\ older < t)
     /\ login = "ready"
     /\ a \in pods
     /\ turns' = [turns EXCEPT ![t].state = "running", ![t].reason = "none"]
     /\ UNCHANGED <<pods, login, nextSeq, done>>

ScheduleStartPod(t) ==
  /\ ~done
  /\ t \in QueuedList
  /\ LET a == turns[t].agent IN
     /\ ~Busy(a)
     /\ \A older \in QueuedList : ~(turns[older].agent = a /\ older < t)
     /\ login = "ready"
     /\ ~(a \in pods)
     /\ Cardinality(pods) < MaxRunningPods
     /\ pods' = pods \cup {a}
     /\ turns' = [turns EXCEPT ![t].reason = "pod_starting"]
     /\ UNCHANGED <<login, nextSeq, done>>

ScheduleEvictAndStart(t, victim) ==
  /\ ~done
  /\ t \in QueuedList
  /\ LET a == turns[t].agent IN
     /\ ~Busy(a)
     /\ \A older \in QueuedList : ~(turns[older].agent = a /\ older < t)
     /\ login = "ready"
     /\ ~(a \in pods)
     /\ Cardinality(pods) >= MaxRunningPods
     /\ victim \in Agents
     /\ victim /= a
     /\ Evictable(victim)
     /\ pods' = (pods \ {victim}) \cup {a}
     /\ turns' = [turns EXCEPT ![t].reason = "pod_starting"]
     /\ UNCHANGED <<login, nextSeq, done>>

ScheduleWaitOrFailCapacity(t) ==
  /\ ~done
  /\ t \in QueuedList
  /\ LET a == turns[t].agent IN
     /\ ~Busy(a)
     /\ \A older \in QueuedList : ~(turns[older].agent = a /\ older < t)
     /\ login = "ready"
     /\ ~(a \in pods)
     /\ Cardinality(pods) >= MaxRunningPods
     /\ \A v \in Agents : ~Evictable(v)
     /\ IF turns[t].from \in Agents /\ turns[t].async = FALSE
        THEN turns' = [turns EXCEPT ![t].state = "failed", ![t].reason = "none"]
        ELSE turns' = [turns EXCEPT ![t].reason = "capacity"]
     /\ UNCHANGED <<pods, login, nextSeq, done>>

ScheduleWaitOrFailLogin(t) ==
  /\ ~done
  /\ t \in QueuedList
  /\ LET a == turns[t].agent IN
     /\ ~Busy(a)
     /\ \A older \in QueuedList : ~(turns[older].agent = a /\ older < t)
     /\ login /= "ready"
     /\ IF turns[t].from \in Agents /\ turns[t].async = FALSE
        THEN turns' = [turns EXCEPT ![t].state = "failed", ![t].reason = "none"]
        ELSE turns' = [turns EXCEPT ![t].reason = "login_not_ready"]
     /\ UNCHANGED <<pods, login, nextSeq, done>>

FinishTurn(t) ==
  /\ ~done
  /\ t \in ActiveIDs
  /\ turns[t].state = "running"
  /\ ~BlockedWaitingSync(turns[t].agent)
  /\ turns' = [turns EXCEPT ![t].state = "completed", ![t].reason = "none"]
  /\ UNCHANGED <<pods, login, nextSeq, done>>

SleepIdlePod(a) ==
  /\ ~done
  /\ Idle(a)
  /\ pods' = pods \ {a}
  /\ UNCHANGED <<login, nextSeq, turns, done>>

LoginCool ==
  /\ ~done
  /\ login = "ready"
  /\ login' = "cooling"
  /\ UNCHANGED <<pods, nextSeq, turns, done>>

LoginNeedsHuman ==
  /\ ~done
  /\ login = "cooling"
  /\ login' = "needs_human"
  /\ UNCHANGED <<pods, nextSeq, turns, done>>

LoginRecover ==
  /\ ~done
  /\ login \in {"cooling", "needs_human"}
  /\ login' = "ready"
  /\ UNCHANGED <<pods, nextSeq, turns, done>>

MarkDone ==
  /\ ~done
  /\ nextSeq > MaxSeq
  /\ QueuedList = {}
  /\ \A a \in Agents : ~Busy(a)
  /\ done' = TRUE
  /\ UNCHANGED <<pods, login, nextSeq, turns>>

StutterDone ==
  /\ done
  /\ UNCHANGED vars

Next ==
  \/ (\E a \in Agents : SubmitHuman(a))
  \/ (\E from, to \in Agents : SubmitSync(from, to))
  \/ (\E from \in Agents : SubmitAsyncReport(from))
  \/ (\E from, to \in Agents : SubmitAsyncDown(from, to))
  \/ (\E t \in ActiveIDs : ScheduleDispatch(t))
  \/ (\E t \in ActiveIDs : ScheduleStartPod(t))
  \/ (\E t \in ActiveIDs, v \in Agents : ScheduleEvictAndStart(t, v))
  \/ (\E t \in ActiveIDs : ScheduleWaitOrFailCapacity(t))
  \/ (\E t \in ActiveIDs : ScheduleWaitOrFailLogin(t))
  \/ (\E t \in ActiveIDs : FinishTurn(t))
  \/ (\E a \in Agents : SleepIdlePod(a))
  \/ LoginCool
  \/ LoginNeedsHuman
  \/ LoginRecover
  \/ MarkDone
  \/ StutterDone

Spec == Init /\ [][Next]_vars

====
