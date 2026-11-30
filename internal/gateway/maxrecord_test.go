package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/popododo0720/factory/internal/api"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/proto/adapter"
	wire "github.com/popododo0720/factory/proto/api"
)

// inflation is the most bytes of JSON the server writes for one byte of an
// adapter line: "<" is <.
const inflation = 6

// The largest record is a context_change: it holds the tool names of two
// context lines (store.contextChange). Two contexts of the same
// conversation, sent through the gateway, each with one tool whose name is
// all "<", give one that GET /records sends as at most inflation bytes per
// byte of the two lines; with two lines of adapter.MaxLineBytes that is
// within api.MaxRecordBytes. Raising MaxLineBytes, putting more of the lines
// into a record, or writing JSON larger breaks this (review #64 r2).
func TestTheLargestRecordFitsMaxRecordBytes(t *testing.T) {
	if inflation*2*adapter.MaxLineBytes > wire.MaxRecordBytes {
		t.Fatalf("two lines of %d bytes may take %d, over MaxRecordBytes %d", adapter.MaxLineBytes, inflation*2*adapter.MaxLineBytes, wire.MaxRecordBytes)
	}
	f := newFixture(t)
	r := f.connect(t)
	line := func(name string) json.RawMessage {
		return json.RawMessage(`{"type":"context","turn_id":"tu_1","model":"m","system_prompt":"","tools":[{"name":"` + name + strings.Repeat("<", 1<<20) + `"}]}`)
	}
	a, b := line("a"), line("b")
	r.send(msg(1, a))
	r.send(msg(2, b))
	if r.ack() != 1 || r.ack() != 2 {
		t.Fatal("not acked")
	}

	svc := api.New(f.st, api.Rules{Harnesses: map[domain.HarnessName]bool{"pi": true}}, nil, nil)
	hs := httptest.NewServer(api.NewHandler(svc, ""))
	t.Cleanup(hs.Close)
	pr, err := svc.NewLocalPairing(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var paired wire.Paired
	get(t, "POST", hs.URL+"/api/v1/pair", `{"code":"`+pr.Code+`","name":"laptop"}`, "", http.StatusCreated, &paired)
	var page struct{ Records []json.RawMessage }
	get(t, "GET", hs.URL+"/api/v1/records?types=context_change", "", paired.Token, http.StatusOK, &page)
	if len(page.Records) != 1 {
		t.Fatalf("%d context_change", len(page.Records))
	}
	var c wire.ContextChangePayload
	json.Unmarshal(page.Records[0], &struct {
		Payload *wire.ContextChangePayload `json:"payload"`
	}{&c})
	if len(c.ToolsAdded) != 1 || len(c.ToolsRemoved) != 1 {
		t.Fatalf("the context_change does not have both names: %d added, %d removed", len(c.ToolsAdded), len(c.ToolsRemoved))
	}
	n, most := len(page.Records[0]), inflation*(len(a)+len(b))
	if n > most {
		t.Errorf("a context_change of %d bytes from two lines of %d: over %d", n, len(a)+len(b), most)
	}
	t.Logf("%d bytes from two lines of %d: %.4f per byte", n, len(a)+len(b), float64(n)/float64(len(a)+len(b)))
}

func get(t *testing.T, method, url, body, token string, want int, out any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("%s %s: %s", method, url, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}
