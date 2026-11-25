package domain

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestPrincipalWire(t *testing.T) {
	for _, c := range []struct {
		p    Principal
		wire string
	}{
		{UserPrincipal("dv_01"), `{"type":"user","device":"dv_01"}`},
		{theHuman, `{"type":"user"}`},
		{AgentPrincipal("ag_12"), `{"type":"agent","agent":"ag_12"}`},
		{SystemPrincipal(), `{"type":"system"}`},
	} {
		b, err := json.Marshal(c.p)
		if err != nil || string(b) != c.wire {
			t.Errorf("marshal %#v = %s, %v; want %s", c.p, b, err, c.wire)
		}
		var back Principal
		if err := json.Unmarshal([]byte(c.wire), &back); err != nil || back != c.p {
			t.Errorf("unmarshal %s = %#v, %v", c.wire, back, err)
		}
	}
	if _, err := json.Marshal(Principal{}); err == nil {
		t.Error("the zero Principal marshalled")
	}
	for _, bad := range []string{`{"type":"agent"}`, `{"type":"root"}`, `{}`, `"user"`} {
		var p Principal
		if err := json.Unmarshal([]byte(bad), &p); err == nil {
			t.Errorf("accepted %s as %#v", bad, p)
		}
	}
}

func TestClosedTypesWire(t *testing.T) {
	type c struct {
		v    any
		wire string
	}
	lifetimes := []c{
		{Standing{AlwaysOn}, `{"type":"standing","pod":"always"}`},
		{OneTask{"fix"}, `{"type":"one_task","task":"fix"}`},
	}
	states := []c{
		{Queued{WaitCapacity}, `{"type":"queued","reason":"capacity"}`},
		{Running{t0}, `{"type":"running","started_at":"2026-11-25T09:00:00Z"}`},
		{Done{Failed, "x", "y", t0}, `{"type":"done","outcome":"failed","final_text":"x","error":"y","ended_at":"2026-11-25T09:00:00Z"}`},
	}
	logins := []c{
		{LoginReady{t0}, `{"type":"ready","valid_until":"2026-11-25T09:00:00Z"}`},
		{LoginNeedsHuman{"why"}, `{"type":"needs_human","why":"why"}`},
		{LoginCooling{t0}, `{"type":"cooling","until":"2026-11-25T09:00:00Z"}`},
	}
	check := func(cs []c, decode func([]byte) (any, error)) {
		for _, c := range cs {
			b, err := json.Marshal(c.v)
			if err != nil || string(b) != c.wire {
				t.Errorf("marshal %#v = %s, %v; want %s", c.v, b, err, c.wire)
			}
			back, err := decode([]byte(c.wire))
			if err != nil || !reflect.DeepEqual(back, c.v) {
				t.Errorf("decode %s = %#v, %v", c.wire, back, err)
			}
		}
		if _, err := decode([]byte(`{"type":"other"}`)); err == nil {
			t.Error("unknown type decoded")
		}
		if _, err := decode([]byte(`null`)); err == nil {
			t.Error("null decoded")
		}
	}
	check(lifetimes, func(b []byte) (any, error) { return DecodeLifetime(b) })
	check(states, func(b []byte) (any, error) { return DecodeTurnState(b) })
	check(logins, func(b []byte) (any, error) { return DecodeLoginState(b) })
}

// Payloads holding a closed type survive a round trip through JSON.
func TestPayloadRoundTrip(t *testing.T) {
	dv := UserPrincipal("dv_01")
	for _, c := range []struct {
		typ string
		v   any
	}{
		{ServerAgentCreated, AgentCreatedPayload{By: dv, Agent: AgentConfig{ID: "ag_1", Parent: idp("ag_0"), Name: "n",
			Harness: "pi", Model: "m", Lifetime: OneTask{"t"}, Grants: GrantsWire{SecretRefs: []string{"gh"}},
			Spawn: SpawnWire{Disposable: Freely, Standing: Never}}}},
		{ServerSpawnRequested, SpawnRequestedPayload{Approval: "ap_1", By: AgentPrincipal("ag_1"), ByTurn: "tu_1",
			Approver: theHuman, Request: RequestWire{Name: "n", Lifetime: Standing{OnDemand}}}},
		{ServerSpawnRefused, SpawnRefusedPayload{By: dv, Request: RequestWire{Name: "n", Lifetime: Standing{AlwaysOn}}, Why: RefuseAlwaysOnLimit}},
		{ServerTurnState, TurnStatePayload{State: Done{Completed, "ok", "", t0}}},
		{ServerLoginStateChange, LoginStatePayload{Login: "lg_1", Harness: "pi", Group: "g", State: LoginCooling{t0}, CauseTurn: (*TurnID)(nil)}},
		{ServerPodStopped, PodStoppedPayload{PodRun: "pr_1", Reason: "restarted", By: &dv}},
		{DerivedContextChange, ContextChange{ToolsAdded: []string{"web"}}},
	} {
		b, err := json.Marshal(c.v)
		if err != nil {
			t.Fatalf("%s: %v", c.typ, err)
		}
		src := SourceServer
		if c.typ == DerivedContextChange {
			src = SourceDerived
		}
		got, err := PayloadOf(Event{Source: src, Type: c.typ, Payload: b})
		if err != nil || !reflect.DeepEqual(got, c.v) {
			t.Errorf("%s: %s\n got %#v, %v\nwant %#v", c.typ, b, got, err, c.v)
		}
	}

	raw := json.RawMessage(`{"step":1}`)
	if got, err := PayloadOf(Event{Source: SourceAdapter, Type: "step_start", Payload: raw}); err != nil || !reflect.DeepEqual(got, raw) {
		t.Errorf("adapter payload: %#v, %v", got, err)
	}
	if _, err := PayloadOf(Event{Source: SourceServer, Type: "made_up", Payload: []byte(`{}`)}); err == nil {
		t.Error("unknown server type decoded")
	}
	if _, err := PayloadOf(Event{Source: SourceServer, Type: ServerTurnState, Payload: []byte(`{"state":{"type":"later"}}`)}); err == nil {
		t.Error("bad turn state decoded")
	}
}

// Every record type constant has a payload type in PayloadOf, so a new type
// cannot be added without one. The constants are read from the source.
func TestEveryRecordTypeHasAPayload(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "event.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 {
			return true
		}
		name := vs.Names[0].Name
		lit, ok := vs.Values[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		typ, _ := strconv.Unquote(lit.Value)
		var src EventSource
		switch {
		case strings.HasPrefix(name, "Server"):
			src = SourceServer
		case strings.HasPrefix(name, "Derived"):
			src = SourceDerived
		default:
			return true
		}
		found++
		if _, err := PayloadOf(Event{Source: src, Type: typ, Payload: []byte(`{}`)}); err != nil && strings.Contains(err.Error(), "no payload type") {
			t.Errorf("%s (%q) has no payload type in PayloadOf", name, typ)
		}
		return true
	})
	if found < 18 {
		t.Fatalf("found %d record types in event.go; the parser missed some", found)
	}
}

// Review 4-5 #11 and §10 stage 2: only adapter records are deduped, by
// (agent, pod run, seq); server and derived records never collide.
func TestReplayKey(t *testing.T) {
	a := Event{Agent: "a", PodRun: "pr_1", Seq: 7, Source: SourceAdapter}
	b := a
	b.Agent = "b"
	ka, _ := a.ReplayKey()
	kb, _ := b.ReplayKey()
	if ka == kb {
		t.Fatal("two agents' records share a replay key")
	}
	c := a
	c.PodRun = "pr_2"
	if kc, _ := c.ReplayKey(); kc == ka {
		t.Fatal("a restarted pod's records share a replay key with the old run")
	}
	for _, src := range []EventSource{SourceServer, SourceDerived} {
		e := a
		e.Source = src
		if _, ok := e.ReplayKey(); ok {
			t.Fatalf("%s record has a replay key", src)
		}
	}
}

func TestSessionTitle(t *testing.T) {
	long := strings.Repeat("가", 100)
	for in, want := range map[string]string{
		"fix the build\nthen push": "fix the build",
		"windows line\r\nnext":     "windows line",
		long:                       strings.Repeat("가", 80),
		"":                         "",
	} {
		if got := SessionTitle(in); got != want {
			t.Errorf("SessionTitle(%q) = %q", in, got)
		}
	}
}
