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
trap 'chmod -R u+w "$tmp" 2>/dev/null; rm -rf "$tmp"' EXIT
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
# the end of a command (exec 8>"a;b" /bin/true: #175 r2). After exec, a
# word is a redirection (its target attached or next) up to a ; | or & of
# its own, which ends the command (exec 8>&-; echo ok is descriptors only).
signals_nothing() {
	awk '
	function flag() { printf "%d ", start; bad = 1 }
	function words(s,   out, i, c, q) {
		out = ""; q = ""
		for (i = 1; i <= length(s); i++) {
			c = substr(s, i, 1)
			if (q != "\047" && c == "\\") { i++; c = substr(s, i, 1); out = out (c ~ /[;|&]/ ? "_" : c); continue }
			if (q == "" && (c == "\047" || c == "\"")) { q = c; continue }
			if (q != "" && c == q) { q = ""; continue }
			out = out (q != "" && c ~ /[;|&]/ ? "_" : c)
		}
		return out
	}
	cont { line = line $0 }
	!cont { line = $0; start = FNR }
	/\\$/ { sub(/\\$/, "", line); cont = 1; next }
	{
		cont = 0
		if (line ~ /^[[:space:]]*#/) next
		line = words(line)
		if (line ~ /(^|[^[:alnum:]_-])(kill|jobs)([^[:alnum:]_-]|$)/) { flag(); next }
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
X
bad=$(signals_nothing "$tmp/signals.sh") || :
if [ "$bad" = "1 2 3 6 7 9 11 12 14 15 18 19 20 21 22 " ]; then
	echo "ok   entry-signals-nothing-catches"
else
	echo "FAIL entry-signals-nothing-catches: flagged lines '$bad', want '1 2 3 6 7 9 11 12 14 15 18 19 20 21 22 '" >&2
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
	"syscall"
	"testing"
	"time"
)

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
		os.WriteFile(mark+".left", []byte(strconv.Itoa(c.Process.Pid)), 0o600)
	}
	os.WriteFile(mark+".pid", []byte(strconv.Itoa(os.Getpid())), 0o600)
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
alive() { [ -r "/proc/$1/stat" ] && ! sed 's/.*) //' "/proc/$1/stat" 2>/dev/null | grep -q '^[ZX]'; }
tree_of() { local p=$1 c; echo "$p"; for c in $(ps -o pid= --ppid "$p"); do tree_of "$c"; done; }
# start NAME [ENV=VALUE...]: the entry on ./proto/api, as a job; s, pid.
start() {
	s=$tmp/sig-$1
	shift
	rm -rf "$s"
	mkdir -p "$s/tmp"
	ready=
	set -m
	env --default-signal=HUP,INT,QUIT,TERM TMPDIR="$s/tmp" REVIEW_MARK="$s/mark" REVIEW_SLEEP=60s "$@" scripts/go-test.sh ./proto/api >"$s/out" 2>&1 &
	pid=$!
	set +m
}
# started [COMMAND...]: waits while the entry lives, ready_max times 20 ms
# (120 s), until COMMAND holds; by default until the test wrote MARK.pid
# (it is under way). A wait that ends otherwise fails the case whatever
# the case does next: ready says why and verdict reads it (review #153 r3:
# a case went on to signal the check after its wait ran out, and said ok).
ready_max=6000
started() {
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
everything() { all="$(tree_of "$pid" | tr '\n' ' ') $(cat "$s/mark.pid" 2>/dev/null)"; }
# ended: the entry's exit within 40 s (got), or "hung" and all of it KILLed.
ended() {
	for _ in $(seq 400); do alive "$pid" || break; sleep 0.1; done
	if alive "$pid"; then
		for p in $(tree_of "$pid") $all; do kill -KILL "$p" 2>/dev/null; done
		wait "$pid" 2>/dev/null
		got=hung
		return
	fi
	got=0
	wait "$pid" 2>/dev/null || got=$?
}
# verdict NAME WANT [may-end|must-end]: the exit, nothing of $all left
# running, nothing in the TMPDIR, and whether the test reached its end.
verdict() {
	why= left=
	case $ready in "" | yes) ;; *) why=$ready ;; esac
	[ "$got" = "$2" ] || why="${why:+$why; }exit $got, want $2"
	for p in $all; do alive "$p" && left="$left $(ps -o comm= -p "$p")"; done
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
	for p in $all; do alive "$p" && kill -KILL "$p" 2>/dev/null; done
}
# shellcheck disable=SC2086
go_test_of() { ps -o pid=,args= -p $all 2>/dev/null | awk '$2 ~ /(^|\/)go$/ && $3 == "test" {print $1; exit}'; }
# stopped NAME PID: PID is go test's and a STOP stopped it (state T), or
# the case fails here: a STOP that reached nothing proves nothing (#153 r2).
stopped() {
	if [ -n "$2" ] && kill -STOP "$2" && for _ in $(seq 50); do sed 's/.*) //' "/proc/$2/stat" 2>/dev/null | grep -q '^T' && break; sleep 0.1; done && sed 's/.*) //' "/proc/$2/stat" | grep -q '^T'; then
		return 0
	fi
	echo "FAIL $1: go test (pid '${2}') was not stopped" >&2
	fails=$((fails + 1))
	return 1
}
for sig in TERM INT HUP QUIT; do
	start "signal-$sig" REVIEW_FILES=20000
	started
	everything
	kill "-$sig" "$pid"
	ended
	verdict "signal-$sig" 130
done
# A second TERM while the entry is on its way out does not cut it short.
start two-signals REVIEW_FILES=20000
started
everything
for d in 0 0.002 0.01 0.03 0.08; do sleep "$d"; kill -TERM "$pid" 2>/dev/null || break; done
ended
verdict two-signals 130
# A test that ignores TERM is KILLed by fvrun; the entry returns after.
start test-ignores-term REVIEW_IGNORE_TERM=1
started
everything
kill -TERM "$pid"
ended
verdict test-ignores-term 130
# go test stopped (SIGSTOP): a TERM still ends it (#153 r1).
start go-stopped
started
everything
if stopped go-stopped "$(go_test_of)"; then
	kill -TERM "$pid"
	ended
	verdict go-stopped 130
else
	kill -TERM "$pid"
	ended
fi
# Stopped for a second and continued: the run goes on to its end.
start stop-cont REVIEW_SLEEP=3s
started
everything
g=$(go_test_of)
if stopped stop-cont "$g"; then
	sleep 1
	if kill -CONT "$g"; then
		ended
		verdict stop-cont 0 must-end
	else
		echo "FAIL stop-cont: the CONT to go test ($g) failed" >&2
		fails=$((fails + 1))
		ended
	fi
else
	ended
fi
# A signal to the entry's process group, as a terminal's ^C sends it: to
# the entry and to everything it runs at once. While the check's go vet
# runs (its tool waiting), and while the tests run. go leaves its work
# directory when a signal ends it; nothing is left in the caller's TMPDIR.
start group-INT-check REVIEW_VET_WAIT="$tmp/sig-group-INT-check/vet"
started test -e "$s/vet"
everything
kill -INT -- "-$pid"
ended
verdict group-INT-check 130
start group-INT-tests REVIEW_FILES=20000
started
everything
kill -INT -- "-$pid"
ended
verdict group-INT-tests 130
start limit GO_TEST_MAX=3
started
everything
ended
verdict limit 124
# A process the test started in a session of its own is ended too.
start left-session REVIEW_LEAVE=1 REVIEW_SLEEP=1s
started
ended
all=$(cat "$s/mark.left" 2>/dev/null)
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
# A directory the test left that nobody can read is removed too.
start locked-term REVIEW_LOCK=1
started
everything
kill -TERM "$pid"
ended
verdict locked-term 130
all=
start locked-fail REVIEW_LOCK=1 REVIEW_FAIL=1
ended
verdict locked-fail 1
# The caller's GOTMPDIR (here its TMPDIR) does not take go's work
# directory out of the entry's own.
start gotmpdir GOTMPDIR="$tmp/sig-gotmpdir/tmp"
started
everything
kill -TERM "$pid"
ended
verdict gotmpdir 130
# The pipe that tells the tests to stop has no name a test can open: one
# that wrote a line to it, then failed, does not make the entry say 0; one
# that held it open does not keep a TERM from ending it.
all=
start pipe-write REVIEW_PIPE=write REVIEW_SLEEP=2s REVIEW_FAIL_END=1
ended
verdict pipe-write 1 must-end
start pipe-hold REVIEW_PIPE=hold REVIEW_SLEEP=20s
started
everything
kill -TERM "$pid"
ended
verdict pipe-hold 130
# KILL of the entry: the tests end too (its directory stays: nothing is
# left to remove it).
start kill-entry
started
everything
kill -KILL "$pid"
wait "$pid" 2>/dev/null
for _ in $(seq 150); do
	left=
	for p in $all; do alive "$p" && left="$left $(ps -o comm= -p "$p")"; done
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
for p in $all; do alive "$p" && kill -KILL "$p" 2>/dev/null; done
# INT ignored when the entry starts (as under a script's &): ignored in
# the check and in the tests alike, the run goes on to its end.
for when in check tests; do
	s=$tmp/sig-ignored-$when
	ready=
	mkdir -p "$s/tmp"
	(
		trap '' INT
		exec env TMPDIR="$s/tmp" REVIEW_MARK="$s/mark" REVIEW_SLEEP=3s scripts/go-test.sh ./proto/api >"$s/out" 2>&1
	) &
	pid=$!
	if [ "$when" = check ]; then
		started pgrep -P "$pid" -f 'go vet'
	else
		started
	fi
	kill -INT "$pid"
	all=
	ended
	verdict "ignored-on-entry-$when" 0 must-end
done
# go writes a text file where fvrun should be: the entry refuses (2), as
# it would a fvrun that does not pass a status through.
mkdir -p "$tmp/sig-bin"
printf '#!/bin/sh\nif [ "$1" = build ] && [ "${4:-}" = ./internal/fvrun ]; then echo "echo this is not fvrun" >"$3"; chmod 755 "$3"; exit 0; fi\nexec %q "$@"\n' "$(command -v go)" >"$tmp/sig-bin/go"
chmod +x "$tmp/sig-bin/go"
all=
start fvrun-not-fvrun PATH="$tmp/sig-bin:$PATH" REVIEW_SLEEP=0s
ended
verdict fvrun-not-fvrun 2
# A TERM while the entry makes its directory (mktemp held open for a
# second by a double that has made it): the traps stand before mktemp
# runs, so the directory goes and the exit is 130. The windows' early
# guard aims at this moment and, at its counts, hit it in 1 of 3 runs of
# an entry that set its traps after mktemp (F2d2b1b); held, it always does.
mkdir -p "$tmp/sig-mktemp"
printf '#!/bin/sh\nd=$(%q "$@") || exit\necho "$d"\n: >"$REVIEW_MARK.made"\nsleep 1\n' "$(command -v mktemp)" >"$tmp/sig-mktemp/mktemp"
chmod +x "$tmp/sig-mktemp/mktemp"
start held-in-mktemp PATH="$tmp/sig-mktemp:$PATH"
started test -e "$s/mark.made"
everything
kill -TERM "$pid"
ended
verdict held-in-mktemp 130
# The windows: a signal at a moment the cases above do not choose (review
# #153 r1-r2, Shared go-test-fvrun 6). Each round is a fresh entry as
# above, signalled by windows.py, and is right when the entry ends 130
# (or 143 having made nothing: a TERM before its traps stand), nothing of
# it runs when it returns, and its TMPDIR is empty.
#   two-close   TERM, then INT 0-400 us later, while the test runs
#   end-window  TERM 150-700 us after the entry reaped fvrun, the test
#               passing in 1 s (exit 0 is right too: it may come too late).
#               A round that finds no fvrun below the entry (it has
#               reaped it already) missed the window and is judged by its
#               exit and cleanup alone; all rounds missing it is a FAIL.
#   early       TERM at the i-th of N even steps of the first 120 ms
#               (a 143's own $(...) reads may end on their own, in 10 s)
#   anytime     the same over the first 3.6 s
# Few rounds, so that CI runs the four in under 2 minutes: a round can
# miss a wrong entry, never fail a right one.
# What a round leaves is windows.py's own: it is a subreaper, so the
# entry's orphans come up to it, and nothing else is below it. It counts
# and KILLs only processes below itself, and signals only its own
# children, whose numbers stay theirs until it reaps them. A process of
# someone else that names the round's TMPDIR is not its (review #175 r1:
# windows.py KILLed one).
cat >"$tmp/windows.py" <<'X'
import ctypes, os, random, shutil, signal, subprocess, sys, time
name, n, out = sys.argv[1], int(sys.argv[2]), sys.argv[3]
if ctypes.CDLL(None, use_errno=True).prctl(36, 1, 0, 0, 0) != 0:  # PR_SET_CHILD_SUBREAPER
    sys.exit("FAIL %s: cannot be a subreaper: %s" % (name, os.strerror(ctypes.get_errno())))
def kids(pid):  # raises if /proc cannot say
    return [int(c) for t in os.listdir("/proc/%d/task" % pid) for c in open("/proc/%d/task/%s/children" % (pid, t)).read().split()]
def below():  # the live processes below windows.py
    found, todo = [], kids(os.getpid())
    while todo:
        p = todo.pop()
        try:
            if open("/proc/%d/stat" % p).read().rsplit(")", 1)[1].split()[0] in "ZX": continue
            todo += kids(p)
        except OSError: continue  # ended while read
        found.append(p)
    return found
def end_below():  # KILL own children and reap them, until none is left
    for _ in range(1000):
        while True:
            try:
                if os.waitpid(-1, os.WNOHANG)[0] == 0: break
            except ChildProcessError: break
        left = kids(os.getpid())
        if not left: return
        for k in left: os.kill(k, signal.SIGKILL)
        time.sleep(0.01)
    sys.exit("FAIL %s: what a round left does not end" % name)
def spin(us):
    t0 = time.perf_counter()
    while time.perf_counter() - t0 < us / 1e6: pass
def mark(t, p):  # the test is under way, within 120 s while the entry lives
    for _ in range(6000):
        try: return int(open(t + "/mark.pid").read())
        except (OSError, ValueError): pass
        if p.poll() is not None: return None
        time.sleep(0.02)
    return None
start, bad, missed = time.time(), [], 0
for i in range(n):
    t = os.path.join(out, name)
    subprocess.run(["chmod", "-R", "u+rwX", t], stderr=subprocess.DEVNULL)
    shutil.rmtree(t, ignore_errors=True)
    os.makedirs(t + "/tmp")
    e = dict(os.environ, TMPDIR=t + "/tmp", REVIEW_MARK=t + "/mark", REVIEW_SLEEP="1s" if name == "end-window" else "60s")
    p = subprocess.Popen(["env", "--default-signal=HUP,INT,QUIT,TERM", "scripts/go-test.sh", "./proto/api"], env=e,
                         stdout=open(t + "/out", "w"), stderr=subprocess.STDOUT, start_new_session=True)
    test, want, why = None, (130,), ""
    if name in ("early", "anytime"):
        time.sleep(i * (0.12 if name == "early" else 3.6) / n)
        os.kill(p.pid, signal.SIGTERM)
        want = (130, 143)
    else:
        test = mark(t, p)
        if test is None:
            why = "the test was never under way"
        elif name == "two-close":
            os.kill(p.pid, signal.SIGTERM)
            spin(random.uniform(0, 400))
            os.kill(p.pid, signal.SIGINT)
        else:
            want = (0, 130)
            try: fv = int(open("/proc/%d/task/%d/children" % (p.pid, p.pid)).read().split()[0])
            except (OSError, IndexError, ValueError): fv = None  # reaped already, or the entry ended
            if fv is None: missed += 1
            else:
                t0 = time.time()
                while os.path.exists("/proc/%d" % fv) and time.time() - t0 < 60: pass
                if os.path.exists("/proc/%d" % fv): missed += 1  # its reaping was not seen (#175 r2)
                spin(random.uniform(150, 700))
                os.kill(p.pid, signal.SIGTERM)  # its own child, not reaped yet
    try: rc = p.wait(timeout=60)
    except subprocess.TimeoutExpired:
        p.kill(); p.wait(); rc = "hung"
    if isinstance(rc, int) and rc < 0: rc = 128 - rc  # ended by that signal, as a shell says it
    # 143 is a TERM before the traps: bash ended at the default, and a
    # $(dirname) or $(go env) it was waiting for, not signalled, ends on
    # its own. Those get 10 s; after a 130 nothing may run at all.
    t0 = time.time()
    while rc == 143 and below() and time.time() - t0 < 10: time.sleep(0.05)
    left, running = os.listdir(t + "/tmp"), below()
    if rc == 143 and left: why += " exit 143 having made something;"
    elif rc not in want: why += " exit %s;" % rc
    if left: why += " left in its TMPDIR: %s;" % " ".join(sorted(left)[:3])
    if running: why += " still running: %d;" % len(running)
    end_below()
    if why: bad.append("round %d:%s" % (i, why.rstrip(";")))
if missed == n: bad.append("no round found fvrun below the entry: the window was never reached")
took = "%d of %d, %.0f s%s" % (n - len(bad), n, time.time() - start, ", %d missed the window" % missed if missed else "")
if bad: print("FAIL %s (%s): %s" % (name, took, "; ".join(bad[:3])))
else: print("ok   %s (%s)" % (name, took))
sys.exit(1 if bad else 0)
X
# An onlooker, not below windows.py, names each round's TMPDIR: the
# windows pass and leave it running (review #175 r1). It reads a pipe
# whose only writer is this shell, and ends at its end of file: when the
# shell closes it below, or ends in any way (review #175 r2: it outlived
# a TERM, and its number was signalled after it was reaped). It is alive
# when a write to it does not fail; nothing here uses its number.
exec {onlooker}> >(exec python3 -I -c 'import sys; sys.stdin.buffer.read()' "$tmp/sig-windows/"{two-close,end-window,early,anytime}/tmp/)
for w in two-close:15 end-window:15 early:60 anytime:20; do
	if python3 -I "$tmp/windows.py" "${w%:*}" "${w#*:}" "$tmp/sig-windows" >"$tmp/window.out" 2>&1 {onlooker}>&-; then
		cat "$tmp/window.out"
	else
		cat "$tmp/window.out" >&2
		fails=$((fails + 1))
	fi
done
if (trap '' PIPE && printf x >&"$onlooker") 2>/dev/null; then
	echo "ok   windows-leave-an-onlooker"
else
	echo "FAIL windows-leave-an-onlooker: a process that only names the rounds' TMPDIR was ended" >&2
	fails=$((fails + 1))
fi
exec {onlooker}>&-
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
