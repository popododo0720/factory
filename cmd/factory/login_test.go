package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

func TestLoginCLIAddListPushRemoveAndAuthz(t *testing.T) {
	s := newServer(t)
	a := testEnv(t)
	if code, _, errs := cli(t, a, "connect", s.url, "--code", s.code(t)); code != exitOK {
		t.Fatal(errs)
	}

	for _, bad := range [][]string{
		{"login", "add", "claude"},
		{"login", "add", "", "--harness", "pi"},
		{"login", "push", "lg_1"},
		{"login", "push", "lg_1", "--valid-until", "not-a-time"},
	} {
		if code, _, _ := cli(t, a, bad...); code != exitUsage {
			t.Errorf("%v: exit %d, want %d", bad, code, exitUsage)
		}
	}

	code, out, errs := cli(t, a, "login", "add", "claude-max", "--harness", "pi", "--json")
	if code != exitOK {
		t.Fatalf("login add: %s", errs)
	}
	var added wire.Login
	if err := json.Unmarshal([]byte(out), &added); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(added.ID, wire.LoginIDPrefix) || added.Harness != "pi" || added.Group != "claude-max" || added.State.Type != wire.LoginNeedsHuman {
		t.Fatalf("added = %+v", added)
	}

	credFile := filepath.Join(t.TempDir(), "cred.json")
	if err := os.WriteFile(credFile, []byte(`{"token":"cli_cred_tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	vu := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	code, out, errs = cli(t, a, "login", "push", added.ID, "--valid-until", vu, "--file", credFile, "--json")
	if code != exitOK {
		t.Fatalf("login push: %s", errs)
	}
	var pushed wire.Login
	if err := json.Unmarshal([]byte(out), &pushed); err != nil {
		t.Fatal(err)
	}
	if pushed.ID != added.ID || pushed.State.Type != wire.LoginReady {
		t.Fatalf("pushed = %+v", pushed)
	}

	code, out, errs = cli(t, a, "login", "ls")
	if code != exitOK || !strings.Contains(out, added.ID) || !strings.Contains(out, "claude-max") || !strings.Contains(out, wire.LoginReady) {
		t.Fatalf("login ls: code=%d out=%q errs=%q", code, out, errs)
	}

	if code, _, errs := cli(t, a, "agent", "create", "w", "--harness", "pi", "--model", "m"); code != exitOK {
		t.Fatal(errs)
	}
	wID := domain.AgentID(agents(t, a)["w"].ID)
	_, podTok, err := s.svc.NewPodRun(context.Background(), wID, "")
	if err != nil {
		t.Fatal(err)
	}
	podEnv := testEnv(t)
	podEnv.vars["FACTORY_SERVER_URL"] = s.url
	podEnv.vars["FACTORY_TOKEN"] = podTok
	if code, _, errs := cli(t, podEnv, "login", "ls"); code != exitNo || !strings.Contains(errs, "forbidden") {
		t.Fatalf("agent login ls = (%d, %q), want forbidden", code, errs)
	}

	code, out, errs = cli(t, a, "login", "rm", added.ID)
	if code != exitOK || !strings.Contains(out, "removed "+added.ID) {
		t.Fatalf("login rm: code=%d out=%q errs=%q", code, out, errs)
	}

	var list wire.LoginList
	code, out, errs = cli(t, a, "login", "ls", "--json")
	if code != exitOK || json.Unmarshal([]byte(out), &list) != nil || len(list.Logins) != 0 {
		t.Fatalf("login ls after rm: code=%d out=%q errs=%q", code, out, errs)
	}
}
