//go:build unix

package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	wire "github.com/popododo0720/factory/proto/api"
)

// factory runs the CLI binary with its own config file; it returns the exit
// code, stdout and stderr.
func (w *world) factory(cfg string, args ...string) (int, string, string) {
	w.t.Helper()
	cmd := exec.Command(bin.cli, args...)
	cmd.Env = []string{"FACTORY_CONFIG=" + cfg, "PATH=" + os.Getenv("PATH")}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		w.t.Fatalf("factory %v: %v", args, err)
	}
	return code, out.String(), errb.String()
}

// E16 through the CLI (Shared 2026-11-30-agent-update-cli §9 E5, §10 step
// 2): the device connects with a code from `factoryd pair`; after a change
// of the instructions and a turn in the same conversation, `factory audit
// <agent>` has the agent_changed and the context_change, and ends on a live
// server, its runner still connected. --json is a Record a line.
func TestE16AuditThroughTheCLI(t *testing.T) {
	w := start(t)
	cfg := filepath.Join(t.TempDir(), "config.json")
	out, err := exec.Command(bin.factoryd, "pair", "--db", w.db).Output()
	if err != nil {
		t.Fatalf("factoryd pair: %v", err)
	}
	code, _, _ := strings.Cut(strings.TrimPrefix(string(out), "code:"), "\n")
	if c, _, errs := w.factory(cfg, "connect", "http://"+w.api, "--code", strings.TrimSpace(code)); c != 0 {
		t.Fatalf("connect: %d %s", c, errs)
	}
	a := w.pair("laptop")
	ag := a.spawn("lead")
	w.runner(ag)
	a.waitDone(a.send(ag, "one", "").ID)
	a.patch(ag, `{"instructions":"be long"}`)
	if d := a.waitDone(a.send(ag, "two", "").ID); d.State.Outcome != "completed" {
		t.Fatalf("turn 2: %+v", d.State)
	}

	c, human, errs := w.factory(cfg, "audit", "lead")
	if c != 0 {
		t.Fatalf("audit: %d %s", c, errs)
	}
	var changed, cc string
	for _, l := range strings.Split(human, "\n") {
		f := strings.SplitN(l, "  ", 7)
		if len(f) < 6 {
			continue
		}
		if f[3] != ag {
			t.Errorf("a line of another agent: %q", l)
		}
		switch f[5] {
		case wire.RecordAgentChanged:
			changed = l
		case wire.RecordContextChange:
			cc = l
		}
	}
	if !strings.HasSuffix(changed, "instructions changed (8 → 7 chars)") || !strings.HasSuffix(cc, "system prompt changed") {
		t.Errorf("audit lead:\n%s", human)
	}

	c, js, errs := w.factory(cfg, "audit", "lead", "--types", "agent_changed,context_change", "--json")
	var types []string
	sc := bufio.NewScanner(strings.NewReader(js))
	for sc.Scan() {
		var r wire.Record
		d := json.NewDecoder(strings.NewReader(sc.Text()))
		d.DisallowUnknownFields()
		if err := d.Decode(&r); err != nil {
			t.Fatalf("%q: %v", sc.Text(), err)
		}
		types = append(types, r.Type)
	}
	if c != 0 || strings.Join(types, " ") != "agent_changed context_change" {
		t.Errorf("audit --types --json: %d %v %s", c, types, errs)
	}
}
