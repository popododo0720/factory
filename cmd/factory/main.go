// Command factory is the factory CLI.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/popododo0720/factory/proto/adapter"
)

const usage = `usage: factory <command> [arguments]

commands:
  adapter-test [flags] -- <adapter command> [args]
      check an adapter against the adapter protocol (proto/adapter/SPEC.md)
`

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "adapter-test":
		return adapterTest(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	}
	fmt.Fprintf(stderr, "factory: unknown command %q\n%s", args[0], usage)
	return 2
}

type envFlag []string

func (e *envFlag) String() string { return strings.Join(*e, ",") }
func (e *envFlag) Set(v string) error {
	if !strings.Contains(v, "=") {
		return errors.New("want KEY=VALUE")
	}
	*e = append(*e, v)
	return nil
}

func adapterTest(args []string, stdout, stderr io.Writer) int {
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
		return 2
	}
	cmd := fs.Args()
	if len(cmd) == 0 {
		fs.Usage()
		return 2
	}
	opt.Env = env
	if *verbose {
		opt.Log = stderr
	}
	vs := adapter.Conformance(cmd, opt)
	if len(vs) == 1 && vs[0].Rule == adapter.RuleOptions {
		fmt.Fprintf(stderr, "factory adapter-test: %s\n", vs[0].Detail)
		return 2
	}
	for _, v := range vs {
		fmt.Fprintf(stdout, "FAIL %s\n", v)
	}
	if len(vs) > 0 {
		fmt.Fprintf(stdout, "%d violation(s): %s does not conform to adapter protocol %d\n", len(vs), cmd[0], adapter.ProtocolVersion)
		return 1
	}
	fmt.Fprintf(stdout, "PASS %s conforms to adapter protocol %d\n", cmd[0], adapter.ProtocolVersion)
	return 0
}
