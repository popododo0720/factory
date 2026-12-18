---- MODULE LockWait ----
EXTENDS Naturals

\* Models fv's bounded `flock_fd` lock wait (`flock` and `python3` paths) under all
\* caller SIGALRM states ("default", "ignored", "blocked") and wall-clock jumps,
\* including both early release (normal acquisition) and contention past deadline.
\*
\*   UseSigalrm = FALSE, ResetSigalrmDfl = TRUE   : monotonic LOCK_NB polling (fixed -> exit 0)
\*   UseSigalrm = TRUE,  ResetSigalrmDfl = TRUE   : `#194 r1` bug (blocked SIGALRM ignores alarm -> exit 12)
\*   UseSigalrm = TRUE,  ResetSigalrmDfl = FALSE  : `#186 r1` bug (ignored SIGALRM in python3 -> exit 12)

CONSTANTS
    UseSigalrm,
    ResetSigalrmDfl

VARIABLES
    way,              \* "flock", "python3"
    fvPC,             \* "waiting", "acquired", "timed_out", "data_deleted", "preserved"
    sigalrmState,     \* "default", "ignored", "blocked"
    lockHeld,         \* TRUE while holder keeps .lock
    heldPastDeadline, \* TRUE if .lock was still held when Deadline arrived
    monoTick,         \* 0..Deadline (w) .. HoldEnd (20s hold expires after w)
    wallJumped        \* TRUE if wall clock jumped ahead before deadline

vars == <<way, fvPC, sigalrmState, lockHeld, heldPastDeadline, monoTick, wallJumped>>

Deadline == 2
HoldEnd == 3

\* With `flock -w` (`AlarmCanInterrupt` when `sigalrmState = "ignored"` works only if `flock` uses SA_RESTART=0/default,
\* whereas `python3` needed `signal.signal(SIGALRM, SIG_DFL)`; NEITHER survives `sigalrmState = "blocked"`).
AlarmCanInterrupt ==
    sigalrmState = "default" \/ (sigalrmState = "ignored" /\ (way = "flock" \/ ResetSigalrmDfl))

Init ==
    /\ way \in {"flock", "python3"}
    /\ fvPC = "waiting"
    /\ sigalrmState \in {"default", "ignored", "blocked"}
    /\ lockHeld = TRUE
    /\ heldPastDeadline = FALSE
    /\ monoTick = 0
    /\ wallJumped = FALSE

MonoAdvanceBeforeDeadline ==
    /\ monoTick + 1 < Deadline
    /\ monoTick' = monoTick + 1
    /\ UNCHANGED <<way, fvPC, sigalrmState, lockHeld, heldPastDeadline, wallJumped>>

MonoReachDeadline ==
    /\ monoTick + 1 = Deadline
    /\ monoTick' = Deadline
    /\ heldPastDeadline' = lockHeld
    /\ UNCHANGED <<way, fvPC, sigalrmState, lockHeld, wallJumped>>

WallJump ==
    /\ fvPC = "waiting"
    /\ ~wallJumped
    /\ wallJumped' = TRUE
    /\ UNCHANGED <<way, fvPC, sigalrmState, lockHeld, heldPastDeadline, monoTick>>

\* Normal run: holder releases BEFORE monotonic deadline -> fv acquires lock cleanly
HolderReleasesEarly ==
    /\ lockHeld
    /\ monoTick < Deadline
    /\ lockHeld' = FALSE
    /\ UNCHANGED <<way, fvPC, sigalrmState, heldPastDeadline, monoTick, wallJumped>>

\* At monotonic deadline (Deadline = 2):
\* - Polling (~UseSigalrm) always exits via timeout regardless of SIGALRM or wall clock.
\* - SIGALRM path only interrupts if kernel delivers SIGALRM (`AlarmCanInterrupt`).
TimeoutAtDeadline ==
    /\ fvPC = "waiting"
    /\ monoTick = Deadline
    /\ lockHeld
    /\ (~UseSigalrm \/ AlarmCanInterrupt)
    /\ fvPC' = "timed_out"
    /\ UNCHANGED <<way, sigalrmState, lockHeld, heldPastDeadline, monoTick, wallJumped>>

\* Advance past Deadline to HoldEnd (= 3) once deadline resolved or stalled under blocked/ignored SIGALRM.
AdvanceToHoldEnd ==
    /\ monoTick = Deadline
    /\ ((UseSigalrm /\ lockHeld /\ ~AlarmCanInterrupt) \/ fvPC \in {"timed_out", "preserved", "acquired", "data_deleted"} \/ ~lockHeld)
    /\ monoTick' = HoldEnd
    /\ UNCHANGED <<way, fvPC, sigalrmState, lockHeld, heldPastDeadline, wallJumped>>

\* Holder (`hold = 20`) releases `.lock` after deadline (at HoldEnd).
HolderReleasesAtHoldEnd ==
    /\ lockHeld
    /\ monoTick = HoldEnd
    /\ lockHeld' = FALSE
    /\ UNCHANGED <<way, fvPC, sigalrmState, heldPastDeadline, monoTick, wallJumped>>

AcquireLock ==
    /\ fvPC = "waiting"
    /\ ~lockHeld
    /\ fvPC' = "acquired"
    /\ UNCHANGED <<way, sigalrmState, lockHeld, heldPastDeadline, monoTick, wallJumped>>

DeleteData ==
    /\ fvPC = "acquired"
    /\ fvPC' = "data_deleted"
    /\ UNCHANGED <<way, sigalrmState, lockHeld, heldPastDeadline, monoTick, wallJumped>>

FinishPreserved ==
    /\ fvPC = "timed_out"
    /\ fvPC' = "preserved"
    /\ UNCHANGED <<way, sigalrmState, lockHeld, heldPastDeadline, monoTick, wallJumped>>

Terminated ==
    /\ fvPC \in {"data_deleted", "preserved"}
    /\ ~lockHeld
    /\ monoTick = HoldEnd
    /\ UNCHANGED vars

Next ==
    \/ MonoAdvanceBeforeDeadline
    \/ MonoReachDeadline
    \/ WallJump
    \/ HolderReleasesEarly
    \/ TimeoutAtDeadline
    \/ AdvanceToHoldEnd
    \/ HolderReleasesAtHoldEnd
    \/ AcquireLock
    \/ DeleteData
    \/ FinishPreserved
    \/ Terminated

TypeOK ==
    /\ way \in {"flock", "python3"}
    /\ fvPC \in {"waiting", "acquired", "timed_out", "data_deleted", "preserved"}
    /\ sigalrmState \in {"default", "ignored", "blocked"}
    /\ lockHeld \in BOOLEAN
    /\ heldPastDeadline \in BOOLEAN
    /\ monoTick \in 0..HoldEnd
    /\ wallJumped \in BOOLEAN

\* Whenever another command holds .lock when the deadline `w` expires, `fv down` must NEVER
\* acquire the lock late and delete run data.
NoDataDeleteWhileLockHeldPastDeadline ==
    heldPastDeadline => ~(fvPC \in {"acquired", "data_deleted"})

====
