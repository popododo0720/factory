// Command factory is the factory CLI. It talks to factoryd over the public
// API (proto/api) and imports nothing else of this module but proto/adapter
// (internal/archtest): it goes into every agent's pod, and a server package
// would bring the store and SQLite with it.
//
// Rules for every command (Shared 2026-11-30-agent-update-cli, cli.md):
// stdout carries the result only, stderr the progress and the errors; --json
// prints the API's own JSON; the exit code is one of six (exitCode).
package main

import (
	"bytes"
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
	// and says what to do (pairUnknown). Each new command that writes says
	// here what running it again does.
	exitNoAnswer = 4
	// exitInterrupted: SIGINT or SIGTERM came while the command ran, in a
	// command that can stop on them: all but adapter-test, which the signal
	// ends as the OS does (it always did). What the command had done by
	// then stays done; its output may be cut.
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
	// interrupts turns SIGINT and SIGTERM into ctx's end while a command
	// runs; nil = leave the signals alone (a test cancels ctx instead).
	interrupts func(ctx context.Context) (context.Context, context.CancelFunc)
}

func main() {
	os.Exit(run(context.Background(), os.Args[1:], env{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr,
		getenv: os.Getenv, configDir: os.UserConfigDir, http: &http.Client{},
		interrupts: func(ctx context.Context) (context.Context, context.CancelFunc) {
			return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		}}))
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
	// keepSignals: the command cannot stop on ctx (adapter-test waits in
	// proto/adapter, which takes none), so run leaves SIGINT and SIGTERM to
	// end the process.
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

// run is the whole CLI: it finds the command, runs it, prints its error on
// stderr and turns it into an exit code with exitCode.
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
	if e.interrupts != nil && !c.keepSignals {
		var stop context.CancelFunc
		ctx, stop = e.interrupts(ctx)
		defer stop()
		// A write to a pipe nobody reads blocks; the interrupt must still
		// end the command.
		e.stdout, e.stderr = cancelWriter{ctx, e.stdout}, cancelWriter{ctx, e.stderr}
	}
	err := c.run(ctx, e, cl, rest)
	if ctx.Err() != nil {
		// Interrupted, whatever the command made of it: a write that the
		// interrupt cut, or one that a reader took after it, is not done.
		err = ctx.Err()
	}
	if err != nil {
		if q := (quiet{}); !errors.As(err, &q) {
			fmt.Fprintf(e.stderr, "factory: %v\n", err)
			if errors.Is(err, errUsage) {
				fmt.Fprintf(e.stderr, "usage: factory %s %s\n", c.name, c.args)
			}
		}
	}
	return exitCode(err)
}

// cancelWriter is w for a command that stops on ctx. Once ctx has ended,
// every write fails with ctx's error: at once when it ended before, else
// when the write is done or a second has gone by, whichever is first (a
// pipe nobody reads would block it for ever; the process is about to exit
// and the write is left behind, on a copy of the bytes).
type cancelWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c cancelWriter) Write(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	type result struct {
		n   int
		err error
	}
	own := bytes.Clone(b) // the caller may reuse b once Write has returned
	done := make(chan result, 1)
	go func() {
		n, err := c.w.Write(own)
		done <- result{n, err}
	}()
	select {
	case r := <-done:
		return r.n, r.err
	case <-c.ctx.Done():
	}
	select {
	case <-done:
	case <-time.After(time.Second):
	}
	return 0, c.ctx.Err()
}

// Errors a command returns. exitCode maps them; nothing else decides an
// exit code.
var (
	errUsage        = errors.New("usage")         // wrapped with what is wrong; run prints the command's usage line
	errNotConnected = errors.New("not connected") // no saved connection
	errNoAnswer     = errors.New("no answer")     // wrapped with the transport error or the status
	errViolations   = errors.New("violations")    // adapter-test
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
