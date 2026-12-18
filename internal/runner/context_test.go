//go:build unix

package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/popododo0720/factory/proto/adapter"
)

func TestBuildContextInstructionsOrderDeterminismAndCaps(t *testing.T) {
	if got := buildContextInstructions("", "mod", "base prompt"); got != "base prompt" {
		t.Fatalf("empty workspace changed instructions: %q", got)
	}

	ws := t.TempDir()
	mod := filepath.Join(ws, "internal", "api")
	if err := os.MkdirAll(mod, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "MITIGATIONS.md"), []byte("root mitigations"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "ARCHITECTURE.md"), []byte("root arch"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "SPEC.md"), []byte("root spec"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mod, "PITFALLS.md"), []byte("api pitfalls"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mod, "ARCHITECTURE.md"), []byte("api arch"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(ws, "secret.txt")
	_ = os.WriteFile(secret, []byte("secret"), 0o600)
	_ = os.Symlink(secret, filepath.Join(ws, "PITFALLS.md"))

	got1 := buildContextInstructions(ws, "internal/api", "be brief")
	got2 := buildContextInstructions(ws, "internal/api", "be brief")
	if got1 != got2 {
		t.Fatalf("not byte-identical:\n%s\n---\n%s", got1, got2)
	}
	if strings.Contains(got1, "secret") {
		t.Fatalf("symlinked PITFALLS.md was included: %s", got1)
	}
	idx := func(s string) int { return strings.Index(got1, s) }
	positions := []int{
		idx("## ARCHITECTURE.md\nroot arch"),
		idx("## SPEC.md\nroot spec"),
		idx("## MITIGATIONS.md\nroot mitigations"),
		idx("## internal/api/ARCHITECTURE.md\napi arch"),
		idx("## internal/api/PITFALLS.md\napi pitfalls"),
		idx("be brief"),
	}
	for i, p := range positions {
		if p < 0 || (i > 0 && p <= positions[i-1]) {
			t.Fatalf("unexpected section order at %d (%v) in:\n%s", i, positions, got1)
		}
	}

	trav := buildContextInstructions(ws, "../outside", "base")
	if strings.Contains(trav, "api arch") || !strings.Contains(trav, "root arch") {
		t.Fatalf("traversal scope behaved unexpectedly: %s", trav)
	}

	big := strings.Repeat("가", 10000)
	if err := os.WriteFile(filepath.Join(ws, "ARCHITECTURE.md"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	capped := buildContextInstructions(ws, "", "")
	if len(capped) > maxContextTotalBytes {
		t.Fatalf("capped total len = %d > %d", len(capped), maxContextTotalBytes)
	}
	if !strings.Contains(capped, "[truncated]") {
		t.Fatalf("expected truncation marker in %q", capped)
	}
}

func TestRunAgentInjectsWorkspaceContextPrefix(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "ARCHITECTURE.md"), []byte("root architecture rule"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.cfg.Workspace = ws
	p.start()

	tcmd := turn("tu_ctx", "check memory")
	tcmd.Instructions = "be brief"
	srv.tell(tcmd)
	end := srv.waitEnd("tu_ctx")
	if end.Outcome != adapter.OutcomeCompleted {
		t.Fatalf("turn failed: %+v", end)
	}

	raw, err := os.ReadFile(p.cmdLog)
	if err != nil {
		t.Fatal(err)
	}
	var cmd adapter.Command
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if err := json.Unmarshal([]byte(line), &cmd); err == nil && cmd.TurnID == "tu_ctx" {
			break
		}
	}
	wantPrefix := "# Factory Context Memory\n\n## ARCHITECTURE.md\nroot architecture rule\n\nbe brief"
	if cmd.Instructions != wantPrefix {
		t.Fatalf("adapter instructions = %q, want %q", cmd.Instructions, wantPrefix)
	}
}

func TestRunAgentCreatesDirsAndSetsWorkspaceCwd(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "workspace")
	sess := filepath.Join(base, "sessions")
	pwdFile := filepath.Join(base, "pwd.txt")
	srv := newFakeServer(t)
	p := newPod(t, srv.url())
	p.cfg.Workspace = ws
	p.cfg.SessionDir = sess
	p.adapter = append([]string{"sh", "-c", `pwd > "$1"; shift; exec "$@"`, "--", pwdFile}, p.config().Adapter...)
	p.start()

	srv.tell(turn("tu_dirs", "ok"))
	if end := srv.waitEnd("tu_dirs"); end.Outcome != adapter.OutcomeCompleted {
		t.Fatalf("turn failed: %+v", end)
	}
	if _, err := os.Stat(ws); err != nil {
		t.Fatalf("workspace missing: %v", err)
	}
	if _, err := os.Stat(sess); err != nil {
		t.Fatalf("sessions missing: %v", err)
	}
	gotPwd, err := os.ReadFile(pwdFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(gotPwd)) != ws {
		t.Fatalf("adapter cwd = %q, want %q", strings.TrimSpace(string(gotPwd)), ws)
	}
}
