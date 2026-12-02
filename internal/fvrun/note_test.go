//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// -note and -tail (U1c): Shared fv-foreground rationale 3 "출력", 8 row 19
// (no line when CMD did not run; the last line that is not empty; no file
// left in tmp/), 13-5's U1c row (showing to a closed stream does not end
// fvrun), and what reviews #95 r1~r3 found in the same code (the newlines
// after the last line, the 400 bytes with the line's "\n" outside them).

// transcript: the lines of DIR/evidence/transcript.md, each checked against
// want ("- STAMP " before each).
func transcript(t *testing.T, dir string, want ...string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "evidence", "transcript.md"))
	if len(want) == 0 && os.IsNotExist(err) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(b), "\n") {
		t.Errorf("the transcript does not end in a newline: %q", b)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) != len(want) {
		t.Fatalf("transcript:\n%s\nwant %d lines: %q", b, len(want), want)
	}
	stamp := `- \d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ `
	for i, l := range lines {
		if !regexp.MustCompile("^" + stamp + regexp.QuoteMeta(want[i]) + "$").MatchString(l) {
			t.Errorf("transcript line %d: %q, want %q after the stamp", i+1, l, want[i])
		}
	}
}

// tmpEmpty: nothing of fvrun's is in DIR/tmp.
func tmpEmpty(t *testing.T, dir string) {
	t.Helper()
	if ents, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(ents) != 0 {
		t.Errorf("files left in tmp/: %v", ents)
	}
}

func TestTranscript(t *testing.T) { // row 19
	long := strings.Repeat("a", 600) + strings.Repeat("b", 400)
	for _, c := range []struct {
		name string
		opts []string
		sh   string // CMD: sh -c
		env  []string
		code int
		line string // after the stamp
		out  string // fvrun's stdout and stderr, when it matters
		err  string
	}{
		{"stderr kept: shown, its last line noted, stdout straight through", []string{"-note", "cli g: factory x", "-tail", "stderr"},
			`echo "code: SECRET-CODE"; echo "factory: refused/agent_deleted: the agent is deleted" >&2; exit 1`, nil,
			1, "cli g: factory x -> exit 1: factory: refused/agent_deleted: the agent is deleted", "code: SECRET-CODE\n", "factory: refused/agent_deleted: the agent is deleted\n"},
		{"stdout kept", []string{"-note", "factory adapter-test -- fakeadapter", "-tail", "stdout"},
			`echo "PASS fakeadapter conforms to adapter protocol 1"; echo; echo warn >&2`, nil,
			0, "factory adapter-test -- fakeadapter -> exit 0: PASS fakeadapter conforms to adapter protocol 1", "PASS fakeadapter conforms to adapter protocol 1\n\n", "warn\n"},
		{"-note without -tail: no last line", []string{"-note", "cli g: plain"},
			`echo out; echo err >&2; exit 3`, nil, 3, "cli g: plain -> exit 3", "out\n", "err\n"},
		{"no output", []string{"-note", "cli g: silent", "-tail", "stderr"}, `exit 0`, nil, 0, "cli g: silent -> exit 0", "", ""},
		{"the limit: the stream so far", []string{"-max", "0.5", "-note", "cli g: slow", "-tail", "stderr"},
			`echo "still waiting" >&2; exec sleep 30`, nil, exitLimit, "cli g: slow -> exit 124: still waiting", "", "still waiting\n"},
		{"a long last line: its last 400 bytes, the newline not among them", []string{"-note", "cli g: long", "-tail", "stderr"},
			"echo first >&2; echo " + long + " >&2", nil, 0, "cli g: long -> exit 0: " + strings.Repeat("b", 400), "", "first\n" + long + "\n"},
		{"a last line of exactly 400 bytes and no newline", []string{"-note", "cli g: exact", "-tail", "stderr"},
			"echo first >&2; printf %s " + long[600:] + " >&2", nil, 0, "cli g: exact -> exit 0: " + long[600:], "", "first\n" + long[600:]},
		{"5017 empty lines after the last (review #95 r1)", []string{"-note", "cli g: blank", "-tail", "stderr"},
			`echo last >&2; head -c 5017 /dev/zero | tr '\0' '\n' >&2`, nil, 0, "cli g: blank -> exit 0: last", "", ""},
		// CR LF (review #126 r1): the blank lines at the end are skipped like
		// LF ones, and the stream is shown as it was, byte for byte.
		{"a blank CR LF line after the last", []string{"-note", "cli g: crlf", "-tail", "stderr"},
			`printf 'last\r\n\r\n' >&2`, nil, 0, "cli g: crlf -> exit 0: last", "", "last\r\n\r\n"},
		{"a CR LF last line", []string{"-note", "cli g: crlf", "-tail", "stderr"},
			`printf 'first\r\nlast\r\n' >&2`, nil, 0, "cli g: crlf -> exit 0: last", "", "first\r\nlast\r\n"},
		{"a blank CR LF line in the middle", []string{"-note", "cli g: crlf", "-tail", "stderr"},
			`printf 'first\r\n\r\nlast\r\n' >&2`, nil, 0, "cli g: crlf -> exit 0: last", "", "first\r\n\r\nlast\r\n"},
		{"CR LF and LF blank lines mixed after the last", []string{"-note", "cli g: mixed", "-tail", "stdout"},
			`printf 'first\nlast\r\n\n\r\n\n\r\r\n'`, nil, 0, "cli g: mixed -> exit 0: last", "first\nlast\r\n\n\r\n\n\r\r\n", ""},
		{"3000 blank CR LF lines after the last: more than one look back", []string{"-note", "cli g: crlf", "-tail", "stderr"},
			`printf 'last\r\n' >&2; awk 'BEGIN { for (i = 0; i < 3000; i++) printf "\r\n" }' >&2`, nil,
			0, "cli g: crlf -> exit 0: last", "", "last\r\n" + strings.Repeat("\r\n", 3000)},
		{"a CR inside the last line is written as \\r", []string{"-note", "cli g: cr", "-tail", "stderr"},
			`printf 'step 1\rstep 2\r\n' >&2`, nil, 0, `cli g: cr -> exit 0: step 1\rstep 2`, "", "step 1\rstep 2\r\n"},
		// Only the CR of a CR LF is a line end (review #127 r1).
		{"a CR with no LF after it is the line's", []string{"-note", "cli g: cr", "-tail", "stderr"},
			`printf 'first\nlast\r' >&2`, nil, 0, `cli g: cr -> exit 0: last\r`, "", "first\nlast\r"},
		{"one more CR before the CR LF is the line's", []string{"-note", "cli g: cr", "-tail", "stderr"},
			`printf 'last\r\r\n' >&2`, nil, 0, `cli g: cr -> exit 0: last\r`, "", "last\r\r\n"},
		{"a line of CRs with no LF after the last is empty", []string{"-note", "cli g: cr", "-tail", "stderr"},
			`printf 'last\r\n\r\r' >&2`, nil, 0, "cli g: cr -> exit 0: last", "", "last\r\n\r\r"},
		{"5000 CRs before the LF: the line's last 400 bytes are CRs", []string{"-note", "cli g: cr", "-tail", "stderr"},
			`printf x >&2; awk 'BEGIN { for (i = 0; i < 5000; i++) printf "\r" }' >&2; printf '\n' >&2`, nil,
			0, "cli g: cr -> exit 0: " + strings.Repeat(`\r`, 400), "", "x" + strings.Repeat("\r", 5000) + "\n"},
		{"FV_NOTE=0 is fv's: fvrun writes the line it is told to", []string{"-note", "cli g: told"}, `exit 0`, []string{"FV_NOTE=0"},
			0, "cli g: told -> exit 0", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := runDir(t)
			f := runFv(t, setup{env: c.env}, fvrunArgs(append([]string{"-run", dir}, c.opts...), "/bin/sh", "-c", c.sh))
			f.wantCode(c.code)
			f.nothingLeft()
			if c.out != "" || c.err != "" {
				if f.stdout() != c.out || f.stderr() != c.err {
					t.Errorf("stdout %q, stderr %q; want %q, %q", f.stdout(), f.stderr(), c.out, c.err)
				}
			}
			transcript(t, dir, c.line)
			tmpEmpty(t, dir)
		})
	}
	t.Run("a note of two lines is one line, CMD's arguments as they are (review #122 r1)", func(t *testing.T) {
		dir := runDir(t)
		msg := "first\nsecond"
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "cli g: factory ask s2 " + msg, "-tail", "stderr"},
			"/bin/sh", "-c", `printf '%s\n' "$0" >&2; printf 'done\r\n' >&2`, msg))
		f.wantCode(0)
		if f.stderr() != msg+"\ndone\r\n" {
			t.Errorf("CMD's stderr %q: its argument did not come through as it was", f.stderr())
		}
		transcript(t, dir, `cli g: factory ask s2 first\nsecond -> exit 0: done`)
	})
	t.Run("lines are appended", func(t *testing.T) {
		dir := runDir(t)
		for _, n := range []string{"one", "two"} {
			runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", n}, "/bin/true")).wantCode(0)
		}
		transcript(t, dir, "one -> exit 0", "two -> exit 0")
	})
	t.Run("a signal to fvrun: the line says 130", func(t *testing.T) {
		dir := runDir(t)
		f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "cli g: stopped", "-tail", "stderr"}, fixtureArgv("pid", "hang")...))
		f.pid()
		f.cmd.Process.Signal(syscall.SIGTERM)
		f.wait()
		f.wantCode(exitStopped)
		f.nothingLeft()
		transcript(t, dir, "cli g: stopped -> exit 130")
		tmpEmpty(t, dir)
	})
}

// Row 19: CMD did not run, so there is no line (and nothing in tmp/).
func TestNoLineWhenCMDDidNotRun(t *testing.T) {
	t.Run("CMD cannot start", func(t *testing.T) {
		dir := runDir(t)
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "cli g: never ran", "-tail", "stderr"}, "/nonexistent/x"))
		f.notRun("no such file or directory")
		transcript(t, dir)
		tmpEmpty(t, dir)
	})
	t.Run("the kept stream's file cannot be made", func(t *testing.T) {
		dir := runDir(t)
		if err := os.WriteFile(dir+"/tmp", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "cli g: no file", "-tail", "stderr"}, fixtureArgv("pid")...))
		f.notRun("not a directory")
		transcript(t, dir)
	})
	t.Run("the run is down", func(t *testing.T) {
		dir := runDir(t)
		if err := os.Remove(dir + "/bin"); err != nil {
			t.Fatal(err)
		}
		f := runFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "cli g: down", "-tail", "stderr"}, fixtureArgv("pid")...))
		f.notRun("the run is down")
		transcript(t, dir)
		tmpEmpty(t, dir)
	})
}

// The kept stream is CMD's 1 or 2 itself, a file: nothing of it reaches
// fvrun's own stream while CMD runs, all of it when CMD has ended. The
// other stream is fvrun's own, straight through. And the file has no name
// from the start: tmp/ is empty while CMD runs and after a KILL to fvrun.
func TestTheKeptStreamIsShownAtTheEnd(t *testing.T) {
	for _, kept := range []string{"stderr", "stdout"} {
		t.Run(kept, func(t *testing.T) {
			dir := runDir(t)
			sh := `echo kept >&2; echo live; : > "$0/written"; while [ ! -e "$0/go" ]; do sleep 0.01; done`
			if kept == "stdout" {
				sh = `echo kept; echo live >&2; : > "$0/written"; while [ ! -e "$0/go" ]; do sleep 0.01; done`
			}
			f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "n", "-tail", kept}, "/bin/sh", "-c", sh, dir))
			for until := time.Now().Add(bound); ; time.Sleep(time.Millisecond) {
				if _, err := os.Stat(dir + "/written"); err == nil {
					break
				}
				if time.Now().After(until) {
					t.Fatalf("CMD did not write in %v", bound)
				}
			}
			keptNow, liveNow := f.stderr(), f.stdout()
			if kept == "stdout" {
				keptNow, liveNow = liveNow, keptNow
			}
			if keptNow != "" || liveNow != "live\n" {
				t.Errorf("while CMD runs: the kept stream %q (want nothing yet), the other %q", keptNow, liveNow)
			}
			tmpEmpty(t, dir)
			if err := os.WriteFile(dir+"/go", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			f.wait()
			f.wantCode(0)
			keptEnd := f.stderr()
			if kept == "stdout" {
				keptEnd = f.stdout()
			}
			if keptEnd != "kept\n" {
				t.Errorf("the kept stream at the end: %q", keptEnd)
			}
			transcript(t, dir, "n -> exit 0: kept")
		})
	}
	t.Run("KILL to fvrun", func(t *testing.T) {
		dir := runDir(t)
		f := startFv(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "n", "-tail", "stderr"}, fixtureArgv("pid", "hang")...))
		p := f.pid()
		tmpEmpty(t, dir)
		f.cmd.Process.Kill()
		f.wait()
		f.waitGone(p)
		tmpEmpty(t, dir)
		transcript(t, dir)
	})
}

// 13-5's U1c row: the stream fvrun shows the kept one on is closed. fvrun
// is not ended by it (SIGPIPE), exits with CMD's code, and writes the line.
func TestShowingToAClosedStream(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	defer w.Close()
	dir := runDir(t)
	f := runFv(t, setup{stdout: w}, fvrunArgs([]string{"-run", dir, "-note", "x", "-tail", "stdout"}, "/bin/sh", "-c", "echo one; exit 4"))
	f.wantCode(4)
	f.nothingLeft()
	transcript(t, dir, "x -> exit 4: one")
}
