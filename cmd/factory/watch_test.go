package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

func TestWatchCLICreateListPauseResetAndAuthz(t *testing.T) {
	s := newServer(t)
	a := testEnv(t)
	if code, _, errs := cli(t, a, "connect", s.url, "--code", s.code(t)); code != exitOK {
		t.Fatal(errs)
	}
	if code, _, errs := cli(t, a, "agent", "create", "l3", "--harness", "pi", "--model", "m", "--pod", "always"); code != exitOK {
		t.Fatal(errs)
	}
	if code, _, errs := cli(t, a, "agent", "create", "l4", "--parent", "l3"); code != exitOK {
		t.Fatal(errs)
	}

	// Usage validation.
	for _, bad := range [][]string{
		{"watch", "create", "l4", "--interval", "0s", "--prompt", "p", "--eval-command", "true"},
		{"watch", "create", "l4", "--interval", "1500ms", "--prompt", "p", "--eval-command", "true"},
		{"watch", "create", "l4", "--interval", "10s", "--eval-command", "true"},
		{"watch", "create", "l4", "--interval", "10s", "--prompt", "p"},
		{"watch", "create", "l4", "--interval", "10s", "--prompt", "p", "--eval-command", "true", "--max-errors", "99"},
	} {
		if code, _, _ := cli(t, a, bad...); code != exitUsage {
			t.Errorf("%v: exit %d, want %d", bad, code, exitUsage)
		}
	}

	code, out, errs := cli(t, a, "watch", "create", "l4", "--interval", "30s", "--prompt", "check tests", "--eval-command", "go test ./...", "--paused", "--json")
	if code != exitOK {
		t.Fatalf("watch create failed: %s", errs)
	}
	var w wire.Watch
	if err := json.Unmarshal([]byte(out), &w); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(w.ID, wire.WatchIDPrefix) || w.State != wire.WatchPaused || w.IntervalS != 30 || w.MaxRepeatErrors != 3 {
		t.Fatalf("unexpected watch: %+v", w)
	}

	code, out, errs = cli(t, a, "watch", "ls")
	if code != exitOK || !strings.Contains(out, w.ID) || !strings.Contains(out, "go test ./...") {
		t.Fatalf("watch ls failed: code=%d out=%q errs=%q", code, out, errs)
	}

	// L4 pod token cannot reset its own watch.
	l4ID := domain.AgentID(agents(t, a)["l4"].ID)
	_, podTok, err := s.svc.NewPodRun(context.Background(), l4ID, "")
	if err != nil {
		t.Fatal(err)
	}
	podEnv := testEnv(t)
	podEnv.vars["FACTORY_SERVER_URL"] = s.url
	podEnv.vars["FACTORY_TOKEN"] = podTok
	if code, _, errs := cli(t, podEnv, "watch", "reset", w.ID); code != exitNo || !strings.Contains(errs, "forbidden") {
		t.Fatalf("expected forbidden for L4 self-reset, got code=%d errs=%q", code, errs)
	}

	// Reset and pause as human.
	code, out, errs = cli(t, a, "watch", "reset", w.ID, "--json")
	if code != exitOK {
		t.Fatalf("watch reset failed: %s", errs)
	}
	var resetW wire.Watch
	if err := json.Unmarshal([]byte(out), &resetW); err != nil || resetW.State != wire.WatchIdle {
		t.Fatalf("reset = %+v, err=%v", resetW, err)
	}

	code, out, errs = cli(t, a, "watch", "pause", w.ID)
	if code != exitOK || !strings.Contains(out, "paused") {
		t.Fatalf("watch pause failed: code=%d out=%q errs=%q", code, out, errs)
	}
}
