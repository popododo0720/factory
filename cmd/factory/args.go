package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
)

// flags is a command's flag set: errors go to the caller, not to stderr,
// and every command has --json.
func flags(name string) (*flag.FlagSet, *bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs, fs.Bool("json", false, "print the API's JSON")
}

// parse reads fs's flags from anywhere in args and returns the other
// arguments in order. A flag is -name or --name; one that is not boolean
// takes its value as -name=v or from the next argument, whatever it is
// ("--" too). A "--" that is not a flag's value ends the flags: everything
// after it is an argument, as written (`factory ask lead -- "-1 + 1 is?"`).
// "-" alone is an argument (stdin). A wrong flag is errUsage.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(pos, args[i+1:]...), nil
		}
		if len(a) < 2 || a[0] != '-' {
			pos = append(pos, a)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(a[1:], "-"), "=")
		f := fs.Lookup(name)
		if f == nil || name == "" || strings.HasPrefix(name, "-") {
			return nil, fmt.Errorf("%w: flag provided but not defined: %s", errUsage, a)
		}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() && !hasValue {
			value = "true"
		} else if !hasValue {
			if i+1 == len(args) {
				return nil, fmt.Errorf("%w: flag needs a value: %s", errUsage, a)
			}
			i++
			value = args[i]
		}
		if err := fs.Set(name, value); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", errUsage, a, err)
		}
	}
	return pos, nil
}

// want is errUsage unless there are n arguments.
func want(pos []string, n int) error {
	if len(pos) != n {
		return fmt.Errorf("%w: %d arguments, want %d", errUsage, len(pos), n)
	}
	return nil
}

// printJSON writes v as the API sends it, on one line.
func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // as the API writes it: a payload's "<" stays "<"
	return enc.Encode(v)
}
