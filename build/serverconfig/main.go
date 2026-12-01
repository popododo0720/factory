// Command serverconfig reads a factoryd config.json on stdin the way
// factoryd reads it (internal/jsonin: one JSON object and nothing after it,
// valid UTF-8, no lone surrogate, no key twice at any depth, keys spelled
// exactly) and prints one thing from it:
//
//	serverconfig namespace -release NS   the agents' namespace: one
//	                                     namespace name, not NS (the server's)
//	serverconfig harness                 a harness the server has (the first
//	                                     by name)
//
// The value goes to stdout as it is, with no newline after it: a harness
// name may end in one (stage0 appends a mark and takes it off, so the
// shell's command substitution keeps it). A name no command-line argument
// can hold (a NUL, or more than maxName bytes) is refused. Errors go to
// stderr only. Anything else exits 2 and names what is wrong, never a
// value. stage0 reads the deployed config only through this: jq and the shell reading the same
// file took the last of two "namespace" keys, the second of two objects,
// and a "\n" the shell then dropped, and stage0 wrote to another namespace
// (reviews #103 r1, r2).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/popododo0720/factory/internal/jsonin"
)

// maxName: the longest harness name printed, in bytes. Linux holds one
// argument of up to 128 KiB (MAX_ARG_STRLEN) and all of them together
// within ARG_MAX; stage0 passes the name to agent create as one, so a
// longer one would fail only after a device is made (review #105 r1).
const maxName = 4096

// label is a DNS-1123 label, what a namespace name is.
var label = regexp.MustCompile(`\A[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\z`)

func main() {
	var out string
	err := errors.New("usage: serverconfig namespace -release NS <config.json | serverconfig harness <config.json")
	if len(os.Args) > 1 {
		fs := flag.NewFlagSet(os.Args[1], flag.ContinueOnError)
		release := fs.String("release", "", "the server's namespace, which the agents' must not be")
		var b []byte
		if fs.Parse(os.Args[2:]) == nil && fs.NArg() == 0 {
			if b, err = io.ReadAll(os.Stdin); err == nil {
				switch {
				case os.Args[1] == "namespace" && *release != "":
					out, err = agents(b, *release)
				case os.Args[1] == "harness" && *release == "":
					out, err = harness(b)
				default:
					err = errors.New("usage: serverconfig namespace -release NS <config.json | serverconfig harness <config.json")
				}
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "serverconfig:", err)
		os.Exit(2)
	}
	fmt.Print(out)
}

// file is the whole file, read as factoryd reads it.
func file(b []byte) (map[string]json.RawMessage, error) {
	top, err := jsonin.Object(b)
	if err != nil {
		return nil, fmt.Errorf("config.json: want one JSON object: %v", err)
	}
	return top, nil
}

// harness: the first harness by name; its name is the file's, so it is
// only printed, never put in an error.
func harness(b []byte) (string, error) {
	top, err := file(b)
	if err != nil {
		return "", err
	}
	hs, err := jsonin.Object(top["harnesses"])
	if err != nil || len(hs) == 0 {
		return "", errors.New("harnesses: want an object with at least one harness")
	}
	names := slices.Sorted(maps.Keys(hs))
	if names[0] == "" {
		return "", errors.New("harnesses: a harness without a name")
	}
	if strings.ContainsRune(names[0], 0) {
		return "", errors.New("harnesses: a harness name with a NUL, which no command line holds")
	}
	if len(names[0]) > maxName {
		return "", fmt.Errorf("harnesses: a harness name longer than %d bytes, more than stage0 passes as one argument", maxName)
	}
	return names[0], nil
}

func agents(b []byte, release string) (string, error) {
	top, err := file(b)
	if err != nil {
		return "", err
	}
	raw, ok := top["cluster"]
	if !ok {
		return "", errors.New("config.json: no cluster")
	}
	cl, err := jsonin.Object(raw)
	if err != nil {
		return "", errors.New("cluster: want an object")
	}
	var ns string
	if v := cl["namespace"]; len(v) == 0 || v[0] != '"' || json.Unmarshal(v, &ns) != nil {
		return "", errors.New("cluster.namespace: want a string")
	}
	if !label.MatchString(ns) {
		return "", errors.New("cluster.namespace: want a namespace name")
	}
	if ns == release {
		return "", errors.New("cluster.namespace: the server's own namespace")
	}
	return ns, nil
}
