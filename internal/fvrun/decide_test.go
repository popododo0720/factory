//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package main

import (
	"errors"
	"fmt"
	"slices"
	"syscall"
	"testing"
)

// Every input: three causes, prep failed or not (rationale 13-4: a signal
// wins over a failed lookup, review #95 r3).
func TestVerdictEveryInput(t *testing.T) {
	e := errors.New("exec: \"x\": not found")
	for _, c := range []struct {
		why   cause
		err   error
		start bool
		code  int
		say   string
	}{
		{none, nil, true, 0, ""},
		{none, e, false, exitNotRun, e.Error()},
		{limit, nil, false, exitNotRun, "the limit passed before CMD started"},
		{limit, e, false, exitNotRun, e.Error()},
		{stopped, nil, false, exitStopped, ""},
		{stopped, e, false, exitStopped, ""},
	} {
		start, code, say := verdict(c.why, c.err)
		if start != c.start || code != c.code || say != c.say {
			t.Errorf("verdict(%v, %v) = %v, %d, %q; want %v, %d, %q", c.why, c.err, start, code, say, c.start, c.code, c.say)
		}
	}
}

// Every input: left or not, three causes, and CMD's status: exited 0, 7,
// 255, killed by a signal, or never seen (the zero status).
func TestExitCodeEveryInput(t *testing.T) {
	statuses := []struct {
		st   syscall.WaitStatus
		code int
	}{
		{0, 0}, {7 << 8, 7}, {255 << 8, 255}, {syscall.WaitStatus(syscall.SIGKILL), 137},
		{syscall.WaitStatus(syscall.SIGSEGV), 139}, {syscall.WaitStatus(syscall.SIGINT), 130},
	}
	for _, left := range []bool{false, true} {
		for _, why := range []cause{none, limit, stopped} {
			for _, s := range statuses {
				want := s.code
				switch {
				case left:
					want = exitLeft
				case why == stopped:
					want = exitStopped
				case why == limit:
					want = exitLimit
				}
				if got := exitCode(left, why, s.st); got != want {
					t.Errorf("exitCode(%v, %v, %#x) = %d, want %d", left, why, uint32(s.st), got, want)
				}
			}
		}
	}
}

// Every sequence of four tables over three processes, each table any subset
// of them in either order (8 x 2 choices per table): a process comes out of
// fresh exactly once if any table shows it, and never if none does.
func TestFreshEverySequence(t *testing.T) {
	ps := []proc{{id: id{10, 1}, pgrp: 10}, {id: id{11, 1}, pgrp: 10}, {id: id{12, 1}, pgrp: 12}}
	tableOf := func(mask int, rev bool) []proc {
		var out []proc
		for i, p := range ps {
			if mask&(1<<i) != 0 {
				out = append(out, p)
			}
		}
		if rev {
			slices.Reverse(out)
		}
		return out
	}
	n := 0
	for seq := 0; seq < 16*16*16*16; seq++ {
		told, got, shown := map[id]bool{}, map[id]int{}, map[id]bool{}
		for k, s := 0, seq; k < 4; k, s = k+1, s/16 {
			tb := tableOf(s%8, s%16 >= 8)
			for _, p := range tb {
				shown[p.id] = true
			}
			for _, p := range fresh(told, tb) {
				got[p.id]++
			}
		}
		for _, p := range ps {
			want := 0
			if shown[p.id] {
				want = 1
			}
			if got[p.id] != want {
				t.Fatalf("sequence %d: %v came out %d times, want %d", seq, p.id, got[p.id], want)
			}
		}
		n++
	}
	if n != 65536 {
		t.Fatalf("%d sequences, want 65536", n)
	}
}

// The same number with another start time is another process; a table that
// shows one process twice gives it once.
func TestFreshKnowsAProcessByItsStart(t *testing.T) {
	told := map[id]bool{}
	a, b := proc{id: id{10, 1}}, proc{id: id{10, 2}}
	if got := fmt.Sprint(len(fresh(told, []proc{a, a})), len(fresh(told, []proc{a})), len(fresh(told, []proc{b}))); got != "1 0 1" {
		t.Fatalf("fresh gave %s processes, want 1 0 1", got)
	}
}

func TestBelow(t *testing.T) {
	all := map[int]proc{
		1: {id: id{1, 0}}, 5: {id: id{5, 0}, ppid: 1}, 6: {id: id{6, 0}, ppid: 5}, 7: {id: id{7, 0}, ppid: 6},
		8: {id: id{8, 0}, ppid: 1}, 9: {id: id{9, 0}, ppid: 99},
	}
	pids := func(ps []proc) []int {
		var out []int
		for _, p := range ps {
			out = append(out, p.pid)
		}
		slices.Sort(out)
		return out
	}
	if got := pids(below(all, 5)); !slices.Equal(got, []int{6, 7}) {
		t.Errorf("below 5: %v, want [6 7]", got)
	}
	if got := pids(below(all, 1)); !slices.Equal(got, []int{5, 6, 7, 8}) { // fvrun as 1 (review #95 r1)
		t.Errorf("below 1: %v, want [5 6 7 8]", got)
	}
}
