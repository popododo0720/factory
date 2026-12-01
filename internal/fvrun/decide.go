//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package main

import "syscall"

// Everything in this file is pure: no clock, no file, no signal, no process,
// no package variable. The places where fvrun DECIDES are here, each once,
// and decide_test.go walks every input. Of all that is outside this file it
// uses one type, syscall.WaitStatus, and three of its methods;
// TestTheZonesKeepTheirRules holds that (decideUses; Shared fv-foreground
// rationale 13-6 1, 13-12).

// The exit codes that are not CMD's own. factory's are 0-4 and 130. Only
// this file returns them, but for the one 125 of a fork that failed (13-6 3).
const (
	exitLeft    = 123 // something of CMD still runs after KILL, or it runs and the process table cannot be read
	exitLimit   = 124 // the limit ended CMD
	exitNotRun  = 125 // CMD did not run: it could not start, /proc is not ours, too few descriptors, the limit passed first
	exitStopped = 130 // INT, TERM, HUP or QUIT to fvrun ended CMD
)

// cause is why a run ends from outside. Ordered: a later one wins.
type cause int

const (
	none    cause = iota
	limit         // -max has passed
	stopped       // INT, TERM, HUP or QUIT came to fvrun
)

// verdict is the ONE decision before the fork. prepErr is what prep could
// not do. A signal wins over the limit, the limit over prep's failure:
//
//	stopped          -> 130, nothing said, nothing run
//	limit            -> 125, nothing run (prep's reason if it gave one)
//	prepErr          -> 125, nothing run
//	none of them     -> start
//
// Every way of not running CMD goes through it: prep never exits and never
// returns a code, so "a signal was there but the lookup's failure was
// reported" (review #95 r3) is not a path that exists.
func verdict(why cause, prepErr error) (start bool, code int, say string) {
	switch {
	case why == stopped:
		return false, exitStopped, ""
	case why == limit && prepErr != nil:
		return false, exitNotRun, prepErr.Error()
	case why == limit:
		return false, exitNotRun, "the limit passed before CMD started"
	case prepErr != nil:
		return false, exitNotRun, prepErr.Error()
	}
	return true, 0, ""
}

// exitCode is the ONE decision after a run. left: something of CMD could
// not be ended. why: read once, when the wait for CMD ended, whichever of
// CMD's end, the limit or a signal woke it (review #95 r1: a CMD that ended
// after the limit was reported as 0). st: CMD's status, if it was seen.
func exitCode(left bool, why cause, st syscall.WaitStatus) int {
	switch {
	case left:
		return exitLeft
	case why == stopped:
		return exitStopped
	case why == limit:
		return exitLimit
	case st.Signaled():
		return 128 + int(st.Signal())
	}
	return st.ExitStatus()
}

// id is a process, not a number: its number and the start time the kernel
// gave it (/proc/PID/stat, field 22). A number is used again; the pair is not
// (within a hundredth of a second; 13-8).
type id struct {
	pid   int
	start uint64
}

type proc struct {
	id
	ppid, pgrp int
}

// below: the processes of all whose parents lead to root (root may be 1).
func below(all map[int]proc, root int) []proc {
	var out []proc
	for _, p := range all {
		for up, n := p.ppid, 0; n < 64; up, n = all[up].ppid, n+1 {
			if up == root { // before the stop at 1: root may be 1 (review #95 r1)
				out = append(out, p)
				break
			}
			if up <= 1 {
				break
			}
		}
	}
	return out
}

// fresh is the whole of "TERM goes to a process at most once": the processes
// of ds that are not in told, which it puts in told BEFORE anything is sent.
// It is the only writer of told (13-6 4). Whatever the tables show, in
// whatever order, with whatever left out, an id comes out once.
func fresh(told map[id]bool, ds []proc) []proc {
	var out []proc
	for _, p := range ds {
		if !told[p.id] {
			told[p.id] = true
			out = append(out, p)
		}
	}
	return out
}
