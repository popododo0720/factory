#!/usr/bin/env bash
# Regression tests for go-test.sh, the one way the repo's tests run: each
# in a copy of this checkout's tracked files with a build that reviews
# found the gate check did not read (review #137 r1-r3), and the
# entry given the flags that make that build. Each must stop before a test
# runs, with the line that says why; the controls must say "gate check: ok"
# and run their tests (./proto/api, small). The refusals of flags it does
# not take, and of files go reads that are not regular files, run nothing.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/.." && pwd)"
tmp="$(mktemp -d)"
# A case's supervisor (below) ends all it owns when its pipe ends: closed
# here, and waited for before the directory goes.
trap 'exec 6<&- 7>&-; [ -z "${sup:-}" ] || wait "$sup"; chmod -R u+w "$tmp" 2>/dev/null; rm -rf "$tmp"' EXIT
fails=0
label=

# tree NAME: a fresh copy of the tracked files, in $tmp/NAME; cd's there.
tree() {
	d="$tmp/$1"
	mkdir -p "$d"
	(cd "$root" && git ls-files -z | xargs -0 tar -cf -) | tar -xf - -C "$d"
	cd "$d"
}

# entry WANT-EXIT WANT-LINE [ENV=VALUE...] -- ARGS...: go-test.sh in this
# copy; its exit must be WANT-EXIT and a line of its output match
# WANT-LINE (grep -E). A refusal (exit 1 or 2) must run no test; a pass
# must have run ./proto/api's tests (review #144 r1: a pass that ran
# nothing passed). Either way go-test.sh leaves nothing in its TMPDIR. The
# case is named by the copy, or by $label when it is set.
entry() {
	want=$1 line=$2 name=${label:-$(basename "$PWD")}
	shift 2
	envs=
	while [ "$1" != -- ]; do
		envs="$envs $1"
		shift
	done
	shift
	mkdir "$tmp/$name.tmp"
	set +e
	# shellcheck disable=SC2086
	env TMPDIR="$tmp/$name.tmp" $envs ${wrap:-} scripts/go-test.sh "$@" >"$tmp/$name.out" 2>&1
	got=$?
	set -e
	why=
	[ -z "$(ls -A "$tmp/$name.tmp")" ] || why="left in its TMPDIR: $(ls -A "$tmp/$name.tmp" | tr '\n' ' ')"
	rm -rf "$tmp/$name.tmp"
	[ "$got" = "$want" ] || why="exit $got, want $want"
	grep -Eq -- "$line" "$tmp/$name.out" || why="${why:+$why; }no line matching '$line'"
	if [ "$want" != 0 ] && grep -Eq '^(ok|FAIL|---|panic:)' "$tmp/$name.out"; then
		why="${why:+$why; }a test ran"
	fi
	if [ "$want" = 0 ] && ! grep -Eq '^ok[[:space:]]+[^[:space:]]+/proto/api([[:space:]]|$)' "$tmp/$name.out"; then
		why="${why:+$why; }./proto/api's tests did not run"
	fi
	if [ -n "$why" ]; then
		echo "FAIL $name ($*): $why" >&2
		sed 's/^/     | /' "$tmp/$name.out" | head -n 20 >&2
		fails=$((fails + 1))
	else
		echo "ok   $name ($*)"
	fi
}

never='var quenchNever = make(chan struct{})'
read_method='func (quenchReader) Read([]byte) (int, error) { <-quenchNever; return 0, nil }'
# gate_reads: the zone gets a type and a test that reads it if it is a
# Reader; a Read elsewhere would wait.
gate_reads() {
	cat >>internal/runner/gate_test.go <<X

type quenchReader struct{}

func TestReviewRead(t *testing.T) {
	var r any = quenchReader{}
	if rd, ok := r.(io.Reader); ok {
		io.Copy(io.Discard, rd)
	}
}
X
}
read_in() { echo "has its method Read in $1"; }

# ---- review #153 r1: the entry signals nothing, reads no job number and
# never becomes another program; fvrun does the signalling. Its own
# kill, jobs and exec of fvrun broke it (reused numbers, stopped jobs, a
# signal lost during the exec: Shared go-test-fvrun). signals_nothing
# FILE: the lines of FILE, comments aside and continued lines joined, with
# a kill or jobs word, or an exec of anything but descriptors (exec 8>&-).
# A line is read as the shell reads its words: a backslash-newline is
# nothing (k\<newline>ill is kill), quotes and backslashes go (k'ill',
# 'ex'ec: review #175 r1), and a ; | & quoted or escaped is a letter, not
# the end of a command (exec 8>"a;b" /bin/true: #175 r2), and a space
# quoted or escaped is part of its word (exec 8>"two words": #175 r3). A
# comment ends the line where the shell starts one (a # that begins a word,
# unquoted), and a backslash in it continues nothing (# note \ then jobs:
# #175 r3). After exec, a word is a redirection (its target attached or
# next) up to a ; | or & of its own, which ends the command (exec 8>&-;
# echo ok is descriptors only). Its scope is words, not commands: a kill
# or jobs word is flagged wherever it is, in a string too (printf 'jobs'),
# since it cannot tell a command from an argument; and it does not follow
# what the shell makes of a variable, eval or a function. The two forms
# that make a word it cannot read are refused outright (the entry uses
# neither; #184 r1): ANSI-C quoting ($'...', where \x6a is a j), and a
# substitution among exec's words (exec 8> >(cmd) runs cmd: a ( ) or `).
signals_nothing() {
	awk '
	function flag() { printf "%d ", start; bad = 1 }
	# words(s): s as the shell reads it, up to a comment; cont = 1 when it
	# ends in an unquoted backslash (the line goes on). A quoted or escaped
	# ; | & is "_" (a letter), a quoted or escaped blank "\001" (not a
	# blank, and not a letter of the word kill).
	function words(s,   out, i, c, q, prev) {
		out = ""; q = ""; cont = 0; ansic = 0; prev = " "
		for (i = 1; i <= length(s); i++) {
			c = substr(s, i, 1)
			if (q == "" && c == "$" && substr(s, i + 1, 1) == "\047") ansic = 1
			if (q == "" && c == "$" && substr(s, i + 1, 1) ~ /["\047]/) continue
			if (q != "\047" && c == "\\") {
				if (i == length(s)) { cont = 1; break }
				i++; c = substr(s, i, 1)
				c = c ~ /[;|&]/ ? "_" : c ~ /[[:space:]]/ ? "\001" : c
				out = out c; prev = c; continue
			}
			if (q == "" && c == "#" && prev ~ /[[:space:];|&()]/) break
			if (q == "" && (c == "\047" || c == "\"")) { q = c; prev = "_"; continue }
			if (q != "" && c == q) { q = ""; prev = "_"; continue }
			if (q != "") c = c ~ /[;|&]/ ? "_" : c ~ /[[:space:]]/ ? "\001" : c
			out = out c; prev = c
		}
		return out
	}
	{
		if (!pending) { raw = ""; start = FNR }
		raw = raw $0
		line = words(raw)
		if (cont) { sub(/\\$/, "", raw); pending = 1; next }
		pending = 0
		if (ansic || line ~ /(^|[^[:alnum:]_-])(kill|jobs)([^[:alnum:]_-]|$)/) { flag(); next }
		rest = line
		while (match(rest, /(^|[^[:alnum:]_-])exec([^[:alnum:]_-]|$)/)) {
			at = substr(rest, RSTART, 4) == "exec" ? RSTART : RSTART + 1
			rest = substr(rest, at + 4)
			n = split(rest, w, /[[:space:]]+/)
			for (i = 1; i <= n; i++) {
				if (w[i] == "") continue
				if (w[i] ~ /^[;|&]/) break
				if (!match(w[i], /^[0-9]*(<>|<&|>&|>>|<|>)/)) { flag(); next }
				target = substr(w[i], RLENGTH + 1)
				if (target == "") { i++; target = w[i] }
				if (w[i] ~ /[()`]/) { flag(); next }
				if (target ~ /[;|&]/) break
			}
		}
	}
	END { exit bad }' "$1"
}
bad=$(signals_nothing "$root/scripts/go-test.sh") && echo "ok   entry-signals-nothing" || {
	echo "FAIL entry-signals-nothing: scripts/go-test.sh has a kill, jobs or exec of a program in its lines $bad (the signalling is fvrun's)" >&2
	fails=$((fails + 1))
}
cat >"$tmp/signals.sh" <<'X'
kill -TERM "$pid"
x=$(jobs -p)
exec "$tmp/fvrun" -- go test
exec 8>&- 7<&-
# kill, jobs and exec fvrun in a comment
/bin/kill 0
exec \
	bash
command exec go
echo killed skill execs
{ exec 8<>"$f" ; kill 0; }
bash -c 'kill $$'
exec 8<>"$tmp/stop" 7<"$tmp/stop"
k'ill' -TERM x
'ex'ec /bin/true
exec 8>&-; echo ok
exec 3> "$log" || exit 1
k\ill 0
"jobs"
exec 8>&-;exec go
exec 8>"file;name" /bin/true
k\
ill -TERM x
exec 8>'a|b' 7<&-
echo "a;b" ; exec 3>&-
exec 8>"two words"
# a note that ends in a backslash \
jobs
exec 8>two\ words 7<&-
echo ok # a note \
exec /bin/true
exec 8> >(:;:) /bin/true
$'\x6aobs'
printf 'jobs\n'
echo $"a note"
X
bad=$(signals_nothing "$tmp/signals.sh") || :
if [ "$bad" = "1 2 3 6 7 9 11 12 14 15 18 19 20 21 22 28 31 32 33 34 " ]; then
	echo "ok   entry-signals-nothing-catches"
else
	echo "FAIL entry-signals-nothing-catches: flagged lines '$bad', want '1 2 3 6 7 9 11 12 14 15 18 19 20 21 22 28 31 32 33 34 '" >&2
	fails=$((fails + 1))
fi

# ---- review #137 r3: files go picks that a tag check missed
tree r3-plus-build
gate_reads
printf '// +build gateReview\n\npackage runner\n\n%s\n\n%s\n' "$never" "$read_method" >internal/runner/review_extra_test.go
entry 1 "$(read_in review_extra_test.go)" -- -tags=gateReview ./proto/api

tree r3-block-comment
gate_reads
printf '/*\npackage runner\n*/\n//go:build gateReview\n\npackage runner\n\n%s\n\n%s\n' "$never" "$read_method" >internal/runner/review_extra_test.go
entry 1 "$(read_in review_extra_test.go)" -- -tags=gateReview ./proto/api

tree r3-go1.0
gate_reads
printf '//go:build go1.0\n\npackage runner\n\n%s\n\n%s\n' "$never" "$read_method" >internal/runner/review_extra_test.go
entry 1 "$(read_in review_extra_test.go)" -- -tags=go1.0 ./proto/api

# ---- review #137 r3, #144 r1-r3: -overlay and -modfile are refused, not
# supported. Each round found a build they made that the check read other
# than go built it (a zone replaced or renamed, a file added, a module
# replaced, a FIFO for the overlay, a file it named, or the modfile), and
# nothing here uses them. In any form, and in GOFLAGS.
tree overlay-modfile-refused
for a in -overlay=_ov/overlay.json -modfile=alt.mod -overlay= -modfile= -overlay -modfile; do
	entry 2 "^scripts/go-test.sh: $a: -overlay and -modfile are not taken" -- "$a" ./proto/api
done
entry 2 '^scripts/go-test.sh: -overlay=o.json: -overlay and -modfile are not taken' -- -tags=x -overlay=o.json ./proto/api
for g in -overlay=_ov/overlay.json -modfile=alt.mod -tags=gateReview; do
	label="goflags${g%%=*}"
	entry 2 '^scripts/go-test.sh: GOFLAGS is set' GOFLAGS="$g" -- ./proto/api
done
label=

# ---- review #144 r1: a file given as a package is a package of its own
tree go-file-argument
printf '//go:build gateReview\n\npackage runner\n\nimport "testing"\n\nfunc TestQuenchFile(t *testing.T) { <-make(chan int) }\n' >internal/runner/quench_file_test.go
entry 2 '^scripts/go-test.sh: internal/runner/quench_file_test.go ends in \.go' -- internal/runner/quench_file_test.go

# ---- review #144 r2, r3: anything that is neither a regular file nor a
# directory, whatever its name, is refused before any go command: go reads a FIFO at every step and each
# read may be given other bytes, and a FIFO with no writer held go's first
# read (r3: the check, which looked later, never ran). In the runner and
# in a package it imports, with a writer; with none (bounded: a wait
# would be the failure); a link; a .s FIFO; a FIFO of any name (an embed
# can read any name).
for pkg in runner proto/adapter; do
	tree "fifo-in-$(echo "$pkg" | tr / -)"
	d=internal/$pkg
	[ -d "$d" ] || d=$pkg
	mkfifo "$d/review_fifo.go"
	(while :; do printf 'package %s\n' "$(basename "$pkg")" >"$d/review_fifo.go"; done) &
	writer=$!
	entry 2 "neither a regular file nor a directory: \./$d/review_fifo\.go" -- ./proto/api
	kill "$writer" 2>/dev/null || true
	wait "$writer" 2>/dev/null || true
done
tree fifo-no-writer
mkfifo internal/runner/quench_fifo.go
if command -v timeout >/dev/null 2>&1; then
	wrap="timeout 60" entry 2 'neither a regular file nor a directory: \./internal/runner/quench_fifo\.go' -- ./proto/api
elif [ -n "${CI:-}" ]; then
	echo "FAIL fifo-no-writer: no timeout in CI" >&2
	fails=$((fails + 1))
else
	echo "skip fifo-no-writer: no timeout here to bound it; CI runs it"
fi
tree link-go
ln -s ../../go.mod internal/runner/review_link.go
entry 2 'neither a regular file nor a directory: \./internal/runner/review_link\.go' -- ./proto/api
tree fifo-asm
mkfifo internal/runner/review_fifo.s
entry 2 'neither a regular file nor a directory: \./internal/runner/review_fifo\.s' -- ./proto/api
tree fifo-any-name
mkfifo docs/review.fifo
entry 2 'neither a regular file nor a directory: \./docs/review\.fifo' -- ./proto/api

# ---- review #153 r1: called as the docs say, with a CDPATH that has
# another scripts/ (the cd went there: go.mod not found), and with a
# relative TMPDIR (go vet opened the report from another directory). Each
# runs ./proto/api's tests; the relative TMPDIR is left empty.
tree cdpath
mkdir -p "$tmp/elsewhere/scripts"
entry 0 '^gate check: ok' CDPATH="$tmp/elsewhere" -- ./proto/api
tree relative-tmpdir
mkdir rel.tmp
entry 0 '^gate check: ok' TMPDIR=rel.tmp -- ./proto/api
if [ -n "$(ls -A rel.tmp)" ]; then
	echo "FAIL relative-tmpdir: left in rel.tmp: $(ls -A rel.tmp | tr '\n' ' ')" >&2
	fails=$((fails + 1))
fi

# ---- review #144 r3, #153 r1: the tests run below internal/fvrun. A HUP,
# INT, QUIT or TERM to the entry ends the test and everything it started,
# stopped or not, in its session or another, leaves nothing in the entry's
# TMPDIR (go's work directory, t.TempDir), and the exit is 130; GO_TEST_MAX
# is 124. The test (below, only in this copy) does what each case asks
# through REVIEW_* and writes MARK.pid when it is under way. Its t.TempDir
# holds many files, so that removing it takes a while: a cleanup cut short
# would otherwise not show. The entries start as jobs with these signals
# at their default: a signal ignored on entry stays ignored (the entry
# does not trap it), so one run under nohup or a script's & would not end.
tree signal
cat >proto/api/review_signal_test.go <<'X'
package api

import (
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// withStart: "PID START", the pid and its start time (/proc stat field
// 22). The driver signals the process only while that pid has that start.
func withStart(pid int) []byte {
	s := strconv.Itoa(pid)
	b, err := os.ReadFile("/proc/" + s + "/stat")
	if i := strings.LastIndexByte(string(b), ')'); err == nil && i >= 0 {
		if f := strings.Fields(string(b[i+1:])); len(f) > 19 {
			return []byte(s + " " + f[19])
		}
	}
	return []byte(s)
}

var held *os.File // REVIEW_PIPE=hold: open for the life of the test binary

func TestReviewSignal(t *testing.T) {
	mark := os.Getenv("REVIEW_MARK")
	if mark == "" {
		t.Skip()
	}
	if signal.Ignored(syscall.SIGINT) || signal.Ignored(syscall.SIGHUP) {
		t.Fatal("the test started with INT or HUP ignored")
	}
	for _, fd := range []string{"7", "8"} {
		if _, err := os.Stat("/proc/self/fd/" + fd); err == nil {
			t.Fatal("the test started with descriptor " + fd + " open")
		}
	}
	if how := os.Getenv("REVIEW_PIPE"); how != "" { // the entry's pipe, by a name next to the TMPDIR
		if f, err := os.OpenFile(os.Getenv("TMPDIR")+"/../stop", os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			if how == "write" {
				f.Write([]byte("x\n"))
			}
			held = f
		}
	}
	if os.Getenv("REVIEW_IGNORE_TERM") != "" {
		signal.Ignore(syscall.SIGTERM)
	}
	dir := t.TempDir()
	n, _ := strconv.Atoi(os.Getenv("REVIEW_FILES"))
	for i := 0; i < n; i++ {
		os.WriteFile(dir+"/f"+strconv.Itoa(i), nil, 0o600)
	}
	if os.Getenv("REVIEW_LOCK") != "" { // a directory nobody can read, never given back
		os.MkdirAll(dir+"/locked/in", 0o700)
		os.Chmod(dir+"/locked", 0)
	}
	if os.Getenv("REVIEW_FAIL") != "" {
		t.Fatal("asked to fail")
	}
	if os.Getenv("REVIEW_LEAVE") != "" { // a process of its own session
		c := exec.Command("sleep", "300")
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(mark+".left", withStart(c.Process.Pid), 0o600)
	}
	os.WriteFile(mark+".pid", withStart(os.Getpid()), 0o600)
	d, _ := time.ParseDuration(os.Getenv("REVIEW_SLEEP"))
	time.Sleep(d)
	os.WriteFile(mark+".end", nil, 0o600)
	if os.Getenv("REVIEW_FAIL_END") != "" {
		t.Fatal("asked to fail at its end")
	}
}
X
# The check's tool waits (REVIEW_VET_WAIT) once go vet hands it a
# package's config, so that a signal comes while go vet runs.
cat >internal/runner/gatecheck/review_wait.go <<'X'
package main

import (
	"os"
	"strings"
	"time"
)

func init() {
	f := os.Getenv("REVIEW_VET_WAIT")
	if f != "" && strings.HasSuffix(os.Args[len(os.Args)-1], ".cfg") {
		os.WriteFile(f, nil, 0o600)
		time.Sleep(60 * time.Second)
	}
}
X
set +e
# The driver signals only what it owns (review #184 r1, #153 r1, #175 r2:
# a case whose readiness wait ran out still sent its INT and TERM, to a
# group and a pid already reaped). own.py:
#   sup [--ignore-int] IN OUT CMD...: the entry is CMD, the child of this
#     supervisor in a process group of its own; the supervisor says its pid
#     on OUT, then signals it (sig NAME) or its group (pg NAME) as asked on
#     IN, or says its exit (status: N, or "running"). Once the entry has
#     ended it says "gone" and signals nothing. It does not reap the entry
#     until its end, so neither the pid nor the group can be another's.
#     Its end (end, or the end of IN: the driver went away without a word,
#     #184 r2; or a HUP, INT or TERM) ends all it owns before it reaps the
#     entry: the entry's group first, then its children until none is
#     left. It is a subreaper, so whatever the entry left, in its group or
#     out of it, becomes its child once that thing's parent ends (#184 r2:
#     a child of an entry that ended before it was under way was left).
#   tree PID: PID and its descendants as PID:START (start time, /proc stat
#     field 22), from one reading of /proc.
#   send NAME TOKEN...: NAME to each PID:START through a pidfd opened on
#     that pid, only if its start time is still START (another process
#     that got the number is not signalled); 1 if none was.
cat >"$tmp/own.py" <<'X'
import ctypes, os, signal, subprocess, sys

def stat(pid):
    try:
        with open("/proc/%s/stat" % pid) as f:
            s = f.read()
    except (OSError, ValueError):
        return None
    f = s.rsplit(")", 1)[1].split()
    return f[0], int(f[1]), f[19]

class End(Exception):
    pass

ended, reading = [], [False]

def end(n, _):
    ended.append(n)
    if reading[0]:
        raise End

def children():
    me = os.getpid()
    return [int(d) for d in os.listdir("/proc") if d.isdigit() and (stat(d) or ("", 0))[1] == me]

# end_all: the entry's group while its number is still held, the entry,
# and then every child of this supervisor until none is left. A child is
# this supervisor's until it reaps it, so each number it signals is that
# process; what a child leaves becomes its child when the child ends.
def end_all(p):
    for s in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
        signal.signal(s, signal.SIG_IGN)
    try:
        os.killpg(p.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    os.kill(p.pid, signal.SIGKILL)
    os.waitid(os.P_PID, p.pid, os.WEXITED | os.WNOWAIT)
    while True:
        kids = [k for k in children() if k != p.pid]
        if not kids:
            break
        for k in kids:
            os.kill(k, signal.SIGKILL)
        for k in kids:
            os.waitpid(k, 0)
    rc = p.wait()
    return rc if rc >= 0 else 128 - rc

def sup(args):
    ignore = args[0] == "--ignore-int"
    if ignore:
        args = args[1:]
    ctl_in, ctl_out, argv = args[0], args[1], args[2:]
    def pre():
        os.setpgid(0, 0)
        if ignore:
            signal.signal(signal.SIGINT, signal.SIG_IGN)
    if ctypes.CDLL(None, use_errno=True).prctl(36, 1, 0, 0, 0) != 0:  # PR_SET_CHILD_SUBREAPER
        sys.exit("own.py: not a subreaper: errno %d" % ctypes.get_errno())
    rd = open(ctl_in)
    wr = open(ctl_out, "w", buffering=1)
    try:
        p = subprocess.Popen(argv, preexec_fn=pre)
    except OSError as e:
        wr.write("none\n")
        sys.exit("own.py: " + str(e))
    # A signal ends the wait for a line at once, and anything else after
    # it is done: the loop does not go on.
    for s in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
        signal.signal(s, end)
    try:
        wr.write("%d\n" % p.pid)
        while not ended:
            reading[0] = True
            try:
                w = rd.readline().split()
            except End:
                break
            finally:
                reading[0] = False
            if not w or w[0] == "end":
                break
            st = os.waitid(os.P_PID, p.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT)
            if w[0] == "status":
                ans = "running" if st is None else st.si_status if st.si_code == os.CLD_EXITED else 128 + st.si_status
            elif st is not None:
                ans = "gone"
            else:
                (os.kill if w[0] == "sig" else os.killpg)(p.pid, getattr(signal, "SIG" + w[1]))
                ans = "ok"
            wr.write("%s\n" % ans)
    except (End, OSError):  # End: a signal before the loop; OSError: the driver is not there to answer
        pass
    sys.exit(end_all(p))

def tree(root):
    if not root.isdigit() or int(root) < 1:
        sys.exit("own.py tree: not a pid: %r" % root)
    kids = {}
    for d in os.listdir("/proc"):
        if d.isdigit():
            st = stat(d)
            if st:
                kids.setdefault(st[1], []).append("%s:%s" % (d, st[2]))
    st = stat(root)
    if not st or st[0] in "ZX":
        return
    out, todo = ["%s:%s" % (root, st[2])], [int(root)]
    while todo:
        for t in kids.get(todo.pop(), []):
            out.append(t)
            todo.append(int(t.split(":")[0]))
    print(" ".join(out))

def send(name, toks):
    n = 0
    for t in toks:
        pid, _, start = t.partition(":")
        try:
            fd = os.pidfd_open(int(pid))
        except (OSError, ValueError):
            continue
        try:
            st = stat(pid)
            if start and st and st[2] == start and st[0] not in "ZX":
                signal.pidfd_send_signal(fd, getattr(signal, "SIG" + name))
                n += 1
        except OSError:
            pass
        finally:
            os.close(fd)
    sys.exit(0 if n else 1)

cmd, args = sys.argv[1], sys.argv[2:]
if cmd == "sup":
    sup(args)
elif cmd == "tree" and len(args) == 1:
    tree(args[0])
elif cmd == "send":
    send(args[0], args[1:])
else:
    sys.exit("own.py: " + cmd)
X
own() { python3 -I "$tmp/own.py" "$@"; }
# alive PID[:START]: running (not a zombie), and with that start time. A
# PID that is not a number is not alive (an empty one read /proc/stat:
# #184 r2).
alive() {
	local st
	case ${1%%:*} in "" | 0* | *[!0-9]*) return 1 ;; esac
	st=$(sed 's/.*) //' "/proc/${1%%:*}/stat" 2>/dev/null) || return 1
	case $st in "" | [ZX]*) return 1 ;; esac
	case $1 in *:*) [ "$(echo "$st" | awk '{print $20}')" = "${1#*:}" ] ;; esac
}
# mark FILE: the PID:START the test wrote to FILE ("PID START").
mark() { local p t; read -r p t <"$1" 2>/dev/null && [ -n "$t" ] && echo "$p:$t"; }
# start [-i] NAME [ENV=VALUE...]: the entry on ./proto/api under its
# supervisor (-i: with INT ignored, and no signal set to its default);
# s, pid (the entry's), sup (the supervisor's), and 6 and 7 to talk to it.
# A supervisor that did not say a pid (it could not start the entry, or
# said nothing in 30 s) leaves pid empty and the case not under way: it
# sends nothing and fails (#184 r2).
start() {
	local ig= dflt=--default-signal=HUP,INT,QUIT,TERM
	[ "$1" != -i ] || { ig=--ignore-int dflt=; shift; }
	reap
	s=$tmp/sig-$1
	shift
	rm -rf "$s"
	mkdir -p "$s/tmp"
	mkfifo "$s/ctl.in" "$s/ctl.out"
	ready= all= pid=
	set -m
	# shellcheck disable=SC2086
	python3 -I "$tmp/own.py" sup $ig "$s/ctl.in" "$s/ctl.out" env $dflt TMPDIR="$s/tmp" REVIEW_MARK="$s/mark" REVIEW_SLEEP=60s "$@" scripts/go-test.sh ./proto/api >"$s/out" 2>&1 &
	sup=$!
	set +m
	exec 6<>"$s/ctl.out" 7<>"$s/ctl.in"
	read -t 30 -r pid <&6 || pid=
	case $pid in "" | 0* | *[!0-9]*) ready="the supervisor did not start the entry (${pid:-no pid in 30 s})" pid= ;; esac
}
# sig NAME, pg NAME: NAME to the entry, or to its process group, by its
# supervisor; false when it has ended (nothing is sent then).
tell() { [ -n "$pid" ] && echo "$1 $2" >&7 && read -t 30 -r ans <&6 && [ "$ans" = ok ]; }
sig() { tell sig "$1"; }
pg() { tell pg "$1"; }
# if_ready CMD...: CMD only when the case is under way (started said yes).
if_ready() { [ "$ready" != yes ] || "$@"; }
# started [COMMAND...]: waits while the entry lives, ready_max times 20 ms
# (120 s), until COMMAND holds; by default until the test wrote MARK.pid
# (it is under way). A wait that ends otherwise fails the case whatever
# the case does next, and the case sends nothing (its signals go through
# if_ready): ready says why and verdict reads it (review #153 r3: a case went
# on to signal the check after its wait ran out, and said ok; #184 r1: it
# still signalled).
ready_max=6000
started() {
	[ -n "$pid" ] || return 1 # ready says why
	[ "$#" != 0 ] || set -- test -s "$s/mark.pid"
	for _ in $(seq "$ready_max"); do
		if "$@"; then
			ready=yes
			return 0
		fi
		alive "$pid" || break
		sleep 0.02
	done
	if alive "$pid"; then
		ready="not under way in $((ready_max / 50)) s ($*)"
	else
		ready="the entry ended before it was under way ($*)"
	fi
	return 1
}
everything() { all="$([ -z "$pid" ] || own tree "$pid") $(mark "$s/mark.pid")"; }
# reap: the case's end: its supervisor ends all it owns and reaps the
# entry (got: the supervisor's exit, the entry's). Nothing when there is
# no supervisor. The driver going away ends them too (their pipe ends).
sup=
reap() {
	[ -n "$sup" ] || return 0
	echo end >&7
	got=0
	wait "$sup" || got=$?
	sup=
	exec 6<&- 7>&-
}
# ended: the entry's exit within 40 s (got, from its supervisor: the entry
# is not reaped until reap, after verdict), or "hung". A case that was not
# under way, or hung, is ended whole at once (reap).
ended() {
	case $ready in "" | yes) ;; *) reap; return ;; esac
	for _ in $(seq 400); do alive "$pid" || break; sleep 0.1; done
	if alive "$pid"; then
		reap
		got=hung
		return
	fi
	echo status >&7 && read -t 30 -r got <&6 || got="no status"
}
# verdict NAME WANT [may-end|must-end]: the exit, nothing of $all left
# running, nothing in the TMPDIR, and whether the test reached its end.
verdict() {
	why= left=
	case $ready in "" | yes) ;; *) why=$ready ;; esac
	[ "$got" = "$2" ] || why="${why:+$why; }exit $got, want $2"
	for p in $all; do alive "$p" && left="$left $(ps -o comm= -p "${p%%:*}")"; done
	[ -z "$left" ] || why="${why:+$why; }still running when it returned:$left"
	chmod -R u+rwX "$s/tmp" 2>/dev/null
	[ -z "$(ls -A "$s/tmp")" ] || why="${why:+$why; }left in its TMPDIR: $(cd "$s/tmp" && find . -mindepth 1 -maxdepth 2 | head -n 3 | tr '\n' ' ')"
	case "${3:-}" in
	may-end) ;;
	must-end) [ -e "$s/mark.end" ] || why="${why:+$why; }the test did not go on to its end" ;;
	*) [ ! -e "$s/mark.end" ] || why="${why:+$why; }the test went on to its end" ;;
	esac
	if [ -n "$why" ]; then
		echo "FAIL $1: $why" >&2
		sed 's/^/     | /' "$s/out" | head -n 20 >&2
		fails=$((fails + 1))
	else
		echo "ok   $1"
	fi
	reap
}
# go_test_of: go test's PID:START in $all.
go_test_of() {
	local t
	for t in $all; do
		ps -o args= -p "${t%%:*}" 2>/dev/null | awk '$1 ~ /(^|\/)go$/ && $2 == "test" {f = 1} END {exit !f}' && alive "$t" && { echo "$t"; return; }
	done
}
# stopped NAME PID:START: go test, and a STOP stopped it (state T), or the
# case fails here: a STOP that reached nothing proves nothing (#153 r2).
stopped() {
	if [ -n "$2" ] && own send STOP "$2" && for _ in $(seq 50); do sed 's/.*) //' "/proc/${2%%:*}/stat" 2>/dev/null | grep -q '^T' && break; sleep 0.1; done && sed 's/.*) //' "/proc/${2%%:*}/stat" | grep -q '^T'; then
		return 0
	fi
	echo "FAIL $1: go test ('${2}') was not stopped" >&2
	fails=$((fails + 1))
	return 1
}
# The supervisor itself: what its entry left when it ended, in the entry's
# group and in a session of its own, is ended at the supervisor's end,
# told (end) or not (eof: the driver went away and its pipe ended), and its
# exit is the entry's (#184 r2: neither was ended). A pid that is not a
# number is nothing (#184 r2: alive "" said yes, own tree "" failed).
for how in end eof; do
	o=$tmp/own-$how why= toks= n=0
	mkdir -p "$o"
	mkfifo "$o/in" "$o/out"
	python3 -I "$tmp/own.py" sup "$o/in" "$o/out" sh -c 'sleep 300 & setsid sleep 300 & exit 19' &
	osup=$!
	exec 6<>"$o/out" 7<>"$o/in"
	read -t 30 -r opid <&6
	for _ in $(seq 100); do
		toks= n=0
		for t in $(own tree "$osup"); do
			case $t in "$osup":*) ;; *) alive "$t" && toks="$toks $t" n=$((n + 1)) ;; esac
		done
		echo status >&7 && read -t 30 -r st <&6
		[ "$st" != 19 ] || [ "$n" != 2 ] || break
		sleep 0.05
	done
	[ "$st" = 19 ] && [ "$n" = 2 ] || why="the entry did not end with 19 leaving two (status $st, left:$toks)"
	[ "$how" = eof ] || echo end >&7
	exec 6<&- 7>&-
	orc=0
	wait "$osup" || orc=$?
	[ "$orc" = 19 ] || why="${why:+$why; }the supervisor's exit $orc, want 19"
	for t in $toks; do alive "$t" && why="${why:+$why; }still running: $t"; done
	if [ -n "$why" ]; then
		echo "FAIL own-ends-what-the-entry-left-$how: $why" >&2
		fails=$((fails + 1))
	else
		echo "ok   own-ends-what-the-entry-left-$how"
	fi
done
if ! alive "" && ! alive none && ! alive 0 && ! own tree "" 2>"$tmp/own-tree.err" && grep -q '^own.py tree: not a pid' "$tmp/own-tree.err"; then
	echo "ok   own-refuses-what-is-not-a-pid"
else
	echo "FAIL own-refuses-what-is-not-a-pid: $(cat "$tmp/own-tree.err")" >&2
	fails=$((fails + 1))
fi
for signame in TERM INT HUP QUIT; do
	start "signal-$signame" REVIEW_FILES=20000
	started
	everything
	if_ready sig "$signame"
	ended
	verdict "signal-$signame" 130
done
# A second TERM while the entry is on its way out does not cut it short.
start two-signals REVIEW_FILES=20000
started
everything
if [ "$ready" = yes ]; then
	for d in 0 0.002 0.01 0.03 0.08; do sleep "$d"; sig TERM || break; done
fi
ended
verdict two-signals 130
# A test that ignores TERM is KILLed by fvrun; the entry returns after.
start test-ignores-term REVIEW_IGNORE_TERM=1
started
everything
if_ready sig TERM
ended
verdict test-ignores-term 130
# go test stopped (SIGSTOP): a TERM still ends it (#153 r1).
start go-stopped
started
everything
if [ "$ready" != yes ]; then
	ended
	verdict go-stopped 130
elif stopped go-stopped "$(go_test_of)"; then
	sig TERM
	ended
	verdict go-stopped 130
else
	reap
fi
# Stopped for a second and continued: the run goes on to its end.
start stop-cont REVIEW_SLEEP=3s
started
everything
g=$(go_test_of)
if [ "$ready" != yes ]; then
	ended
	verdict stop-cont 0 must-end
elif stopped stop-cont "$g"; then
	sleep 1
	if own send CONT "$g"; then
		ended
		verdict stop-cont 0 must-end
	else
		echo "FAIL stop-cont: the CONT to go test ($g) failed" >&2
		fails=$((fails + 1))
		reap
	fi
else
	reap
fi
# A signal to the entry's process group, as a terminal's ^C sends it: to
# the entry and to everything it runs at once. While the check's go vet
# runs (its tool waiting), and while the tests run. go leaves its work
# directory when a signal ends it; nothing is left in the caller's TMPDIR.
start group-INT-check REVIEW_VET_WAIT="$tmp/sig-group-INT-check/vet"
started test -e "$s/vet"
everything
if_ready pg INT
ended
verdict group-INT-check 130
start group-INT-tests REVIEW_FILES=20000
started
everything
if_ready pg INT
ended
verdict group-INT-tests 130
# A process the test started in a session of its own is ended too.
start left-session REVIEW_LEAVE=1 REVIEW_SLEEP=1s
started
ended
all=$(mark "$s/mark.left")
[ -n "$all" ] || all=no-left-pid
verdict left-session 0 must-end
all=
start pass REVIEW_SLEEP=0s
ended
verdict pass 0 must-end
start fail REVIEW_FAIL=1
ended
verdict fail 1
start pass-posix REVIEW_SLEEP=0s POSIXLY_CORRECT=1
ended
verdict pass-posix 0 must-end
# GO_TEST_MAX counts from fvrun's start, so go test's build and start
# would be in it (review #184 r1, r2: a go test 8 s late to start failed the
# case before the limit could be seen, at 3 s and at 6 s). So go test here
# is a double first on PATH: it writes MARK.pid at once and sleeps (the
# other go commands are go's own).
mkdir -p "$tmp/sig-slow"
printf '#!/bin/sh\nif [ "$1" = test ]; then\n\tset -- $(sed "s/.*) //" /proc/$$/stat)\n\techo "$$ ${20}" >"$REVIEW_MARK.pid"\n\texec sleep 60\nfi\nexec %q "$@"\n' "$(command -v go)" >"$tmp/sig-slow/go"
chmod +x "$tmp/sig-slow/go"
start limit PATH="$tmp/sig-slow:$PATH" GO_TEST_MAX=3
started
everything
ended
verdict limit 124
# A directory the test left that nobody can read is removed too.
start locked-term REVIEW_LOCK=1
started
everything
if_ready sig TERM
ended
verdict locked-term 130
start locked-fail REVIEW_LOCK=1 REVIEW_FAIL=1
ended
verdict locked-fail 1
# The caller's GOTMPDIR (here its TMPDIR) does not take go's work
# directory out of the entry's own.
start gotmpdir GOTMPDIR="$tmp/sig-gotmpdir/tmp"
started
everything
if_ready sig TERM
ended
verdict gotmpdir 130
# The pipe that tells the tests to stop has no name a test can open: one
# that wrote a line to it, then failed, does not make the entry say 0; one
# that held it open does not keep a TERM from ending it.
start pipe-write REVIEW_PIPE=write REVIEW_SLEEP=2s REVIEW_FAIL_END=1
ended
verdict pipe-write 1 must-end
start pipe-hold REVIEW_PIPE=hold REVIEW_SLEEP=20s
started
everything
if_ready sig TERM
ended
verdict pipe-hold 130
# KILL of the entry: the tests end too (its directory stays: nothing is
# left to remove it).
start kill-entry
started
everything
if_ready sig KILL
for _ in $(seq 150); do
	left=
	for p in $all; do alive "$p" && left="$left $(ps -o comm= -p "${p%%:*}")"; done
	[ -n "$left" ] || break
	sleep 0.1
done
if [ "$ready" = yes ] && [ -z "$left" ] && [ ! -e "$s/mark.end" ]; then
	echo "ok   kill-entry"
else
	why=
	[ "$ready" = yes ] || why=$ready
	[ -z "$left" ] || why="${why:+$why; }15 s after the KILL still running:$left"
	[ ! -e "$s/mark.end" ] || why="${why:+$why; }the test went on to its end"
	echo "FAIL kill-entry: $why" >&2
	fails=$((fails + 1))
fi
reap
# INT ignored when the entry starts (as under a script's &): ignored in
# the check and in the tests alike, the run goes on to its end.
for when in check tests; do
	start -i "ignored-$when" REVIEW_SLEEP=3s
	if [ "$when" = check ]; then
		started pgrep -P "$pid" -f 'go vet'
	else
		started
	fi
	if_ready sig INT
	ended
	verdict "ignored-on-entry-$when" 0 must-end
done
# go writes a text file where fvrun should be: the entry refuses (2), as
# it would a fvrun that does not pass a status through.
mkdir -p "$tmp/sig-bin"
printf '#!/bin/sh\nif [ "$1" = build ] && [ "${4:-}" = ./internal/fvrun ]; then echo "echo this is not fvrun" >"$3"; chmod 755 "$3"; exit 0; fi\nexec %q "$@"\n' "$(command -v go)" >"$tmp/sig-bin/go"
chmod +x "$tmp/sig-bin/go"
start fvrun-not-fvrun PATH="$tmp/sig-bin:$PATH" REVIEW_SLEEP=0s
ended
verdict fvrun-not-fvrun 2
# A TERM while the entry makes its directory: a double of mktemp has made
# it and holds until the TERM was sent (it is told by MARK.go; 30 s at
# most), so the TERM always comes while mktemp runs (review #184 r1: a
# double that slept a second could be done before the TERM came). The
# traps stand before mktemp runs, so the directory goes and the exit is
# 130; an entry that set them after mktemp ends by the TERM (143).
mkdir -p "$tmp/sig-mktemp"
printf '#!/bin/sh\nd=$(%q "$@") || exit\necho "$d"\n: >"$REVIEW_MARK.made"\nn=0\nwhile [ ! -e "$REVIEW_MARK.go" ] && [ "$n" -lt 300 ]; do sleep 0.1; n=$((n + 1)); done\n' "$(command -v mktemp)" >"$tmp/sig-mktemp/mktemp"
chmod +x "$tmp/sig-mktemp/mktemp"
start held-in-mktemp PATH="$tmp/sig-mktemp:$PATH"
started test -e "$s/mark.made"
everything
if_ready sig TERM
: >"$s/mark.go"
ended
verdict held-in-mktemp 130
set -e
# This tree's fvrun turns every status into 0: its own tests fail below
# it, and the entry must not say 0.
tree judge
python3 -I -c "
p='internal/fvrun/decide.go'; s=open(p).read(); old='\treturn st.ExitStatus()\n'; assert s.count(old)==1; open(p,'w').write(s.replace(old,'\treturn 0\n'))"
mkdir "$tmp/judge.tmp"
got=0
TMPDIR="$tmp/judge.tmp" scripts/go-test.sh ./internal/fvrun >"$tmp/judge.out" 2>&1 || got=$?
if [ "$got" != 0 ] && [ -z "$(ls -A "$tmp/judge.tmp")" ]; then
	echo "ok   judge (exit $got)"
else
	echo "FAIL judge: exit $got with a fvrun that returns 0 for everything; left: $(ls -A "$tmp/judge.tmp" | tr '\n' ' ')" >&2
	fails=$((fails + 1))
fi

# ---- review #144 r2: go takes the last of a flag given twice and drops an
# empty one; each is refused before anything is read.
tree flags-once
entry 2 "^scripts/go-test.sh: -tags is given twice" -- -tags=a -tags=b ./proto/api
entry 2 "^scripts/go-test.sh: -tags= has no value" -- -tags= ./proto/api

# ---- review #144 r1: cgo, which go vet hands over as cgo's Go files with
# "C" only in the import map. Needs a C compiler (CI has one).
tree cgo
printf 'package runner\n\n// static int quench(void) { return 1; }\nimport "C"\n\nvar _ = C.quench\n' >internal/runner/review_cgo.go
cc=$(go env CC)
if command -v "${cc%% *}" >/dev/null 2>&1; then
	entry 1 'cgo \(import "C"\)' CGO_ENABLED=1 -- ./proto/api
elif [ -n "${CI:-}" ]; then
	echo "FAIL cgo: no C compiler ($(go env CC)) in CI" >&2
	fails=$((fails + 1))
else
	echo "skip cgo: no C compiler ($(go env CC)) here; CI runs it"
fi

# ---- review #137 r2: the plain tag, flags in GOFLAGS, a wait in an initializer
tree r2-plain-tag
gate_reads
printf '//go:build gateReview\n\npackage runner\n\n%s\n\n%s\n' "$never" "$read_method" >internal/runner/review_extra_test.go
entry 1 "$(read_in review_extra_test.go)" -- -tags=gateReview ./proto/api

tree r2-init-wait
printf '\nvar quenchInit = <-time.After(30 * time.Second)\n' >>internal/runner/gate_test.go
entry 1 'a receive, in a declaration' -- ./proto/api

# ---- review #137 r1: the method of a zone type in another file
tree r1-method-elsewhere
gate_reads
printf '\n%s\n\n%s\n' "$never" "$read_method" >>internal/runner/fake_test.go
entry 1 "$(read_in fake_test.go)" -- ./proto/api

# ---- no "ok", no tests: a build without the zone (here its own build
# constraint) runs nothing; the same files, the zone built, run (rationale
# 3-4, 6 item 7). In one directory: what go vet would keep is keyed by
# the files' paths and bytes (that it keeps nothing of the runner:
# TestNoFactsForTheRunner).
tree zone-not-built
sed -i.orig '1s#^//go:build unix$#//go:build unix \&\& !gateReviewOff#' internal/runner/gate_test.go
rm internal/runner/gate_test.go.orig
grep -q '^//go:build unix && !gateReviewOff$' internal/runner/gate_test.go
entry 1 'did not read internal/runner/gate_test.go in this build' -- -tags=gateReviewOff ./proto/api
label=zone-built
entry 0 '^gate check: ok' -- ./proto/api
# Twice, the same build in the same directory: a check whose "ok" go vet
# kept would say nothing the second time (review #144 r2).
label=zone-built-again
entry 0 '^gate check: ok' -- ./proto/api
label=

# ---- controls: nothing to refuse
tree control-not-built
printf '//go:build unix\n\npackage runner_test\n' >internal/runner/review_ext_test.go
printf 'package runner\n\nvar _ = notOnThisSystem\n' >internal/runner/review_windows_test.go
printf '//go:build gateReview\n\npackage runner\n\nvar _ = notInThisBuild\n' >internal/runner/review_tagged_test.go
entry 0 '^gate check: ok, in the build of: go test \./proto/api$' -- ./proto/api

tree control-tag-unused
entry 0 '^gate check: ok, in the build of: go test -tags=gateReview \./proto/api$' -- -tags=gateReview ./proto/api

tree control-386
printf 'package runner\n\nimport "unsafe"\n\nvar _ [4 - unsafe.Sizeof(uintptr(0))]int\n' >internal/runner/review_size_386_test.go
entry 0 '^gate check: ok' GOARCH=386 -- ./proto/api

# ---- flags it does not take: nothing runs
tree refused
for a in -run=X -toolexec=x -gcflags=-N -ldflags=-s -race -mod=mod -vettool=x -vet=off -exec=x --tags=x; do
	entry 2 "^scripts/go-test.sh: $a is not a flag this takes" -- "$a" ./proto/api
done
entry 2 '^scripts/go-test.sh: -tags is not a flag this takes' -- -tags gateReview ./proto/api
entry 2 '^scripts/go-test.sh: -tags=x comes after a package' -- ./proto/api -tags=x

[ "$fails" = 0 ] || {
	echo "go-test-test: $fails failed" >&2
	exit 1
}
echo "go-test-test: all held"
