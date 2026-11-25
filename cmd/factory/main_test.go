package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdapterTest(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fakeadapter")
	if out, err := exec.Command("go", "build", "-o", bin, "../../proto/adapter/fakeadapter").CombinedOutput(); err != nil {
		t.Fatalf("build fakeadapter: %v\n%s", err, out)
	}
	wd, _ := os.Getwd()
	rel, err := filepath.Rel(wd, bin)
	if err != nil {
		t.Fatal(err)
	}
	fast := []string{"-ready-timeout=2s", "-turn-timeout=10s", "-abort-timeout=5s", "-exit-timeout=2s"}
	for _, tc := range []struct {
		name string
		args []string
		code int
		out  string
	}{
		{"reference passes", append(fast, "--", bin), 0, "PASS "},
		{"broken fails", append(fast, "--", bin, "-break=stale-model"), 1, "FAIL context.model"},
		{"relative path", append(fast, "--", rel), 0, "PASS "},
		{"no command", nil, 2, ""},
		{"refused env", append(fast, "-env", "FACTORY_TOKEN=x", "--", bin), 2, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(append([]string{"adapter-test"}, tc.args...), &stdout, &stderr)
			if code != tc.code || !strings.Contains(stdout.String(), tc.out) {
				t.Errorf("exit %d, want %d; stdout:\n%s\nstderr:\n%s", code, tc.code, stdout.String(), stderr.String())
			}
		})
	}
}
