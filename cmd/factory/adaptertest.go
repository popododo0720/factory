package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/popododo0720/factory/proto/adapter"
)

type envFlag []string

func (e *envFlag) String() string { return strings.Join(*e, ",") }
func (e *envFlag) Set(v string) error {
	if !strings.Contains(v, "=") {
		return errors.New("want KEY=VALUE")
	}
	*e = append(*e, v)
	return nil
}

// adapter-test [flags] -- <adapter command> [args]: the conformance checks
// of proto/adapter. Its flags come before the command; everything after it
// is the adapter's. A signal (ctx) kills the adapter's process group: the
// adapter is in a group of its own, which a terminal's Ctrl-C does not reach.
func adapterTest(ctx context.Context, e env, _ *client, args []string) error {
	stdout, stderr := e.stdout, e.stderr
	fs := flag.NewFlagSet("adapter-test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: factory adapter-test [flags] -- <adapter command> [args]")
		fs.PrintDefaults()
	}
	var opt adapter.Options
	var env envFlag
	fs.StringVar(&opt.Models[0], "model-a", "", "first model name the harness accepts (default conformance-model-a)")
	fs.StringVar(&opt.Models[1], "model-b", "", "second model name the harness accepts (default conformance-model-b)")
	fs.DurationVar(&opt.ReadyTimeout, "ready-timeout", 0, "time to wait for the ready line (default 30s)")
	fs.DurationVar(&opt.TurnTimeout, "turn-timeout", 0, "time to wait for one turn to end (default 5m)")
	fs.DurationVar(&opt.AbortTimeout, "abort-timeout", 0, "time to wait for an aborted turn to end (default 30s)")
	fs.DurationVar(&opt.ExitTimeout, "exit-timeout", 0, "time to wait for exit after stdin closes (default 10s)")
	fs.Var(&env, "env", "KEY=VALUE added to the adapter's environment (repeatable)")
	verbose := fs.Bool("v", false, "print the transcript to stderr")
	if err := fs.Parse(args); err != nil {
		return quiet{fmt.Errorf("%w: %v", errUsage, err)}
	}
	cmd := fs.Args()
	if len(cmd) == 0 {
		fs.Usage()
		return quiet{errUsage}
	}
	self, err := running()
	if err != nil {
		return fmt.Errorf("adapter-test: cannot find this program to hold the adapter: %w", err)
	}
	opt.Hold = []string{self, holdArg}
	opt.Env = env
	opt.Stop = ctx.Done()
	if *verbose {
		opt.Log = stderr
	}
	vs := adapter.Conformance(cmd, opt)
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(vs) == 1 && vs[0].Rule == adapter.RuleOptions {
		fmt.Fprintf(stderr, "factory adapter-test: %s\n", vs[0].Detail)
		return quiet{errUsage}
	}
	var out strings.Builder
	for _, v := range vs {
		fmt.Fprintf(&out, "FAIL %s\n", v)
	}
	if len(vs) > 0 {
		fmt.Fprintf(&out, "%d violation(s): %s does not conform to adapter protocol %d\n", len(vs), cmd[0], adapter.ProtocolVersion)
	} else {
		fmt.Fprintf(&out, "PASS %s conforms to adapter protocol %d\n", cmd[0], adapter.ProtocolVersion)
	}
	// The verdict is written aside: a signal while the write waits (a full
	// pipe) ends the run at once, and what the pipe has not taken is not
	// said (review #162 r1).
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(stdout, out.String())
		written <- err
	}()
	select {
	case err := <-written:
		if err != nil {
			return err
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	if len(vs) > 0 {
		return quiet{errViolations}
	}
	return nil
}

// running names the program this process runs, to start it again as an
// adapter's holder. Where there is /proc/self/exe (Linux) that is the name:
// it is the file this process runs even when the path it was started from
// has since been replaced or removed. Elsewhere it is that path, and where
// the system does not tell it (Linux with no /proc), the path this process
// was started by.
func running() (string, error) {
	const exe = "/proc/self/exe"
	if _, err := os.Stat(exe); err == nil {
		return exe, nil
	}
	if self, err := os.Executable(); err == nil {
		return self, nil
	}
	self, err := exec.LookPath(os.Args[0])
	if err != nil || filepath.IsAbs(self) {
		return self, err
	}
	wd, err := os.Getwd() // the holder is started in the adapter's workspace
	if err != nil {
		return "", err
	}
	return joinRaw(wd, self), nil
}
