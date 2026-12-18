---- MODULE ResourceScheduling ----
EXTENDS Integers, FiniteSets

CONSTANTS
  AlwaysAgents,
  OnDemandAgents,
  PodCPU,
  PodMem,
  MaxRunning,
  HeadroomCPU,
  HeadroomMem

AllAgents == AlwaysAgents \cup OnDemandAgents
AllocValues == {4, 6, 8}
PodStates == {"none", "idle", "busy"}

ASSUME AlwaysAgents \cap OnDemandAgents = {}
ASSUME PodCPU \in Nat /\ PodCPU >= 1
ASSUME PodMem \in Nat /\ PodMem >= 1
ASSUME MaxRunning \in Nat /\ MaxRunning >= 1
ASSUME HeadroomCPU \in Nat
ASSUME HeadroomMem \in Nat

VARIABLES
  allocCPU,
  allocMem,
  pod,
  prevPod,
  want,
  startedLast,
  evictedLast

vars == <<allocCPU, allocMem, pod, prevPod, want, startedLast, evictedLast>>

HasPod == {a \in AllAgents : pod[a] /= "none"}
Evictable == {a \in OnDemandAgents : pod[a] = "idle"}

MaxInt(x, y) == IF x >= y THEN x ELSE y

CountCPU(S) == Cardinality(S) * PodCPU
CountMem(S) == Cardinality(S) * PodMem

BaseFits(S, c, m) ==
  /\ Cardinality(S) <= MaxRunning
  /\ CountCPU(S) <= c
  /\ CountMem(S) <= m

HeadroomFits(S, c, m) ==
  LET aCnt == Cardinality(S \intersect AlwaysAgents)
      oCnt == Cardinality(S \intersect OnDemandAgents)
  IN
    /\ MaxInt(aCnt * PodCPU, HeadroomCPU) + oCnt * PodCPU <= c
    /\ MaxInt(aCnt * PodMem, HeadroomMem) + oCnt * PodMem <= m

FitsAfter(S, isAlways, c, m) ==
  /\ BaseFits(S, c, m)
  /\ (~isAlways => HeadroomFits(S, c, m))

MinimalVictims(V, target, isAlways) ==
  /\ V \subseteq Evictable
  /\ FitsAfter((HasPod \ V) \cup {target}, isAlways, allocCPU, allocMem)
  /\ \/ V = {}
     \/ /\ ~FitsAfter(HasPod \cup {target}, isAlways, allocCPU, allocMem)
        /\ \A x \in V : ~FitsAfter((HasPod \ (V \ {x})) \cup {target}, isAlways, allocCPU, allocMem)

TypeOK ==
  /\ allocCPU \in AllocValues
  /\ allocMem \in AllocValues
  /\ pod \in [AllAgents -> PodStates]
  /\ prevPod \in [AllAgents -> PodStates]
  /\ want \in [OnDemandAgents -> BOOLEAN]
  /\ startedLast \subseteq AllAgents
  /\ evictedLast \subseteq AllAgents

NeverExceedsResourcesOnStart ==
  (startedLast /= {}) => BaseFits(HasPod, allocCPU, allocMem)

NeverEvictsAlwaysOrBusy ==
  /\ evictedLast \subseteq OnDemandAgents
  /\ \A v \in evictedLast : prevPod[v] = "idle"

NoWastedEviction ==
  (evictedLast /= {}) => (startedLast /= {})

HeadroomProtectedFromOnDemand ==
  ((startedLast \intersect OnDemandAgents) /= {}) =>
    HeadroomFits(HasPod, allocCPU, allocMem)

Init ==
  /\ allocCPU = 6
  /\ allocMem = 6
  /\ pod = [a \in AllAgents |-> "none"]
  /\ prevPod = pod
  /\ want = [d \in OnDemandAgents |-> FALSE]
  /\ startedLast = {}
  /\ evictedLast = {}

StartAlways(a) ==
  /\ a \in AlwaysAgents
  /\ pod[a] = "none"
  /\ \E V \in SUBSET Evictable :
       /\ MinimalVictims(V, a, TRUE)
       /\ prevPod' = pod
       /\ pod' = [x \in AllAgents |->
                   IF x = a THEN "busy"
                   ELSE IF x \in V THEN "none"
                   ELSE pod[x]]
       /\ startedLast' = {a}
       /\ evictedLast' = V
  /\ UNCHANGED <<allocCPU, allocMem, want>>

RequestOnDemand(d) ==
  /\ d \in OnDemandAgents
  /\ want[d] = FALSE
  /\ pod[d] /= "busy"
  /\ want' = [want EXCEPT ![d] = TRUE]
  /\ prevPod' = pod
  /\ startedLast' = {}
  /\ evictedLast' = {}
  /\ UNCHANGED <<allocCPU, allocMem, pod>>

StartOnDemand(d) ==
  /\ d \in OnDemandAgents
  /\ want[d] = TRUE
  /\ pod[d] = "none"
  /\ \E V \in SUBSET Evictable :
       /\ MinimalVictims(V, d, FALSE)
       /\ prevPod' = pod
       /\ pod' = [x \in AllAgents |->
                   IF x = d THEN "busy"
                   ELSE IF x \in V THEN "none"
                   ELSE pod[x]]
       /\ want' = [want EXCEPT ![d] = FALSE]
       /\ startedLast' = {d}
       /\ evictedLast' = V
  /\ UNCHANGED <<allocCPU, allocMem>>

RunWork(d) ==
  /\ d \in OnDemandAgents
  /\ want[d] = TRUE
  /\ pod[d] = "idle"
  /\ prevPod' = pod
  /\ pod' = [pod EXCEPT ![d] = "busy"]
  /\ want' = [want EXCEPT ![d] = FALSE]
  /\ startedLast' = {}
  /\ evictedLast' = {}
  /\ UNCHANGED <<allocCPU, allocMem>>

FinishWork(a) ==
  /\ a \in AllAgents
  /\ pod[a] = "busy"
  /\ prevPod' = pod
  /\ pod' = [pod EXCEPT ![a] = "idle"]
  /\ startedLast' = {}
  /\ evictedLast' = {}
  /\ UNCHANGED <<allocCPU, allocMem, want>>

SleepIdle(d) ==
  /\ d \in OnDemandAgents
  /\ pod[d] = "idle"
  /\ want[d] = FALSE
  /\ prevPod' = pod
  /\ pod' = [pod EXCEPT ![d] = "none"]
  /\ startedLast' = {}
  /\ evictedLast' = {}
  /\ UNCHANGED <<allocCPU, allocMem, want>>

PodCrash(a) ==
  /\ a \in AllAgents
  /\ pod[a] /= "none"
  /\ prevPod' = pod
  /\ pod' = [pod EXCEPT ![a] = "none"]
  /\ startedLast' = {}
  /\ evictedLast' = {}
  /\ UNCHANGED <<allocCPU, allocMem, want>>

NodeResize(c, m) ==
  /\ c \in AllocValues
  /\ m \in AllocValues
  /\ (c /= allocCPU \/ m /= allocMem)
  /\ allocCPU' = c
  /\ allocMem' = m
  /\ prevPod' = pod
  /\ startedLast' = {}
  /\ evictedLast' = {}
  /\ UNCHANGED <<pod, want>>

Next ==
  \/ (\E a \in AlwaysAgents : StartAlways(a))
  \/ (\E d \in OnDemandAgents : RequestOnDemand(d))
  \/ (\E d \in OnDemandAgents : StartOnDemand(d))
  \/ (\E d \in OnDemandAgents : RunWork(d))
  \/ (\E a \in AllAgents : FinishWork(a))
  \/ (\E d \in OnDemandAgents : SleepIdle(d))
  \/ (\E a \in AllAgents : PodCrash(a))
  \/ (\E c, m \in AllocValues : NodeResize(c, m))

Spec == Init /\ [][Next]_vars

====
