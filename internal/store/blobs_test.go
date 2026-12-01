package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestAddBlob(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := live(s, "ag_1", "pr_1"); err != nil {
		t.Fatal(err)
	}
	if err := live(s, "ag_2", "pr_2"); err != nil {
		t.Fatal(err)
	}
	commits := 0
	s.AfterCommit(func() { commits++ })
	sha := strings.Repeat("ab", 32)
	if created, err := s.AddBlob(ctx, "ag_1", "pr_1", sha, 7); err != nil || !created {
		t.Fatalf("first: %v %v", created, err)
	}
	if created, err := s.AddBlob(ctx, "ag_1", "pr_1", sha, 7); err != nil || created {
		t.Fatalf("again: %v %v", created, err)
	}
	if commits != 1 {
		t.Errorf("%d commits, want 1: a repeat writes nothing", commits)
	}
	// Another agent with the same bytes gets a row of its own.
	if created, err := s.AddBlob(ctx, "ag_2", "pr_2", sha, 7); err != nil || !created {
		t.Fatalf("other agent: %v %v", created, err)
	}
	var rows int
	s.db.QueryRow(`SELECT COUNT(*) FROM blobs WHERE sha256 = ? AND bytes = 7`, sha).Scan(&rows)
	if rows != 2 {
		t.Errorf("%d rows, want 2", rows)
	}
}

func TestAddBlobRefuses(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := live(s, "ag_1", "pr_1"); err != nil {
		t.Fatal(err)
	}
	if err := live(s, "ag_2", "pr_2"); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("ab", 32)
	if _, err := s.AddBlob(ctx, "ag_1", "pr_2", sha, 1); !errors.Is(err, ErrRunEnded) {
		t.Errorf("another agent's run: %v", err)
	}
	if _, err := s.AddBlob(ctx, "ag_1", "pr_9", sha, 1); !errors.Is(err, ErrRunEnded) {
		t.Errorf("no such run: %v", err)
	}
	for _, bad := range []string{strings.Repeat("AB", 32), strings.Repeat("ab", 31), strings.Repeat("ab", 31) + "zz", "",
		sha + "\x00x", strings.Repeat("ab", 31) + "\x00b" + "a"} { // length and GLOB stop at a NUL
		if _, err := s.AddBlob(ctx, "ag_1", "pr_1", bad, 1); err == nil {
			t.Errorf("name %q taken", bad)
		}
	}
	if _, err := s.AddBlob(ctx, "ag_1", "pr_1", sha, -1); err == nil {
		t.Error("negative size taken")
	}
	if err := s.EndPodRun(ctx, "pr_1", t0, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddBlob(ctx, "ag_1", "pr_1", sha, 1); !errors.Is(err, ErrRunEnded) {
		t.Errorf("ended run: %v", err)
	}
	var rows int
	s.db.QueryRow(`SELECT COUNT(*) FROM blobs`).Scan(&rows)
	if rows != 0 {
		t.Errorf("%d rows, want 0", rows)
	}
}

// A database made in UTF-16 takes the same names: the CHECK does not count
// bytes.
func TestAddBlobInAUTF16Database(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f.db")
	raw, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execByHand(raw, `PRAGMA encoding = 'UTF-16le'; CREATE TABLE x (y); DROP TABLE x`); err != nil {
		t.Fatal(err)
	}
	var enc string
	queryRowByHand(raw, `PRAGMA encoding`).Scan(&enc)
	raw.Close()
	if enc != "UTF-16le" {
		t.Fatalf("encoding %q", enc)
	}
	s := open(t, p)
	if err := live(s, "ag_1", "pr_1"); err != nil {
		t.Fatal(err)
	}
	if created, err := s.AddBlob(context.Background(), "ag_1", "pr_1", strings.Repeat("ab", 32), 1); err != nil || !created {
		t.Fatalf("%v %v", created, err)
	}
	if _, err := s.AddBlob(context.Background(), "ag_1", "pr_1", strings.Repeat("ab", 32)+"\x00x", 1); err == nil {
		t.Error("a NUL taken")
	}
}
