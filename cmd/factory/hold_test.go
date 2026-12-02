package main

import (
	"os"
	"testing"

	"github.com/popododo0720/factory/proto/adapter"
)

// TestMain: the test binary is the holder of the adapters its in-process
// adapter-test runs start (adapterTest names os.Executable), as factory is
// of its own. First, before anything of the tests: a test binary that did
// not do this would run its tests again as "the holder". It is also the
// probe adapter of the holder tests (probeArg).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == holdArg {
		os.Exit(adapter.Hold(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == probeArg {
		os.Exit(probe(os.Args[2:]))
	}
	defaultSignals()
	os.Exit(m.Run())
}

// probeArg makes the test binary an adapter that says what it sees
// (probe): the holder tests run it under adapter-test.
const probeArg = "probe-adapter"
