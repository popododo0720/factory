---- MODULE FvrunSupervisor ----
EXTENDS Naturals

\* Models selftest's fvrun guard (`fvrun_guard` + `sup_py`) racing against:
\*   1) delayed child marker publishing (`sh` forks `mv` holding `.fg.lock` fd 3 BEFORE `cmd` marker exists)
\*   2) wall-clock / early guard timeout while supervisor or children are still shutting down
\*   3) `prctl(PR_SET_CHILD_SUBREAPER)` failure
\*
\* Contrast toggles (`FALSE` / `TRUE` in bug *.cfg) reproduce every `#194 r1` block:
\*   CheckSubreaper = TRUE   (FALSE: ignore failed subreaper check -> orphans escape to PID 1)
\*   MarkerOnlyReap = FALSE  (TRUE: head `133d887` only killed PID read from `cmd` marker)
\*   WaitSupLock    = TRUE   (FALSE: head `133d887` skipped `sup.lock` barrier -> guard inspects/deletes $mk early)

CONSTANTS
    CheckSubreaper,
    MarkerOnlyReap,
    WaitSupLock

VARIABLES
    guardPC,        \* "init", "wait_ready", "wait_cmd", "send_term", "wait_rc", "wait_barrier", "inspect", "done"
    supPC,          \* "start", "check_sub", "ready", "wait_go", "running", "kill_fv", "reap", "write_rc", "exited"
    fvState,        \* "idle", "running", "stopped", "dead"
    shState,        \* "idle", "before_mv", "sleep", "dead"
    mvState,        \* "idle", "running", "dead"
    subreaperOk,    \* nondeterministic OS prctl(PR_SET_CHILD_SUBREAPER) result
    isSubreaper,    \* TRUE iff kernel subreaper attribute is active on supervisor
    supLockHeld,    \* TRUE while sup_py holds blocking sup.lock
    supReady,       \* TRUE once sup.ready exists
    goSent,         \* TRUE once guard wrote GO to fd 9
    termOrEofSent,  \* TRUE once guard wrote TERM or closed fd 9
    cmdMarker,      \* TRUE once mv published $mk/cmd
    rcWritten,      \* TRUE once sup_py atomically wrote $mk/rc
    clockJumped     \* TRUE if wall-clock jumped or guard timed out early

vars == <<guardPC, supPC, fvState, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

FgLockHeld ==
    fvState \in {"running", "stopped"} \/ shState \in {"before_mv", "sleep"} \/ mvState = "running"

Init ==
    /\ guardPC = "init"
    /\ supPC = "start"
    /\ fvState = "idle"
    /\ shState = "idle"
    /\ mvState = "idle"
    /\ subreaperOk \in BOOLEAN
    /\ isSubreaper = FALSE
    /\ supLockHeld = FALSE
    /\ supReady = FALSE
    /\ goSent = FALSE
    /\ termOrEofSent = FALSE
    /\ cmdMarker = FALSE
    /\ rcWritten = FALSE
    /\ clockJumped = FALSE

\* --- Supervisor lifecycle ---
SupAcquireLock ==
    /\ supPC = "start"
    /\ supLockHeld' = TRUE
    /\ supPC' = "check_sub"
    /\ UNCHANGED <<guardPC, fvState, shState, mvState, subreaperOk, isSubreaper, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

SupCheckSubreaper ==
    /\ supPC = "check_sub"
    /\ isSubreaper' = subreaperOk
    /\ IF CheckSubreaper /\ ~subreaperOk THEN
           \* Fail before writing sup.ready or starting fvrun
           /\ rcWritten' = TRUE
           /\ supPC' = "exited"
           /\ supLockHeld' = FALSE
           /\ UNCHANGED supReady
       ELSE
           /\ supReady' = TRUE
           /\ supPC' = "wait_go"
           /\ UNCHANGED <<rcWritten, supLockHeld>>
    /\ UNCHANGED <<guardPC, fvState, shState, mvState, subreaperOk, goSent, termOrEofSent, cmdMarker, clockJumped>>

SupStartFvrun ==
    /\ supPC = "wait_go"
    /\ goSent
    /\ supPC' = "running"
    /\ fvState' = "running"
    /\ shState' = "before_mv"
    /\ UNCHANGED <<guardPC, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

\* Models subprocess.Popen OSError / failure starting fvrun
SupStartFvrunFail ==
    /\ supPC = "wait_go"
    /\ goSent
    /\ supPC' = "reap"
    /\ fvState' = "idle"
    /\ UNCHANGED <<guardPC, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

\* Supervisor receives EOF/TERM before GO arrives (or after subreaper abort)
SupAbortBeforeGo ==
    /\ supPC \in {"start", "check_sub", "wait_go"}
    /\ termOrEofSent
    /\ ~goSent
    /\ supPC' = "reap"
    /\ UNCHANGED <<guardPC, fvState, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

\* Child process lifecycle inside fvrun's group
ShForksMv ==
    /\ fvState = "running"
    /\ shState = "before_mv"
    /\ mvState = "idle"
    /\ mvState' = "running"
    /\ UNCHANGED <<guardPC, supPC, fvState, shState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

MvPublishesMarkerAndShSleeps ==
    /\ fvState \in {"running", "stopped"}
    /\ shState = "before_mv"
    /\ mvState = "running"
    /\ cmdMarker' = TRUE
    /\ mvState' = "dead"
    /\ shState' = "sleep"
    /\ UNCHANGED <<guardPC, supPC, fvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, rcWritten, clockJumped>>

\* Either normal TERM cleanup OR external SIGSTOP triggers timeout -> SIGKILL on fvrun
FvExternallyStopped ==
    /\ supPC = "running"
    /\ fvState = "running"
    /\ fvState' = "stopped"
    /\ UNCHANGED <<guardPC, supPC, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

SupTermNormalEndsAll ==
    /\ supPC = "running"
    /\ termOrEofSent
    /\ fvState = "running"
    /\ fvState' = "dead"
    /\ shState' = IF shState = "idle" THEN "idle" ELSE "dead"
    /\ mvState' = IF mvState = "idle" THEN "idle" ELSE "dead"
    /\ supPC' = "reap"
    /\ UNCHANGED <<guardPC, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

SupTimeoutKillsFvrun ==
    /\ supPC = "running"
    /\ termOrEofSent
    /\ fvState = "stopped"
    /\ fvState' = "dead"
    \* Children of killed fvrun are reparented to supervisor ONLY if isSubreaper = TRUE!
    \* If ~isSubreaper, they escape to PID 1 (Waitpid cannot reach them).
    /\ supPC' = "reap"
    /\ UNCHANGED <<guardPC, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

SupReap ==
    /\ supPC = "reap"
    /\ IF ~isSubreaper THEN
           \* Escaped to init: supervisor cannot kill or reap them
           /\ UNCHANGED <<shState, mvState>>
       ELSE IF MarkerOnlyReap THEN
           \* Head 133d887 bug: only reads $mk/cmd; misses mv running before cmdMarker and multi-hop children
           /\ shState' = IF (cmdMarker /\ shState = "sleep") THEN "dead" ELSE shState
           /\ UNCHANGED mvState
       ELSE
           \* Fixed: reaps ALL adopted children regardless of cmdMarker
           /\ shState' = IF shState = "idle" THEN "idle" ELSE "dead"
           /\ mvState' = IF mvState = "idle" THEN "idle" ELSE "dead"
    /\ supPC' = "write_rc"
    /\ UNCHANGED <<guardPC, fvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

SupWriteRcAndExit ==
    /\ supPC = "write_rc"
    /\ rcWritten' = TRUE
    /\ supLockHeld' = FALSE
    /\ supPC' = "exited"
    /\ UNCHANGED <<guardPC, fvState, shState, mvState, subreaperOk, isSubreaper, supReady, goSent, termOrEofSent, cmdMarker, clockJumped>>

\* --- Guard lifecycle in selftest ---
GuardStart ==
    /\ guardPC = "init"
    /\ guardPC' = "wait_ready"
    /\ UNCHANGED <<supPC, fvState, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

GuardReadyAndGo ==
    /\ guardPC = "wait_ready"
    /\ IF supReady THEN
           /\ goSent' = TRUE
           /\ guardPC' = "wait_cmd"
           /\ UNCHANGED termOrEofSent
       ELSE IF rcWritten THEN
           \* Subreaper failed early before supReady
           /\ termOrEofSent' = TRUE
           /\ guardPC' = "wait_rc"
           /\ UNCHANGED goSent
       ELSE FALSE
    /\ UNCHANGED <<supPC, fvState, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, cmdMarker, rcWritten, clockJumped>>

GuardCmdReady ==
    /\ guardPC = "wait_cmd"
    /\ cmdMarker
    /\ guardPC' = "send_term"
    /\ UNCHANGED <<supPC, fvState, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

GuardSendTermOrEarlyAbort ==
    /\ guardPC \in {"wait_ready", "wait_cmd", "send_term"}
    /\ termOrEofSent' = TRUE
    /\ guardPC' = "wait_rc"
    /\ UNCHANGED <<supPC, fvState, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, cmdMarker, rcWritten, clockJumped>>

GuardWaitRc ==
    /\ guardPC = "wait_rc"
    /\ rcWritten
    /\ guardPC' = IF WaitSupLock /\ supReady THEN "wait_barrier" ELSE "inspect"
    /\ UNCHANGED <<supPC, fvState, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

\* Models wall-clock jump (`date` +60s in Block 2) or early timeout aborting `upto`
\* Even if `upto` times out before `$mk/rc`, when `~supReady` and `~goSent` fvrun never started,
\* whereas if `supReady` the `sup.lock` barrier MUST still hold until supervisor exits!
GuardWallJumpOrEarlyTimeout ==
    /\ guardPC \in {"wait_ready", "wait_cmd", "wait_rc"}
    /\ ~clockJumped
    /\ clockJumped' = TRUE
    /\ termOrEofSent' = TRUE
    /\ guardPC' = IF WaitSupLock /\ supReady THEN "wait_barrier" ELSE "inspect"
    /\ UNCHANGED <<supPC, fvState, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, cmdMarker, rcWritten>>

GuardPassBarrier ==
    /\ guardPC = "wait_barrier"
    /\ ~supLockHeld
    /\ guardPC' = "inspect"
    /\ UNCHANGED <<supPC, fvState, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

GuardFinishInspect ==
    /\ guardPC = "inspect"
    /\ guardPC' = "done"
    /\ UNCHANGED <<supPC, fvState, shState, mvState, subreaperOk, isSubreaper, supLockHeld, supReady, goSent, termOrEofSent, cmdMarker, rcWritten, clockJumped>>

Terminated ==
    /\ guardPC = "done"
    /\ supPC = "exited"
    /\ UNCHANGED vars

Next ==
    \/ SupAcquireLock
    \/ SupCheckSubreaper
    \/ SupStartFvrun
    \/ SupStartFvrunFail
    \/ SupAbortBeforeGo
    \/ ShForksMv
    \/ MvPublishesMarkerAndShSleeps
    \/ FvExternallyStopped
    \/ SupTermNormalEndsAll
    \/ SupTimeoutKillsFvrun
    \/ SupReap
    \/ SupWriteRcAndExit
    \/ GuardStart
    \/ GuardReadyAndGo
    \/ GuardCmdReady
    \/ GuardSendTermOrEarlyAbort
    \/ GuardWaitRc
    \/ GuardWallJumpOrEarlyTimeout
    \/ GuardPassBarrier
    \/ GuardFinishInspect
    \/ Terminated

TypeOK ==
    /\ guardPC \in {"init", "wait_ready", "wait_cmd", "send_term", "wait_rc", "wait_barrier", "inspect", "done"}
    /\ supPC \in {"start", "check_sub", "wait_go", "running", "reap", "write_rc", "exited"}
    /\ fvState \in {"idle", "running", "stopped", "dead"}
    /\ shState \in {"idle", "before_mv", "sleep", "dead"}
    /\ mvState \in {"idle", "running", "dead"}
    /\ subreaperOk \in BOOLEAN
    /\ isSubreaper \in BOOLEAN
    /\ supLockHeld \in BOOLEAN
    /\ supReady \in BOOLEAN
    /\ goSent \in BOOLEAN
    /\ termOrEofSent \in BOOLEAN
    /\ cmdMarker \in BOOLEAN
    /\ rcWritten \in BOOLEAN
    /\ clockJumped \in BOOLEAN

\* When selftest inspects results or deletes $mk, NO process from fvrun/command/
\* supervisor may remain alive (whenever fvrun could have started) and .fg.lock must be free.
CleanAtInspect ==
    (guardPC \in {"inspect", "done"}) => (~FgLockHeld /\ (~goSent \/ supPC = "exited"))

NoOrphanWhenBothDone ==
    (guardPC = "done" /\ supPC = "exited") => ~FgLockHeld

====
