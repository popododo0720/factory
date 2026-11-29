//go:build unix

package e2e

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Review #47 r3: with its server dead, a call and a stream each end the
// test within their deadline, with the dump; they do not wait in the
// world's socket queue. The test is run again as a child that kills its
// server and then calls (FACTORY_E2E_DEAD=call) or opens a stream (=stream).
func TestDeadServerEndsTheTest(t *testing.T) {
	if mode := os.Getenv("FACTORY_E2E_DEAD"); mode != "" {
		w := start(t)
		a := w.pair("laptop")
		w.killServer()
		if mode == "call" {
			a.turn("tu_none")
		} else {
			a.follow("turn_state")
		}
		t.Fatal("no error from a dead server")
	}
	t.Parallel()
	for _, mode := range []string{"call", "stream"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(os.Args[0], "-test.run", "^TestDeadServerEndsTheTest$", "-test.count", "1", "-test.timeout", "2m")
			cmd.Env = append(os.Environ(), "FACTORY_E2E_DEAD="+mode)
			begun := time.Now()
			out, err := cmd.CombinedOutput()
			took := time.Since(begun)
			if err == nil || !strings.Contains(string(out), "records:") || !strings.Contains(strings.ToLower(string(out)), "timeout") || strings.Contains(string(out), "no error from a dead server") || took > time.Minute {
				t.Errorf("after %v, %v:\n%s", took, err, out)
			}
		})
	}
}
