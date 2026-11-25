package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/api"
	"github.com/popododo0720/factory/internal/store"
)

// `factoryd pair` prints a code that pairs the first device, once.
func TestPair(t *testing.T) {
	db := filepath.Join(t.TempDir(), "factory.db")
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"pair", "--db", db, "--public-url", "https://f.example"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	m := regexp.MustCompile(`(?m)^code:    (\S+)\nexpires: (\S+)\nlink:    https://f\.example/#pair=(\S+)\n$`).FindStringSubmatch(out.String())
	if m == nil || m[1] != m[3] {
		t.Fatalf("output %q", out.String())
	}
	if exp, err := time.Parse(time.RFC3339, m[2]); err != nil || time.Until(exp) < 9*time.Minute || time.Until(exp) > 10*time.Minute {
		t.Errorf("expires %s", m[2])
	}
	st, err := store.Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := api.New(st, nil, nil)
	if _, _, err := svc.Pair(context.Background(), m[1], "laptop"); err != nil {
		t.Fatalf("pair with the printed code: %v", err)
	}
	if _, _, err := svc.Pair(context.Background(), m[1], "phone"); err == nil {
		t.Error("the code worked twice")
	}
	out.Reset()
	run(context.Background(), []string{"pair", "--db", db}, &out, &errb)
	if strings.Contains(out.String(), "link") {
		t.Errorf("link without a public URL: %q", out.String())
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"nope"}, {"pair"}, {"serve", "--db", "x"}, {"pair", "--db", "x", "extra"}, {"pair", "--bogus"}} {
		if code := run(context.Background(), args, io.Discard, io.Discard); code != 2 {
			t.Errorf("%q: exit %d, want 2", args, code)
		}
	}
	if code := run(context.Background(), []string{"help"}, io.Discard, io.Discard); code != 0 {
		t.Errorf("help: exit %d", code)
	}
}

// serve answers the API on its address and stops cleanly when told to.
func TestServe(t *testing.T) {
	db := filepath.Join(t.TempDir(), "factory.db")
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan int)
	go func() {
		done <- run(ctx, []string{"serve", "--db", db, "--api-addr", "127.0.0.1:0"}, io.Discard, pw)
		pw.Close()
	}()
	line, err := bufio.NewReader(pr).ReadString('\n')
	go io.Copy(io.Discard, pr)
	addr, ok := strings.CutPrefix(strings.TrimSpace(line), "factoryd: api on ")
	if err != nil || !ok {
		t.Fatalf("first line %q, %v", line, err)
	}
	resp, err := http.Post("http://"+addr+"/api/v1/pair", "application/json", strings.NewReader(`{"code":"ZZZZ-ZZZZ","name":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), `"pairing_code_invalid"`) {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit %d", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not stop")
	}
}
