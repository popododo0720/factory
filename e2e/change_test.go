//go:build unix

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	wire "github.com/popododo0720/factory/proto/api"
)

// Changing an agent (PATCH /api/v1/agents/{id}) while its pod runs: E15 and
// E17 of Shared 2026-11-30-agent-update-cli.

// tap is a way to the runner port that keeps what the server sent.
type tap struct {
	addr string
	mu   sync.Mutex
	sent bytes.Buffer
}

func (w *world) tap() *tap {
	ln, addr := listen(w.t)
	p := &tap{addr: addr}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				u, err := net.DialTimeout("tcp", w.runnerPort, 5*time.Second)
				if err != nil {
					return
				}
				defer u.Close()
				done := make(chan struct{}, 2)
				go func() { io.Copy(u, c); done <- struct{}{} }()
				go func() { io.Copy(io.MultiWriter(c, lockw{p}), u); done <- struct{}{} }()
				<-done
			}()
		}
	}()
	return p
}

type lockw struct{ p *tap }

func (l lockw) Write(b []byte) (int, error) {
	l.p.mu.Lock()
	defer l.p.mu.Unlock()
	return l.p.sent.Write(b)
}

// turns lists, in order, "turn id/model" for every "turn" message sent.
func (p *tap) turns() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	b := p.sent.Bytes()
	for {
		i := bytes.Index(b, []byte(`{"type":"turn"`))
		if i < 0 {
			return out
		}
		var m struct {
			TurnID string `json:"turn_id"`
			Model  string `json:"model"`
		}
		if err := json.NewDecoder(bytes.NewReader(b[i:])).Decode(&m); err != nil {
			return append(out, "unreadable: "+err.Error())
		}
		out = append(out, m.TurnID+"/"+m.Model)
		b = b[i+1:]
	}
}

// patch changes the agent and returns it as the server answered.
func (c *client) patch(agent, body string) wire.Agent {
	c.w.t.Helper()
	var a wire.Agent
	if st := c.call("PATCH", "/api/v1/agents/"+agent, body, &a); st != http.StatusOK {
		c.w.t.Fatalf("PATCH %s: %d", body, st)
	}
	return a
}

// ctxLine is what a turn's adapter "context" record says it ran with.
type ctxLine struct {
	Model        string `json:"model"`
	SystemPrompt string `json:"system_prompt"`
}

func contextOf(t *testing.T, recs []wire.Record) (ctxLine, wire.Record) {
	t.Helper()
	r := find(recs, "context", 0)
	var c ctxLine
	if err := json.Unmarshal(r.Payload, &c); err != nil {
		t.Fatalf("context %s: %v", r.Payload, err)
	}
	return c, r
}

// adapterTypes is the adapter's part of a turn's records.
func adapterTypes(recs []wire.Record) string {
	var out []string
	for _, r := range recs {
		if r.Source == "adapter" {
			out = append(out, r.Type)
		}
	}
	return strings.Join(out, " ")
}

func (r *runner) alive(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
		t.Errorf("the runner exited (%d)", r.exit)
	default:
	}
	r.w.mu.Lock()
	defer r.w.mu.Unlock()
	if strings.Contains(r.w.log.String(), "server bug") {
		t.Error("the runner saw a server bug")
	}
}

// E15: a turn, a change of the model, a turn. The second turn runs with the
// new model and the new instructions, in the same runner process and pod
// run; agent_changed says what changed.
func TestE15ChangeBetweenTurns(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead") // m1, "be brief"
	r := w.runner(ag)
	t1 := a.send(ag, "one", "")
	recs1 := a.stream(t1.ID).all()
	if d := a.waitDone(t1.ID); d.State.Outcome != "completed" {
		t.Fatalf("turn 1: %+v", d.State)
	}
	if got := a.patch(ag, `{"model":"m2","instructions":"be long"}`); got.Model != "m2" || got.Instructions != "be long" {
		t.Errorf("PATCH answered %+v", got)
	}
	t2 := a.send(ag, "two", "")
	recs2 := a.stream(t2.ID).all()
	if d := a.waitDone(t2.ID); d.State.Outcome != "completed" {
		t.Fatalf("turn 2: %+v", d.State)
	}
	c1, r1 := contextOf(t, recs1)
	c2, r2 := contextOf(t, recs2)
	if c1.Model != "m1" || !strings.Contains(c1.SystemPrompt, "be brief") {
		t.Errorf("turn 1 context: %+v", c1)
	}
	if c2.Model != "m2" || !strings.Contains(c2.SystemPrompt, "be long") || strings.Contains(c2.SystemPrompt, "be brief") {
		t.Errorf("turn 2 context: %+v", c2)
	}
	if r1.PodRun == "" || r1.PodRun != r2.PodRun {
		t.Errorf("pod runs %q, %q: want one", r1.PodRun, r2.PodRun)
	}
	r.alive(t)
	f := a.follow(wire.RecordAgentChanged, "0")
	defer f.close()
	e := f.next()
	var p wire.AgentChangedPayload
	json.Unmarshal(e.Payload, &p)
	want := wire.AgentChangedPayload{By: p.By, Model: &wire.Change{From: "m1", To: "m2"}, Instructions: &wire.Change{From: "be brief", To: "be long"}}
	if e.Agent != ag || e.Turn != "" || e.Source != "server" || p.By.Type != "user" || p.By.Device == "" || !reflect.DeepEqual(p, want) {
		t.Errorf("agent_changed %+v %s", e, e.Payload)
	}
}

// E17: a change while a turn runs leaves that turn alone. The loop tells
// "turn T" again with the new model (seen on the wire), the runner ignores
// it (R1), and T ends completed with one context, the old model and one
// turn_end. The runner lives on.
func TestE17ChangeWhileATurnRuns(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead")
	p := w.tap()
	r := w.podRun(ag, "-step-wait", "5s") // two pauses: the turn lasts about 10 s
	r.setEnv("FACTORY_RUNNER_URL", "ws://"+p.addr)
	r.start()

	t1 := a.send(ag, "one", "")
	s := a.stream(t1.ID)
	recs := s.until("step_start")
	a.patch(ag, `{"model":"m2"}`)
	recs = append(recs, s.all()...)
	if d := a.waitDone(t1.ID); d.State.Outcome != "completed" {
		t.Fatalf("turn 1: %+v", d.State)
	}
	if got, want := adapterTypes(recs), "context step_start tool_start tool_end step_end step_start step_end turn_end"; got != want {
		t.Errorf("the adapter's records: %s\nwant                   %s", got, want)
	}
	if c, _ := contextOf(t, recs); c.Model != "m1" {
		t.Errorf("context: %+v", c)
	}
	if sent, want := p.turns(), []string{t1.ID + "/m1", t1.ID + "/m2"}; !reflect.DeepEqual(sent, want) {
		t.Errorf("turn messages sent during the turn: %v, want %v", sent, want)
	}
	r.alive(t)
}

// E16: a change of the instructions, then a turn in the same conversation.
// Follow has the agent_changed; the turn's stream has, right after its
// context, a context_change that says the system prompt changed, with the
// context's turn and time. Follow has it too. The first turn has none.
// context_from and context_to are the last context of turn 1 and this one,
// and each id reads back, by GET /records?after=<id-1>&limit=1, as a
// context (rationale 4-8, D2b).
func TestE16ContextChange(t *testing.T) {
	w := start(t)
	a := w.pair("laptop")
	ag := a.spawn("lead")
	w.runner(ag)
	t1 := a.send(ag, "one", "")
	recs1 := a.stream(t1.ID).all()
	a.waitDone(t1.ID)
	a.patch(ag, `{"instructions":"be long"}`)
	t2 := a.send(ag, "two", "") // the current conversation
	recs2 := a.stream(t2.ID).all()
	if d := a.waitDone(t2.ID); d.State.Outcome != "completed" {
		t.Fatalf("turn 2: %+v", d.State)
	}
	for _, r := range recs1 {
		if r.Type == wire.RecordContextChange {
			t.Errorf("the conversation's first turn has a context_change: %s", r.Payload)
		}
	}
	_, ctx := contextOf(t, recs2)
	i := slices.IndexFunc(recs2, func(r wire.Record) bool { return r.ID == ctx.ID })
	if i+1 >= len(recs2) || recs2[i+1].Type != wire.RecordContextChange {
		t.Fatalf("no context_change right after the context: %s", adapterTypes(recs2))
	}
	cc := recs2[i+1]
	var from int64 // turn 1's last context
	for _, r := range recs1 {
		if r.Source == "adapter" && r.Type == "context" {
			from = r.ID
		}
	}
	if cc.ID != ctx.ID+1 || cc.Source != "derived" || cc.Agent != ag || cc.Turn != t2.ID || !cc.At.Equal(ctx.At) ||
		string(cc.Payload) != fmt.Sprintf(`{"system_prompt_changed":true,"context_from":%d,"context_to":%d}`, from, ctx.ID) {
		t.Errorf("context_change %+v %s after context %d, from %d", cc, cc.Payload, ctx.ID, from)
	}
	for _, id := range []int64{from, ctx.ID} {
		var p wire.RecordPage
		if st := a.call("GET", fmt.Sprintf("/api/v1/records?after=%d&limit=1", id-1), nil, &p); st != http.StatusOK ||
			len(p.Records) != 1 || p.Records[0].ID != id || p.Records[0].Type != "context" {
			t.Errorf("record %d: %d %+v", id, st, p.Records)
		}
	}
	f := a.follow(wire.RecordAgentChanged+","+wire.RecordContextChange, "0")
	defer f.close()
	if e := f.next(); e.Type != wire.RecordAgentChanged || e.Agent != ag {
		t.Errorf("first followed: %+v", e)
	}
	if e := f.next(); e.ID != cc.ID || string(e.Payload) != string(cc.Payload) {
		t.Errorf("then: %+v %s, want the context_change %d", e, e.Payload, cc.ID)
	}
}
