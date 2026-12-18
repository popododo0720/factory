// Command factory is the factory CLI. It talks to factoryd over the public
// API (proto/api) and imports nothing else of this module but proto/adapter
// and internal/jsonin, a standard-library-only leaf it reads answers with
// (internal/archtest): it goes into every agent's pod, and a server package
// would bring the store and SQLite with it.
//
// Rules for every command (Shared 2026-11-30-agent-update-cli, cli.md):
// stdout carries the result only, stderr the progress and the errors; --json
// prints the API's own JSON; the exit code is one of six (exitCode).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/popododo0720/factory/proto/adapter"
	"github.com/popododo0720/factory/proto/api"
)

// Exit codes. The whole list; a command never returns another one.
const (
	exitOK = 0
	// exitNo: the server answered and the answer is no (an ErrorResponse
	// but unauthenticated and unavailable), or adapter-test found
	// violations.
	exitNo = 1
	// exitUsage: the command line is wrong. Nothing was sent.
	exitUsage = 2
	// exitNotConnected: there is no saved connection, or the server said
	// unauthenticated (the device was revoked). `factory connect` fixes it.
	exitNotConnected = 3
	// exitNoAnswer: no ErrorResponse and no success: the server cannot be
	// reached, answered unavailable, or something else answered (a proxy's
	// HTML, a redirect, an answer that is not whole). For a call that
	// writes, whether it happened is not known. Run again: device revoke
	// ends the same; device pair makes another code (a lost one stays good
	// until it expires); connect is not safe to repeat with the same code
	// and says what to do (pairUnknown); agent create never makes a second
	// agent, but is refused (name_taken, children_limit, ...) if the first
	// one happened: agent ls tells, and it says so; agent set and abort end
	// the same; ask sends again with its key by itself, and when that is
	// not enough says the key: run with --key K, it makes no second turn
	// (a run without it has a new key); watch reset and watch pause end
	// the same, while watch create may have made one (watch ls tells). Each new command that writes says here what running it
	// again does.
	exitNoAnswer = 4
	// exitInterrupted: SIGINT or SIGTERM came while a command ran (run), or
	// a test ended the command's context. What the command had done by
	// then stays done; its output may be cut. Before a command runs (help,
	// usage, an unknown command) and in adapter-test the signal ends the
	// process as the OS does.
	exitInterrupted = 130
)

// env is everything a command touches besides its arguments. main fills it
// from the process; a test fills it with buffers, a temp dir and the
// address of a test server.
type env struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	getenv         func(string) string
	configDir      func() (string, error) // os.UserConfigDir
	http           *http.Client
	// interrupts hooks SIGINT and SIGTERM while a command runs: they come
	// on sigs. stop unhooks them and returns once every signal the process
	// got before is on sigs (signal.Stop). nil = leave the signals alone (a
	// test ends ctx itself).
	interrupts func() (sigs <-chan os.Signal, stop func())
}

// holdArg makes this binary an adapter's holder (adapter.Hold): adapter-test
// starts it, nobody types it. It is not a command: no signal is hooked, no
// configuration is read, and what follows it is the adapter's command line.
const holdArg = "adapter-test-hold"

func main() {
	if len(os.Args) > 1 && os.Args[1] == holdArg {
		os.Exit(adapter.Hold(os.Args[2:]))
	}
	os.Exit(run(context.Background(), os.Args[1:], env{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr,
		getenv: os.Getenv, configDir: os.UserConfigDir, http: &http.Client{}, interrupts: interrupts}))
}

// interrupts is env.interrupts of the process. It also takes SIGPIPE, for
// good: a write to a pipe whose reader has gone then fails with EPIPE, which
// the command returns, where the OS would end the process with SIGPIPE
// (141), after an interrupt too (review #73 r1). It stays taken after stop:
// a write left behind by run may still fail until the process exits.
func interrupts() (<-chan os.Signal, func()) {
	sigs, pipe := make(chan os.Signal, 1), make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	return sigs, func() { signal.Stop(sigs) }
}

// command is one entry of the table: "connect", "device pair", ...
type command struct {
	name  string // as typed, words joined by a space
	args  string // for the usage line: "<device id>"
	short string
	// needsConn: the command calls the server with the saved connection.
	// run hands over a client that loads it at the first call, so a wrong
	// command line is told as such with no connection; else the client is
	// nil.
	needsConn bool
	// keepSignals: run leaves SIGINT and SIGTERM to end the process as the
	// OS does. adapter-test: it waits in proto/adapter, which takes no
	// context, and its adapter ends when its stdin closes with the process.
	keepSignals bool
	run         func(ctx context.Context, e env, cl *client, args []string) error
}

var commands []command // set in init: the commands refer to usage, which reads the table

func init() {
	commands = []command{
		{name: "connect", args: "<url> [--code C] [--name N] [--allow-http]", short: "connect this device to a server with a pairing code", run: connect},
		{name: "device pair", short: "a pairing code for the next device", needsConn: true, run: devicePair},
		{name: "device ls", short: "the devices, revoked ones too", needsConn: true, run: deviceList},
		{name: "device revoke", args: "<device id>", short: "revoke a device (this one too)", needsConn: true, run: deviceRevoke},
		{name: "agent create", args: "<name> --harness H --model M [--parent A] [--pod always|on-demand] [--instructions T|@file] [--secret S]... [--login-group G] [--spawn-disposable P --spawn-standing P]",
			short: "create an agent (a child names both --harness and --model or neither)", needsConn: true, run: agentCreate},
		{name: "agent ls", short: "the live agents, as a tree", needsConn: true, run: agentList},
		{name: "agent set", args: "<agent> [--model M] [--instructions T|@file]", short: "change an agent's model or instructions, from its next turn", needsConn: true, run: agentSet},
		{name: "ask", args: "<agent> <message|-> [--new] [--key K] [--no-wait] [--async] [--server S --token-hash H]", short: "send a message; wait for the answer (stdout), the turn's records on stderr", needsConn: true, run: ask},
		{name: "report", args: "<message|-> [--new] [--key K] [--server S --token-hash H]", short: "send an asynchronous report to this agent's parent", needsConn: true, run: report},
		{name: "log", args: "<turn id>", short: "a turn's records, a line each; follows a turn that is not done", needsConn: true, run: logTurn},
		{name: "abort", args: "<turn id>", short: "ask a turn to stop", needsConn: true, run: abort},
		{name: "audit", args: "[<agent>] [--subtree] [--types a,b] [--after N]", short: "the records, from the first to the end, of the agent (and below it) or all", needsConn: true, run: audit},
		{name: "search", args: "<query> [--agent A] [--subtree] [--types a,b] [--limit N]", short: "full-text search stored records (SQLite FTS5)", needsConn: true, run: searchRecordsCLI},
		{name: "handoff", args: "<agent> [--session S] [--max-bytes N]", short: "render a compact session handoff summary for an agent", needsConn: true, run: handoffCLI},
		{name: "watch create", args: "<agent> --interval D --prompt T --eval-command C [--eval-harness H] [--eval-model M] [--max-errors N] [--paused]",
			short: "attach a bounded watch loop with an isolated eval gate to an agent", needsConn: true, run: watchCreate},
		{name: "watch ls", short: "list watches visible to the caller", needsConn: true, run: watchList},
		{name: "watch reset", args: "<watch id>", short: "reset a tripped or paused watch to idle", needsConn: true, run: watchReset},
		{name: "watch pause", args: "<watch id>", short: "pause a watch", needsConn: true, run: watchPause},
		{name: "login add", args: "<group> --harness H", short: "add a subscription login", needsConn: true, run: loginAdd},
		{name: "login ls", short: "list subscription logins", needsConn: true, run: loginList},
		{name: "login rm", args: "<login id>", short: "remove a subscription login", needsConn: true, run: loginRemove},
		{name: "login push", args: "<login id> --valid-until RFC3339 [--file PATH]", short: "push a short-lived credential for a login", needsConn: true, run: loginPush},
		{name: "adapter-test", args: "[flags] -- <adapter command> [args]", short: "check an adapter against the adapter protocol (proto/adapter/SPEC.md)",
			keepSignals: true, run: adapterTest},
	}
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: factory <command> [arguments] [--json]\n\ncommands:")
	for _, c := range commands {
		fmt.Fprintf(w, "  %s %s\n      %s\n", c.name, c.args, c.short)
	}
}

// find is the command args start with, and the rest of args.
func find(args []string) (command, []string, bool) {
	for _, c := range commands {
		words := strings.Fields(c.name)
		if len(args) >= len(words) && strings.Join(args[:len(words)], " ") == c.name {
			return c, args[len(words):], true
		}
	}
	return command{}, nil, false
}

// run is the whole CLI: it finds the command and runs it (runOne).
//
// A signal (interrupts) ends the command's context. The command stops at
// the next thing that takes ctx; one that waits where nothing does (a
// config file on a FIFO, a pipe nobody reads, a terminal) is not waited
// for: run gives it signalGrace to print what it has to say, then returns
// 130 and the process exits, leaving it behind (review #62 r1). A command
// that ends on its own is 130 too when a signal came before: run unhooks
// the signals, which waits for one on its way, before it decides (review
// #73 r1).
func run(ctx context.Context, args []string, e env) int {
	if len(args) == 0 {
		usage(e.stderr)
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "--help":
		usage(e.stdout)
		return exitOK
	}
	c, rest, ok := find(args)
	if !ok {
		fmt.Fprintf(e.stderr, "factory: unknown command %q\n", strings.Join(args[:min(2, len(args))], " "))
		usage(e.stderr)
		return exitUsage
	}
	var cl *client
	if c.needsConn {
		cl = &client{load: func() (conn, error) { return loadConn(e) }, http: e.http}
	}
	if e.interrupts == nil || c.keepSignals {
		return runOne(ctx, c, e, cl, rest)
	}
	sigs, stop := e.interrupts()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- runOne(ctx, c, e, cl, rest) }()
	select {
	case code := <-done:
		stop()
		select {
		case <-sigs:
			return exitInterrupted
		default:
			return code
		}
	case <-sigs:
	}
	cancel() // the signals stay hooked: one more in the grace does not end the process (review #73 r2)
	select {
	case <-done:
	case <-time.After(signalGrace):
	}
	return exitInterrupted
}

// signalGrace is how long run waits, after a signal, for the command to
// end on its own.
const signalGrace = time.Second

// runOne runs c, prints its error on stderr and turns it into an exit code
// with exitCode. The code is decided after the error is printed: a context
// that has ended by then is 130 whatever the command made of it (a write the
// signal cut, an answer that came after it), so a signal that came while
// the error was being written is not lost (review #62 r1).
func runOne(ctx context.Context, c command, e env, cl *client, args []string) int {
	err := c.run(ctx, e, cl, args)
	if err != nil {
		if q := (quiet{}); !errors.As(err, &q) {
			fmt.Fprintf(e.stderr, "factory: %v\n", err)
			if errors.Is(err, errUsage) {
				fmt.Fprintf(e.stderr, "usage: factory %s %s\n", c.name, c.args)
			}
		}
	}
	if ctx.Err() != nil {
		return exitInterrupted
	}
	return exitCode(err)
}

// Errors a command returns. exitCode maps them; nothing else decides an
// exit code.
var (
	errUsage        = errors.New("usage")              // wrapped with what is wrong; run prints the command's usage line
	errNotConnected = errors.New("not connected")      // no saved connection
	errNoAnswer     = errors.New("no answer")          // wrapped with the transport error or the status
	errViolations   = errors.New("violations")         // adapter-test
	errTurnNotOK    = errors.New("turn not completed") // ask: the turn ended failed or aborted
)

// quiet is an error the command has printed itself: run adds nothing.
type quiet struct{ error }

func (q quiet) Unwrap() error { return q.error }

// apiError is an ErrorResponse the server sent. Its text starts with the
// API's own words, code and reason, so a script reads them without a second
// list:
//
//	<code>: <message>
//	<code>/<reason>: <message>
type apiError struct {
	Status int
	Body   api.Error // a field, not embedded: its name would clash with the method Error
}

func (e *apiError) Error() string {
	s := string(e.Body.Code)
	if e.Body.Reason != "" {
		s += "/" + e.Body.Reason
	}
	s += ": " + e.Body.Message
	if e.Body.RetryAfterS > 0 {
		s += fmt.Sprintf(" (try again in %ds)", e.Body.RetryAfterS)
	}
	return s
}

// exitCode: nil 0; errUsage 2; errNotConnected or unauthenticated 3;
// errNoAnswer, unavailable, or a code this CLI does not know with a 5xx
// status (openapi.yaml, "Reading failures") 4; a cancelled context 130;
// everything else 1.
func exitCode(err error) int {
	var ae *apiError
	isAPI := errors.As(err, &ae)
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, context.Canceled):
		return exitInterrupted
	case errors.Is(err, errUsage):
		return exitUsage
	case errors.Is(err, errNotConnected), isAPI && ae.Body.Code == api.ErrUnauthenticated:
		return exitNotConnected
	case errors.Is(err, errNoAnswer), isAPI && ae.Body.Code == api.ErrUnavailable,
		isAPI && ae.Status >= 500 && !knownCode(ae.Body.Code):
		return exitNoAnswer
	}
	return exitNo
}

func knownCode(c api.ErrorCode) bool {
	for _, k := range api.ErrorCodes() {
		if c == k {
			return true
		}
	}
	return false
}
