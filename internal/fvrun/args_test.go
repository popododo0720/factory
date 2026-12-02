//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package main

import (
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// -args N: fvrun's arguments in a file on a descriptor (the U2 design,
// u2-argv-transport.md).

// nulled: each argument ended by a NUL, the bytes fv's printf '%s\0' writes.
func nulled(args []string) []byte {
	var b []byte
	for _, a := range args {
		b = append(append(b, a...), 0)
	}
	return b
}

// argsFile: a file with these bytes.
func argsFile(t *testing.T, b []byte) *os.File {
	t.Helper()
	f := tempFile(t)
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
	return f
}

// echoArgv: a CMD that writes its arguments to its stdout, each ended by a
// NUL.
func echoArgv(args ...string) []string {
	return append([]string{"/bin/sh", "-c", `printf '%s\0' "$@"`, "sh"}, args...)
}

// tricky: arguments a shell, a flag parser or a split could change.
var tricky = []string{"", " ", "a b", "-max", "1", "--", "-args", "5", "\n", "x\n", "\t", `'"$HOME` + "`*?", "\xff\xfe", "é", `\`, "%s", "-", "a=b", "", strings.Repeat("y", 100000)}

// viaFile: fvrun run with -args 5, these arguments in the file on 5.
func viaFile(t *testing.T, s setup, args []string) *fv {
	t.Helper()
	s.files = map[int]*os.File{5: argsFile(t, nulled(args))}
	return runFv(t, s, []string{"-args", "5"})
}

func TestArgsFromAFile(t *testing.T) {
	t.Run("parse", func(t *testing.T) {
		began := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
		for _, opts := range [][]string{nil, {"-max", "1.5"}, {"-run", "d", "-note", "cli g: x", "-tail", "stdout", "-max", "30"}} {
			args := fvrunArgs(opts, tricky...)
			want, err := parse(args, began)
			if err != nil {
				t.Fatal(err)
			}
			fd, err := syscall.Dup(int(argsFile(t, nulled(args)).Fd()))
			if err != nil {
				t.Fatal(err)
			}
			got, err := parse([]string{"-args", strconv.Itoa(fd)}, began)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%q: -args gave %+v, %v; want %+v", opts, got, err, want)
			}
		}
	})
	t.Run("CMD gets the same bytes", func(t *testing.T) {
		t.Parallel()
		direct := runFv(t, setup{}, fvrunArgs(nil, echoArgv(tricky...)...))
		direct.wantCode(0)
		f := viaFile(t, setup{}, fvrunArgs(nil, echoArgv(tricky...)...))
		f.wantCode(0)
		f.nothingLeft()
		if want := string(nulled(tricky)); direct.stdout() != want || f.stdout() != want {
			t.Errorf("CMD got %q with -args, %q without; want %q", f.stdout(), direct.stdout(), want)
		}
	})
	t.Run("with -run and -note", func(t *testing.T) {
		t.Parallel()
		dir := runDir(t)
		f := viaFile(t, setup{}, fvrunArgs([]string{"-run", dir, "-note", "cli x", "-tail", "stderr"}, echoArgv(tricky...)...))
		f.wantCode(0)
		if f.stdout() != string(nulled(tricky)) {
			t.Errorf("CMD got %q", f.stdout())
		}
		if b, err := os.ReadFile(dir + "/evidence/transcript.md"); err != nil || !strings.Contains(string(b), " cli x -> exit 0\n") {
			t.Errorf("transcript: %q, %v", b, err)
		}
	})
	// CMD does not get descriptor 5: fvrun closed it. Without -args, the
	// same file on 5 reaches CMD (the check sees it when it is there).
	has5 := []string{"/bin/sh", "-c", "test -e /proc/self/fd/5 && echo has5; exit 0"}
	t.Run("CMD does not get N", func(t *testing.T) {
		t.Parallel()
		f := viaFile(t, setup{}, fvrunArgs(nil, has5...))
		f.wantCode(0)
		if f.stdout() != "" {
			t.Errorf("CMD got descriptor 5: %q", f.stdout())
		}
		other := runFv(t, setup{files: map[int]*os.File{5: argsFile(t, nil)}}, fvrunArgs(nil, has5...))
		other.wantCode(0)
		if other.stdout() != "has5\n" {
			t.Errorf("the check does not see a descriptor 5 CMD has: %q", other.stdout())
		}
	})
}

// A CMD too long for the kernel: fvrun starts (its own command line is
// small), the fork's exec says E2BIG, and fvrun ends with 125, ran nothing.
// The same CMD on fvrun's own command line: fvrun itself cannot be started,
// which is what -args is for. Near the limit, CMD runs with every byte.
func TestArgsTooLongForTheKernel(t *testing.T) {
	t.Parallel()
	piece := strings.Repeat("z", 100000)
	// Over 6 MiB in all: over the kernel's limit whatever the stack's
	// (a quarter of the stack, at most three quarters of 8 MiB).
	big := make([]string, 70)
	for i := range big {
		big[i] = piece
	}
	err := exec.Command(exe, append([]string{"fvrun", "--", "/bin/true"}, big...)...).Run()
	if !errors.Is(err, syscall.E2BIG) {
		t.Fatalf("fvrun with CMD on its own command line: %v, want E2BIG", err)
	}
	for name, cmd := range map[string][]string{
		"too long in all":  append([]string{"/bin/true"}, big...),
		"one too long arg": {"/bin/true", strings.Repeat("z", 200000)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := viaFile(t, setup{}, fvrunArgs(nil, cmd...))
			f.notRun("argument list too long: ran nothing")
		})
	}
	t.Run("near the limit", func(t *testing.T) {
		t.Parallel()
		f := viaFile(t, setup{}, fvrunArgs(nil, echoArgv(big[:15]...)...))
		f.wantCode(0)
		f.nothingLeft()
		if f.stdout() != string(nulled(big[:15])) {
			t.Errorf("CMD got %d bytes, want %d", len(f.stdout()), len(nulled(big[:15])))
		}
	})
}

// Each refusal: exit 2, CMD not run, nothing left; and the same with the
// one thing that is wrong put right runs CMD.
func TestArgsRefused(t *testing.T) {
	good := nulled(fvrunArgs(nil, fixtureArgv("pid")...))
	pipe := func(t *testing.T, b []byte) *os.File {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		if _, err := w.Write(b); err != nil {
			t.Fatal(err)
		}
		w.Close()
		return r
	}
	cut := len(good) / 2
	if good[cut-1] == 0 {
		cut++
	}
	for _, c := range []struct {
		name  string
		args  []string
		files func(t *testing.T) map[int]*os.File
		stdin func(t *testing.T) *os.File
		say   string
	}{
		{name: "the file is empty", args: []string{"-args", "5"}, say: "-args 5: the file is empty or does not end with a NUL",
			files: func(t *testing.T) map[int]*os.File { return map[int]*os.File{5: argsFile(t, nil)} }},
		{name: "no NUL at the end", args: []string{"-args", "5"}, say: "-args 5: the file is empty or does not end with a NUL",
			files: func(t *testing.T) map[int]*os.File { return map[int]*os.File{5: argsFile(t, good[:len(good)-1])} }},
		{name: "the file cut short", args: []string{"-args", "5"}, say: "-args 5: the file is empty or does not end with a NUL",
			files: func(t *testing.T) map[int]*os.File { return map[int]*os.File{5: argsFile(t, good[:cut])} }},
		{name: "N not open", args: []string{"-args", "5"}, say: "-args 5: seek -args: bad file descriptor"},
		{name: "N a pipe", args: []string{"-args", "5"}, say: "-args 5: seek -args: illegal seek",
			files: func(t *testing.T) map[int]*os.File { return map[int]*os.File{5: pipe(t, good)} }},
		{name: "N empty", args: []string{"-args", ""}, say: `-args "": N is a descriptor, 3 or over`,
			files: func(t *testing.T) map[int]*os.File { return map[int]*os.File{5: argsFile(t, good)} }},
		{name: "N under 3", args: []string{"-args", "0"}, say: `-args "0": N is a descriptor, 3 or over`,
			stdin: func(t *testing.T) *os.File { return argsFile(t, good) }},
		{name: "N not a number", args: []string{"-args", "5x"}, say: `-args "5x": N is a descriptor, 3 or over`,
			files: func(t *testing.T) map[int]*os.File { return map[int]*os.File{5: argsFile(t, good)} }},
		{name: "N too big", args: []string{"-args", "99999999999999999999"}, say: `N is a descriptor, 3 or over`,
			files: func(t *testing.T) map[int]*os.File { return map[int]*os.File{5: argsFile(t, good)} }},
		{name: "-args in the file", args: []string{"-args", "5"}, say: "flag provided but not defined: -args",
			files: func(t *testing.T) map[int]*os.File {
				return map[int]*os.File{5: argsFile(t, nulled([]string{"-args", "6"})), 6: argsFile(t, good)}
			}},
		{name: "more after -args N", args: []string{"-args", "5", "--", "/bin/true"}, say: "flag provided but not defined: -args",
			files: func(t *testing.T) map[int]*os.File { return map[int]*os.File{5: argsFile(t, good)} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var s setup
			if c.files != nil {
				s.files = c.files(t)
			}
			if c.stdin != nil {
				s.stdin = c.stdin(t)
			}
			f := runFv(t, s, c.args)
			f.wantCode(exitUsage)
			f.nothingLeft()
			if len(f.all) != 0 {
				t.Errorf("CMD ran: %q", f.all)
			}
			if !strings.Contains(f.stderr(), c.say) {
				t.Errorf("fvrun said %q, want %q in it", f.stderr(), c.say)
			}
		})
	}
	// Put right: the whole file, on 5, as a file.
	t.Run("the same, right", func(t *testing.T) {
		t.Parallel()
		f := viaFile(t, setup{}, fvrunArgs(nil, fixtureArgv("pid")...))
		f.wantCode(0)
		f.nothingLeft()
		if len(f.all) != 1 || !strings.HasPrefix(f.all[0], "pid ") {
			t.Errorf("CMD did not run: %q", f.all)
		}
	})
}
