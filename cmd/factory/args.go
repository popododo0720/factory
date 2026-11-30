package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
)

// flags is a command's flag set: errors go to the caller, not to stderr,
// and every command has --json.
func flags(name string) (*flag.FlagSet, *bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs, fs.Bool("json", false, "print the API's JSON")
}

// parse reads fs's flags from anywhere in args and returns the other
// arguments in order. After "--" everything is an argument, as it is
// written: `factory ask lead -- "-1 + 1 is?"`. A wrong flag is errUsage.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, fmt.Errorf("%w: %v", errUsage, err)
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		// Parse stopped at rest[0]: an argument, or what followed "--".
		if n := len(args) - len(rest); n > 0 && args[n-1] == "--" {
			return append(pos, rest...), nil
		}
		pos, args = append(pos, rest[0]), rest[1:]
	}
}

// want is errUsage unless there are n arguments.
func want(pos []string, n int) error {
	if len(pos) != n {
		return fmt.Errorf("%w: %d arguments, want %d", errUsage, len(pos), n)
	}
	return nil
}

// printJSON writes v as the API sends it, on one line.
func printJSON(w io.Writer, v any) error { return json.NewEncoder(w).Encode(v) }
