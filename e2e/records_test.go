//go:build unix

package e2e

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	wire "github.com/popododo0720/factory/proto/api"
)

// pages reads GET /api/v1/records?<query> from the first record until end.
func (c *client) pages(query string) []wire.Record {
	c.w.t.Helper()
	var out []wire.Record
	var after int64
	for n := 0; ; n++ {
		var p wire.RecordPage
		if st := c.call("GET", fmt.Sprintf("/api/v1/records?%s&after=%d", query, after), nil, &p); st != http.StatusOK {
			c.w.t.Fatalf("records %s after %d: %d", query, after, st)
		}
		out = append(out, p.Records...)
		after = p.Next
		if p.End {
			return out
		}
		if n > 1000 {
			c.w.t.Fatalf("records %s: no end", query)
		}
	}
}

// E18: two turns, then GET /api/v1/records read to its end, a few records a
// page, is what Follow from the first record (Last-Event-ID: 0) sends over
// the same ids: the same records, each once, in order. agent= is that
// agent's share of them.
func TestE18RecordsReadToTheEnd(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead")
	w.runner(ag)
	for _, in := range []string{"one", "two"} {
		if d := a.waitDone(a.send(ag, in, "").ID); d.State.Outcome != "completed" {
			t.Fatalf("turn %s: %+v", in, d.State)
		}
	}
	got := a.pages("limit=7")
	if len(got) < 2*len(strings.Fields(oneTurn)) {
		t.Fatalf("records %s", types(got))
	}
	last := got[len(got)-1].ID
	f := a.open("/api/v1/follow", "0")
	defer f.close()
	var want []wire.Record
	for len(want) == 0 || want[len(want)-1].ID < last {
		want = append(want, f.next())
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("records %v\nfollow  %v", ids(got), ids(want))
	}
	var mine []wire.Record
	for _, r := range want {
		if r.Agent == ag {
			mine = append(mine, r)
		}
	}
	if agent := a.pages("agent=" + ag + "&limit=5"); len(mine) == len(want) || !reflect.DeepEqual(agent, mine) {
		t.Errorf("agent= %v, want %v of %v", ids(agent), ids(mine), ids(want))
	}
}
