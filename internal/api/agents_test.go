package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/openapidoc"
	"github.com/popododo0720/factory/internal/store"
	wire "github.com/popododo0720/factory/proto/api"
)

var testRules = Rules{
	Harnesses: map[domain.HarnessName]bool{"pi": true},
	Limits:    domain.Limits{MaxDepth: 1, MaxChildren: 2, MaxRunningPods: 3, MaxAlwaysOnPods: 1},
}

const rootBody = `{"name":"lead","harness":"pi","model":"m1","instructions":"be brief","lifetime":{"type":"standing","pod":"on_demand"}}`

func spawnReq(t *testing.T, body string) domain.SpawnRequest {
	t.Helper()
	req, err := spawnRequestFrom([]byte(body))
	if err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return req
}

func reason(t *testing.T, err error) string {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != wire.ErrRefused {
		t.Fatalf("want refused, got %v", err)
	}
	return e.Reason
}

// The human creates a root: defaults filled in, a new id, and agent_created
// on the new agent with the agent as the records carry it.
func TestSpawnARoot(t *testing.T) {
	f := newFixture(t)
	_, _, by := f.first(t, "laptop")
	a, err := f.svc.Spawn(ctx, by, spawnReq(t, rootBody))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(a.ID), "ag_") || a.Parent != nil || a.Name != "lead" || a.Harness != "pi" || a.Model != "m1" ||
		a.Spawn != (domain.SpawnPolicy{Disposable: domain.Never, Standing: domain.Never}) || a.Grants.SecretRefs != nil || !a.CreatedAt.Equal(t0) {
		t.Errorf("agent %+v", a)
	}
	if got, err := f.svc.GetAgent(ctx, by, a.ID); err != nil || got.ID != a.ID || got.Name != "lead" {
		t.Errorf("get %+v, %v", got, err)
	}
	evs := f.records(t)
	last := evs[len(evs)-1]
	want := fmt.Sprintf(`{"by":{"type":"user","device":"%s"},"agent":{"id":"%s","name":"lead","harness":"pi","model":"m1","instructions":"be brief",`+
		`"lifetime":{"type":"standing","pod":"on_demand"},"grants":{"secret_refs":[]},"spawn":{"disposable":"no","standing":"no"}}}`, mustDevice(t, by), a.ID)
	if last.Type != domain.ServerAgentCreated || last.Agent != a.ID || !last.At.Equal(t0) || string(last.Payload) != want {
		t.Errorf("record %+v\n%s\nwant\n%s", last, last.Payload, want)
	}
}

func mustDevice(t *testing.T, by domain.Principal) domain.DeviceID {
	d, ok := by.Device()
	if !ok {
		t.Fatal("not a device")
	}
	return d
}

// A child takes its parent's harness, model, grants and spawn when it names
// none.
func TestSpawnAChild(t *testing.T) {
	f := newFixture(t)
	_, _, by := f.first(t, "laptop")
	lead, err := f.svc.Spawn(ctx, by, spawnReq(t, `{"name":"lead","harness":"pi","model":"m1","lifetime":{"type":"standing","pod":"always"},
		"grants":{"secret_refs":["gh"],"login_group":"claude"},"spawn":{"disposable":"yes","standing":"approval"}}`))
	if err != nil {
		t.Fatal(err)
	}
	f.clk.add(time.Second)
	sub, err := f.svc.Spawn(ctx, by, spawnReq(t, `{"parent":"`+string(lead.ID)+`","name":"sub","lifetime":{"type":"standing","pod":"on_demand"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if *sub.Parent != lead.ID || sub.Harness != "pi" || sub.Model != "m1" || sub.Grants.LoginGroup != "claude" ||
		len(sub.Grants.SecretRefs) != 1 || sub.Spawn != lead.Spawn {
		t.Errorf("child %+v", sub)
	}
	list, _, err := f.svc.ListAgents(ctx, by, store.AgentPage{Limit: 500})
	if err != nil || len(list) != 2 || list[0].ID != lead.ID || list[1].ID != sub.ID {
		t.Errorf("list %+v, %v", list, err)
	}
}

// Each rule's refusal is refused with its reason, and recorded as
// spawn_refused on the parent named (none for a root); no agent is made.
func TestSpawnRefusals(t *testing.T) {
	f := newFixture(t)
	_, _, by := f.first(t, "laptop")
	lead, err := f.svc.Spawn(ctx, by, spawnReq(t, `{"name":"lead","harness":"pi","model":"m1","lifetime":{"type":"standing","pod":"always"}}`))
	if err != nil {
		t.Fatal(err)
	}
	child := func(name, extra string) string {
		return `{"parent":"` + string(lead.ID) + `","name":"` + name + `","lifetime":{"type":"standing","pod":"on_demand"}` + extra + `}`
	}
	sub, err := f.svc.Spawn(ctx, by, spawnReq(t, child("sub", "")))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		body string
		why  domain.RefuseReason
		on   domain.AgentID
	}{
		{rootBody, domain.RefuseNameTaken, ""},
		{`{"name":"x","harness":"claude","model":"m","lifetime":{"type":"standing","pod":"on_demand"}}`, domain.RefuseUnknownHarness, ""},
		{`{"name":"x","harness":"pi","model":"m","lifetime":{"type":"standing","pod":"always"}}`, domain.RefuseAlwaysOnLimit, ""},
		{`{"parent":"ag_nope","name":"x","lifetime":{"type":"standing","pod":"on_demand"}}`, domain.RefuseParentGone, ""},
		{child("sub", ""), domain.RefuseNameTaken, lead.ID},
		{child("x", `,"spawn":{"disposable":"no","standing":"yes"}`), domain.RefuseSpawnExceeds, lead.ID},
		{`{"parent":"` + string(sub.ID) + `","name":"x","lifetime":{"type":"standing","pod":"on_demand"}}`, domain.RefuseDepthLimit, sub.ID},
	} {
		before := len(f.records(t))
		_, err := f.svc.Spawn(ctx, by, spawnReq(t, c.body))
		if err == nil {
			t.Fatalf("%s: created", c.body)
		}
		if got := reason(t, err); got != string(c.why) {
			t.Errorf("%s: reason %s, want %s", c.body, got, c.why)
			continue
		}
		evs := f.records(t)
		var p wire.SpawnRefusedPayload
		if len(evs) != before+1 || evs[len(evs)-1].Type != domain.ServerSpawnRefused || evs[len(evs)-1].Agent != c.on ||
			json.Unmarshal(evs[len(evs)-1].Payload, &p) != nil || p.Why != string(c.why) || p.By.Device == "" {
			t.Errorf("%s: records %+v", c.body, evs[before:])
		}
	}
	// children_limit: lead has sub; one more fills it.
	if _, err := f.svc.Spawn(ctx, by, spawnReq(t, child("sub2", ""))); err != nil {
		t.Fatal(err)
	}
	if got := reason(t, mustErr(f.svc.Spawn(ctx, by, spawnReq(t, child("sub3", ""))))); got != string(domain.RefuseChildrenLimit) {
		t.Errorf("children: %s", got)
	}
	if list, _, _ := f.svc.ListAgents(ctx, by, store.AgentPage{Limit: 500}); len(list) != 3 {
		t.Errorf("%d agents", len(list))
	}
}

func TestSpawnMultiTierIndependentGrantsAndHarnesses(t *testing.T) {
	f := newFixture(t)
	rules := Rules{
		Harnesses: map[domain.HarnessName]bool{"pi": true, "codex": true, "claude": true},
		Limits:    domain.Limits{MaxDepth: 3, MaxChildren: 4, MaxRunningPods: 5, MaxAlwaysOnPods: 2},
	}
	f.svc = New(f.st, rules, f.clk.now, nil)
	_, _, by := f.first(t, "laptop")

	l1, err := f.svc.Spawn(ctx, by, spawnReq(t, `{
		"name":"l1","harness":"claude","model":"opus",
		"lifetime":{"type":"standing","pod":"on_demand"},
		"grants":{"secret_refs":["gh"],"login_group":"claude-max"},
		"spawn":{"disposable":"no","standing":"no"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	l2, err := f.svc.Spawn(ctx, by, spawnReq(t, `{
		"parent":"`+string(l1.ID)+`","name":"l2","harness":"claude","model":"sonnet",
		"lifetime":{"type":"standing","pod":"on_demand"},
		"grants":{"secret_refs":["gh","mod-a"],"login_group":"claude-pro"},
		"spawn":{"disposable":"no","standing":"no"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	l3, err := f.svc.Spawn(ctx, by, spawnReq(t, `{
		"parent":"`+string(l2.ID)+`","name":"l3","harness":"codex","model":"astra",
		"lifetime":{"type":"standing","pod":"on_demand"},
		"grants":{"secret_refs":["ci"],"login_group":"chatgpt-plus"},
		"spawn":{"disposable":"yes","standing":"no"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	l4, err := f.svc.Spawn(ctx, by, spawnReq(t, `{
		"parent":"`+string(l3.ID)+`","name":"l4","harness":"pi","model":"qwen4-35b",
		"lifetime":{"type":"standing","pod":"always"},
		"grants":{"secret_refs":["p150a"]},
		"spawn":{"disposable":"no","standing":"no"}
	}`))
	if err != nil {
		t.Fatal(err)
	}

	if *l2.Parent != l1.ID || l2.Model != "sonnet" || l2.Grants.LoginGroup != "claude-pro" || !slices.Equal(l2.Grants.SecretRefs, []string{"gh", "mod-a"}) {
		t.Errorf("l2 mismatch: %+v", l2)
	}
	if *l3.Parent != l2.ID || l3.Harness != "codex" || l3.Model != "astra" || l3.Grants.LoginGroup != "chatgpt-plus" ||
		!slices.Equal(l3.Grants.SecretRefs, []string{"ci"}) || l3.Spawn != (domain.SpawnPolicy{Disposable: domain.Freely, Standing: domain.Never}) {
		t.Errorf("l3 mismatch: %+v", l3)
	}
	if *l4.Parent != l3.ID || l4.Harness != "pi" || l4.Model != "qwen4-35b" || l4.Grants.LoginGroup != "" ||
		!slices.Equal(l4.Grants.SecretRefs, []string{"p150a"}) || l4.Lifetime != (domain.Standing{Pod: domain.AlwaysOn}) {
		t.Errorf("l4 mismatch: %+v", l4)
	}
}

func mustErr(_ domain.Agent, err error) error { return err }

func TestOnlyTheHumanSpawns(t *testing.T) {
	f := newFixture(t)
	before := len(f.records(t))
	for _, by := range []domain.Principal{domain.SystemPrincipal(), {}} {
		if _, err := f.svc.Spawn(ctx, by, spawnReq(t, rootBody)); code(t, err) != wire.ErrForbidden {
			t.Errorf("%+v spawn: %v", by, err)
		}
		if _, _, err := f.svc.ListAgents(ctx, by, store.AgentPage{Limit: 500}); code(t, err) != wire.ErrForbidden {
			t.Errorf("%+v list: %v", by, err)
		}
		if _, err := f.svc.GetAgent(ctx, by, "ag_1"); code(t, err) != wire.ErrForbidden {
			t.Errorf("%+v get: %v", by, err)
		}
	}
	ag := domain.AgentPrincipal("ag_1")
	if _, err := f.svc.Spawn(ctx, ag, spawnReq(t, rootBody)); reason(t, err) != string(domain.RefuseNotYourSubtree) {
		t.Errorf("agent root spawn: %v", err)
	}
	if _, err := f.svc.GetAgent(ctx, ag, "ag_2"); code(t, err) != wire.ErrForbidden {
		t.Errorf("agent get non-descendant: %v", err)
	}
	if len(f.records(t)) != before {
		t.Error("a refused principal left a record")
	}
}

// Many Spawns at once of the same name make one agent.
func TestSameNameAtOnceMakesOne(t *testing.T) {
	f := newFixture(t)
	_, _, by := f.first(t, "laptop")
	var wg sync.WaitGroup
	var mu sync.Mutex
	made := 0
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.svc.Spawn(ctx, by, spawnReq(t, rootBody))
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				made++
			} else if r := reason(t, err); r != string(domain.RefuseNameTaken) {
				t.Error(r)
			}
		}()
	}
	wg.Wait()
	if list, _, _ := f.svc.ListAgents(ctx, by, store.AgentPage{Limit: 500}); made != 1 || len(list) != 1 {
		t.Errorf("%d made, %d listed", made, len(list))
	}
}

// What needs no World is checked while reading the request: invalid, naming
// the field and never its value.
func TestSpawnRequestShape(t *testing.T) {
	ok := map[string]func(domain.SpawnRequest) bool{
		rootBody: func(r domain.SpawnRequest) bool {
			return r.Parent == nil && r.Name == "lead" && r.Lifetime == domain.Standing{Pod: domain.OnDemand} && r.Grants == nil && r.Spawn == nil
		},
		`{"name":"le ad ü","harness":"pi","model":"m","lifetime":{"type":"standing","pod":"always"},"unknown":{"a":[1]}}`: func(r domain.SpawnRequest) bool {
			return r.Name == "le ad ü" && r.Instructions == ""
		},
		`{"parent":"ag_1","name":"x","lifetime":{"type":"standing","pod":"on_demand"}}`: func(r domain.SpawnRequest) bool {
			return *r.Parent == "ag_1" && r.Harness == "" && r.Model == ""
		},
		`{"parent":"ag_1","name":"x","harness":"pi","model":"m2","lifetime":{"type":"standing","pod":"on_demand"},
			"grants":{"secret_refs":[]},"spawn":{"disposable":"approval","standing":"no"}}`: func(r domain.SpawnRequest) bool {
			return r.Grants != nil && len(r.Grants.SecretRefs) == 0 && r.Spawn.Disposable == domain.WithApproval
		},
	}
	for body, check := range ok {
		r, err := spawnRequestFrom([]byte(body))
		if err != nil || !check(r) {
			t.Errorf("%s: %+v, %v", body, r, err)
		}
	}
	lt := `"lifetime":{"type":"standing","pod":"on_demand"}`
	for body, field := range map[string]string{
		`[]`:                      "body",
		`{"name":"a"} x`:          "body",
		`{"name":"a","name":"b"}`: "body",
		`{"harness":"pi","model":"m",` + lt + `}`:                                                                 "name",
		`{"name":"","harness":"pi","model":"m",` + lt + `}`:                                                       "name",
		`{"name":"  ","harness":"pi","model":"m",` + lt + `}`:                                                     "name",
		`{"name":" lead","harness":"pi","model":"m",` + lt + `}`:                                                  "name",
		`{"name":"lead\u00a0","harness":"pi","model":"m",` + lt + `}`:                                             "name",
		`{"name":"\ufefflead","harness":"pi","model":"m",` + lt + `}`:                                             "name",
		"{\"name\":\"a\xffb\",\"harness\":\"pi\",\"model\":\"m\"," + lt + `}`:                                     "body",
		`{"name":"a\ud800b","harness":"pi","model":"m",` + lt + `}`:                                               "body",
		`{"name":"a","harness":"pi","model":"m",` + lt + `,"x":{"k":1,"k":2}}`:                                    "body",
		`{"name":"a","harness":"pi","model":"m","lifetime":{"type":"standing","pod":"always","pod":"on_demand"}}`: "body",
		`{"name":"a\u0007b","harness":"pi","model":"m",` + lt + `}`:                                               "name",
		`{"name":"` + strings.Repeat("é", 65) + `","harness":"pi","model":"m",` + lt + `}`:                        "name",
		`{"name":null,"harness":"pi","model":"m",` + lt + `}`:                                                     "name",
		`{"name":"a","model":"m",` + lt + `}`:                                                                     "harness",
		`{"name":"a",` + lt + `}`:                                                                                 "harness",
		`{"name":"a","harness":"pi",` + lt + `}`:                                                                  "harness",
		`{"parent":"ag_1","name":"a","harness":"pi",` + lt + `}`:                                                  "harness",
		`{"parent":"ag_1","name":"a","harness":"","model":"",` + lt + `}`:                                         "harness",
		`{"parent":"ag_1","name":"a","harness":"pi","model":"",` + lt + `}`:                                       "model",
		`{"parent":"","name":"a","harness":"pi","model":"m",` + lt + `}`:                                          "parent",
		`{"parent":7,"name":"a","harness":"pi","model":"m",` + lt + `}`:                                           "parent",
		`{"name":"a","harness":"pi","model":"m","instructions":null,` + lt + `}`:                                  "instructions",
		`{"name":"a","harness":"pi","model":"m"}`:                                                                 "lifetime",
		`{"name":"a","harness":"pi","model":"m","lifetime":"standing"}`:                                           "lifetime",
		`{"name":"a","harness":"pi","model":"m","lifetime":{"type":"forever"}}`:                                   "lifetime.type",
		`{"name":"a","harness":"pi","model":"m","lifetime":{"type":"standing"}}`:                                  "lifetime.pod",
		`{"name":"a","harness":"pi","model":"m","lifetime":{"type":"standing","pod":"sometimes"}}`:                "lifetime.pod",
		`{"name":"a","harness":"pi","model":"m","lifetime":{"type":"one_task","task":"x"}}`:                       "lifetime",
		`{"name":"a","harness":"pi","model":"m",` + lt + `,"grants":{}}`:                                          "grants.secret_refs",
		`{"name":"a","harness":"pi","model":"m",` + lt + `,"grants":{"secret_refs":null}}`:                        "grants.secret_refs",
		`{"name":"a","harness":"pi","model":"m",` + lt + `,"grants":{"secret_refs":[1]}}`:                         "grants.secret_refs",
		`{"name":"a","harness":"pi","model":"m",` + lt + `,"grants":{"secret_refs":[""]}}`:                        "grants.secret_refs",
		`{"name":"a","harness":"pi","model":"m",` + lt + `,"grants":{"secret_refs":[],"login_group":1}}`:          "login_group",
		`{"name":"a","harness":"pi","model":"m",` + lt + `,"spawn":{"disposable":"yes"}}`:                         "spawn.standing",
		`{"name":"a","harness":"pi","model":"m",` + lt + `,"spawn":{"disposable":"maybe","standing":"no"}}`:       "spawn.disposable",
		`{"name":"a","harness":"pi","model":"m",` + lt + `,"spawn":null}`:                                         "spawn",
	} {
		_, err := spawnRequestFrom([]byte(body))
		var e *Error
		if !errors.As(err, &e) || e.Code != wire.ErrInvalid || !strings.HasPrefix(e.Message, field) {
			t.Errorf("%s: %v, want invalid on %s", body, err, field)
		}
	}
}

// Over HTTP: 201 with the agent, 409 with the reason, 400, 403 for a pod
// token, and the two reads.
func TestAgentsOverHTTP(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	first, _ := f.svc.NewLocalPairing(ctx)
	tok := c.pair(first.Code, "laptop").Token
	var a wire.Agent
	read(t, c.do("POST", "/api/v1/agents", rootBody, bearer(tok)...), http.StatusCreated, &a)
	if a.Name != "lead" || a.Lifetime.Pod != "on_demand" || a.Grants.SecretRefs == nil || a.Spawn.Standing != "no" || a.DeletedAt != nil {
		t.Errorf("created %+v", a)
	}
	e := failure(t, c.do("POST", "/api/v1/agents", rootBody, bearer(tok)...), http.StatusConflict, wire.ErrRefused)
	if e.Reason != "name_taken" || strings.Contains(e.Message, "lead") {
		t.Errorf("refusal %+v", e)
	}
	failure(t, c.do("POST", "/api/v1/agents", `{"name":"x"}`, bearer(tok)...), http.StatusBadRequest, wire.ErrInvalid)
	failure(t, c.do("POST", "/api/v1/agents", rootBody), http.StatusUnauthorized, wire.ErrUnauthenticated)

	var list wire.AgentList
	read(t, c.do("GET", "/api/v1/agents", "", bearer(tok)...), http.StatusOK, &list)
	if len(list.Agents) != 1 || list.Agents[0].ID != a.ID {
		t.Errorf("list %+v", list)
	}
	var one wire.Agent
	read(t, c.do("GET", "/api/v1/agents/"+a.ID, "", bearer(tok)...), http.StatusOK, &one)
	if one.ID != a.ID || !one.CreatedAt.Equal(a.CreatedAt) {
		t.Errorf("one %+v", one)
	}
	failure(t, c.do("GET", "/api/v1/agents/ag_nope", "", bearer(tok)...), http.StatusNotFound, wire.ErrNotFound)
	resp := c.do("DELETE", "/api/v1/agents", "", bearer(tok)...)
	if resp.Header.Get("Allow") != "GET, POST" {
		t.Errorf("Allow %q", resp.Header.Get("Allow"))
	}
	failure(t, resp, http.StatusMethodNotAllowed, wire.ErrInvalid)

	var other wire.Agent
	read(t, c.do("POST", "/api/v1/agents", strings.Replace(rootBody, "lead", "other", 1), bearer(tok)...), http.StatusCreated, &other)

	_, pod, err := f.svc.NewPodRun(ctx, domain.AgentID(a.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	eRoot := failure(t, c.do("POST", "/api/v1/agents", strings.Replace(rootBody, "lead", "third", 1), bearer(pod)...), http.StatusConflict, wire.ErrRefused)
	if eRoot.Reason != string(domain.RefuseNotYourSubtree) {
		t.Errorf("agent root spawn: %+v", eRoot)
	}
	var podList wire.AgentList
	read(t, c.do("GET", "/api/v1/agents", "", bearer(pod)...), http.StatusOK, &podList)
	if len(podList.Agents) != 1 || podList.Agents[0].ID != a.ID {
		t.Errorf("pod list %+v, want only %s", podList.Agents, a.ID)
	}
	read(t, c.do("GET", "/api/v1/agents/"+a.ID, "", bearer(pod)...), http.StatusOK, nil)
	failure(t, c.do("GET", "/api/v1/agents/"+other.ID, "", bearer(pod)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("GET", "/api/v1/agents/ag_nope", "", bearer(pod)...), http.StatusForbidden, wire.ErrForbidden)
	for _, body := range []string{``, `{}`, `nope`, strings.Repeat("x", maxBody+1)} {
		failure(t, c.do("POST", "/api/v1/agents", body, bearer(pod)...), http.StatusBadRequest, wire.ErrInvalid)
	}

	var spawner, spawnedChild wire.Agent
	spawnerBody := `{"name":"spawner","harness":"pi","model":"m1","lifetime":{"type":"standing","pod":"on_demand"},"spawn":{"disposable":"yes","standing":"yes"}}`
	read(t, c.do("POST", "/api/v1/agents", spawnerBody, bearer(tok)...), http.StatusCreated, &spawner)
	_, spawnerPod, err := f.svc.NewPodRun(ctx, domain.AgentID(spawner.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	read(t, c.do("POST", "/api/v1/agents", `{"parent":"`+spawner.ID+`","name":"kid","lifetime":{"type":"standing","pod":"on_demand"}}`, bearer(spawnerPod)...), http.StatusCreated, &spawnedChild)
	read(t, c.do("GET", "/api/v1/agents/"+spawnedChild.ID, "", bearer(spawnerPod)...), http.StatusOK, nil)
	read(t, c.do("PATCH", "/api/v1/agents/"+spawnedChild.ID, `{"model":"m4"}`, bearer(spawnerPod)...), http.StatusOK, nil)
	failure(t, c.do("PATCH", "/api/v1/agents/"+spawner.ID, `{"model":"m4"}`, bearer(spawnerPod)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("POST", "/api/v1/agents", `{"parent":"`+a.ID+`","name":"hijack","lifetime":{"type":"standing","pod":"on_demand"}}`, bearer(spawnerPod)...), http.StatusConflict, wire.ErrRefused)
}

// The name pattern in openapi.yaml (ECMAScript) and checkAgentName agree.
// The pattern uses only escapes Go reads the same once \uXXXX is \x{XXXX}.
func TestNamePatternIsTheServers(t *testing.T) {
	name, _ := openapidoc.At(openapidoc.Schema(t, openapidoc.Load(t), "SpawnRequest"), "properties", "name").(map[string]any)
	openapidoc.Only(t, "SpawnRequest.name", name, "type", "minLength", "maxLength", "pattern", "description")
	pattern, _ := name["pattern"].(string)
	if pattern == "" || name["minLength"] != 1 || name["maxLength"] != 64 {
		t.Fatalf("name %v: want a pattern, minLength 1, maxLength 64", name)
	}
	re := regexp.MustCompile(regexp.MustCompile(`\\u([0-9a-f]{4})`).ReplaceAllString(pattern, `\x{$1}`))
	names := []string{"lead", "a", "le ad", "ü", "日本", strings.Repeat("a", 64), "a\u2028b", "a\ufeffb", "a\u00a0b"}
	for _, r := range []rune{' ', '\t', '\n', '\v', '\f', '\r', 0x85, 0xa0, 0x1680, 0x2000, 0x200a, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff, 0x200b, 0x180e, 0, 0x1f, 0x7f, 0x9f} {
		c := string(r)
		names = append(names, c, c+"a", "a"+c, "a"+c+"b")
	}
	// Review #71 r3: a byte that is not UTF-8 is no name, whatever the count.
	if _, err := checkAgentName("twin\xff"); err == nil {
		t.Error("a name that is not UTF-8")
	}
	for _, n := range names {
		_, err := checkAgentName(n)
		if (err == nil) != (re.MatchString(n) && utf8.RuneCountInString(n) <= 64) {
			t.Errorf("%q: server ok %v, pattern %v", n, err == nil, re.MatchString(n))
		}
	}
}

func patch(t *testing.T, body string) AgentPatch {
	t.Helper()
	p, err := agentPatchFrom([]byte(body))
	if err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return p
}

// A change of the model, of the instructions, or of both: the agent after
// it, GET shows it, and agent_changed has only the fields that changed,
// before and after, and who changed them.
func TestUpdateAgent(t *testing.T) {
	f, by, a := lead(t)
	dev := mustDevice(t, by)
	for _, c := range []struct {
		body, model, instructions string
		changed                   wire.AgentChangedPayload
	}{
		{`{"model":"m2"}`, "m2", "be brief", wire.AgentChangedPayload{Model: &wire.Change{From: "m1", To: "m2"}}},
		{`{"instructions":"be long"}`, "m2", "be long", wire.AgentChangedPayload{Instructions: &wire.Change{From: "be brief", To: "be long"}}},
		{`{"model":"m3","instructions":""}`, "m3", "", wire.AgentChangedPayload{
			Model: &wire.Change{From: "m2", To: "m3"}, Instructions: &wire.Change{From: "be long", To: ""}}},
		{`{"model":"m4","instructions":""}`, "m4", "", wire.AgentChangedPayload{Model: &wire.Change{From: "m3", To: "m4"}}},
	} {
		f.clk.add(time.Second)
		got, err := f.svc.UpdateAgent(ctx, by, a.ID, patch(t, c.body))
		want := a
		want.Model, want.Instructions = c.model, c.instructions
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: %+v, %v; want %+v", c.body, got, err, want)
		}
		if read, err := f.svc.GetAgent(ctx, by, a.ID); err != nil || !reflect.DeepEqual(read, want) {
			t.Errorf("%s: GET %+v, %v", c.body, read, err)
		}
		evs := f.records(t)
		e := evs[len(evs)-1]
		c.changed.By = wire.Principal{Type: "user", Device: string(dev)}
		var p wire.AgentChangedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil || e.Type != wire.RecordAgentChanged || e.Agent != a.ID || e.Turn != "" ||
			!e.At.Equal(f.clk.now()) || !reflect.DeepEqual(p, c.changed) {
			t.Errorf("%s: record %+v %s, want %+v", c.body, e, e.Payload, c.changed)
		}
	}
}

// The same values again: the agent as it is, and nothing written, not even
// a commit (so nothing is woken).
func TestUpdateAgentToTheSameValues(t *testing.T) {
	f, by, a := lead(t)
	commits := 0
	f.st.AfterCommit(func() { commits++ })
	before := len(f.records(t))
	for _, body := range []string{`{"model":"m1"}`, `{"instructions":"be brief"}`, `{"model":"m1","instructions":"be brief"}`} {
		if got, err := f.svc.UpdateAgent(ctx, by, a.ID, patch(t, body)); err != nil || !reflect.DeepEqual(got, a) {
			t.Errorf("%s: %+v, %v", body, got, err)
		}
	}
	if len(f.records(t)) != before || commits != 0 {
		t.Errorf("%d records more, %d commits", len(f.records(t))-before, commits)
	}
}

// Who first: an agent or the system may not change an agent, and nothing is
// read; then no such agent, and a deleted one.
func TestUpdateAgentRefusals(t *testing.T) {
	f, by, a := lead(t)
	m := "m2"
	before := len(f.records(t))
	for _, p := range []domain.Principal{domain.AgentPrincipal(a.ID), domain.SystemPrincipal(), {}} {
		if _, err := f.svc.UpdateAgent(ctx, p, "ag_nope", AgentPatch{Model: &m}); code(t, err) != wire.ErrForbidden {
			t.Errorf("%+v: %v", p, err)
		}
	}
	if _, err := f.svc.UpdateAgent(ctx, by, "ag_nope", AgentPatch{Model: &m}); code(t, err) != wire.ErrNotFound {
		t.Errorf("no such agent: %v", err)
	}
	deleteAgent(t, f.path, a.ID)
	if _, err := f.svc.UpdateAgent(ctx, by, a.ID, AgentPatch{Model: &m}); reason(t, err) != "agent_deleted" {
		t.Errorf("deleted agent: %v", err)
	}
	if got, _ := f.svc.GetAgent(ctx, by, a.ID); got.Model != "m1" || len(f.records(t)) != before {
		t.Errorf("after the refusals: %+v, %d records more", got, len(f.records(t))-before)
	}
}

func TestAgentPatchShape(t *testing.T) {
	for body, want := range map[string][2]string{
		`{"model":"m"}`:                    {"m", "-"},
		`{"instructions":""}`:              {"-", ""},
		`{"model":"m","instructions":"i"}`: {"m", "i"},
	} {
		p := patch(t, body)
		got := [2]string{"-", "-"}
		if p.Model != nil {
			got[0] = *p.Model
		}
		if p.Instructions != nil {
			got[1] = *p.Instructions
		}
		if got != want {
			t.Errorf("%s: %v, want %v", body, got, want)
		}
	}
	for body, msg := range map[string]string{
		``:                                    "body",
		`[]`:                                  "body",
		`{}`:                                  "body",
		`{"model":""}`:                        "model",
		`{"model":null}`:                      "model",
		`{"model":1}`:                         "model",
		`{"instructions":null}`:               "instructions",
		`{"instructions":["x"]}`:              "instructions",
		`{"name":"x"}`:                        "name: cannot be changed",
		`{"model":"m","harness":"pi"}`:        "harness: cannot be changed",
		`{"model":"m","secret-value":"x"}`:    "body: a field this server does not know",
		`{"model":"m","model":"m"}`:           "body",
		`{"Model":"m"}`:                       "body: a field this server does not know",
		`{"model":"m","grants":{"secret":1}}`: "grants: cannot be changed",
	} {
		_, err := agentPatchFrom([]byte(body))
		var e *Error
		if !errors.As(err, &e) || e.Code != wire.ErrInvalid || !strings.HasPrefix(e.Message, msg) || strings.Contains(e.Message, "secret") {
			t.Errorf("%s: %v, want invalid %q…", body, err, msg)
		}
	}
}

// fixedAgentFields with model and instructions are the fields of wire.Agent.
func TestFixedAgentFieldsAreTheAgents(t *testing.T) {
	var want []string
	for f := range reflect.TypeOf(wire.Agent{}).Fields() {
		want = append(want, strings.Split(f.Tag.Get("json"), ",")[0])
	}
	got := append([]string{"model", "instructions"}, fixedAgentFields...)
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("fixedAgentFields and model, instructions: %v; wire.Agent: %v", got, want)
	}
}

func TestUpdateAgentOverHTTP(t *testing.T) {
	f := newFixture(t)
	c := f.serve(t)
	first, _ := f.svc.NewLocalPairing(ctx)
	tok := c.pair(first.Code, "laptop").Token
	var a wire.Agent
	read(t, c.do("POST", "/api/v1/agents", rootBody, bearer(tok)...), http.StatusCreated, &a)
	var got wire.Agent
	read(t, c.do("PATCH", "/api/v1/agents/"+a.ID, `{"model":"m2"}`, bearer(tok)...), http.StatusOK, &got)
	if got.ID != a.ID || got.Model != "m2" || got.Instructions != "be brief" || got.Name != "lead" {
		t.Errorf("patched %+v", got)
	}
	read(t, c.do("PATCH", "/api/v1/agents/"+a.ID, `{"model":"m2"}`, bearer(tok)...), http.StatusOK, &got)
	e := failure(t, c.do("PATCH", "/api/v1/agents/"+a.ID, `{"name":"x"}`, bearer(tok)...), http.StatusBadRequest, wire.ErrInvalid)
	if !strings.HasPrefix(e.Message, "name:") {
		t.Errorf("refusal of name: %+v", e)
	}
	for _, body := range []string{`{}`, `{"model":""}`, `{"model":null}`, `nope`, strings.Repeat("x", maxBody+1)} {
		failure(t, c.do("PATCH", "/api/v1/agents/"+a.ID, body, bearer(tok)...), http.StatusBadRequest, wire.ErrInvalid)
	}
	failure(t, c.do("PATCH", "/api/v1/agents/"+a.ID, `{"model":"m3"}`), http.StatusUnauthorized, wire.ErrUnauthenticated)
	failure(t, c.do("PATCH", "/api/v1/agents/ag_nope", `{"model":"m3"}`, bearer(tok)...), http.StatusNotFound, wire.ErrNotFound)
	resp := c.do("PUT", "/api/v1/agents/"+a.ID, `{"model":"m3"}`, bearer(tok)...)
	if resp.Header.Get("Allow") != "GET, PATCH" {
		t.Errorf("Allow %q", resp.Header.Get("Allow"))
	}
	failure(t, resp, http.StatusMethodNotAllowed, wire.ErrInvalid)

	_, pod, err := f.svc.NewPodRun(ctx, domain.AgentID(a.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	// Who may comes before what: any body from a pod token is forbidden.
	for _, body := range []string{`{"model":"m3"}`, `{}`, `{"name":"x"}`, `nope`} {
		failure(t, c.do("PATCH", "/api/v1/agents/"+a.ID, body, bearer(pod)...), http.StatusForbidden, wire.ErrForbidden)
	}
	deleteAgent(t, f.path, domain.AgentID(a.ID))
	e = failure(t, c.do("PATCH", "/api/v1/agents/"+a.ID, `{"model":"m3"}`, bearer(tok)...), http.StatusConflict, wire.ErrRefused)
	if e.Reason != "agent_deleted" {
		t.Errorf("deleted: %+v", e)
	}
	changed := 0
	for _, e := range f.records(t) {
		if e.Type == wire.RecordAgentChanged {
			changed++
		}
	}
	if changed != 1 {
		t.Errorf("%d agent_changed records, want 1", changed)
	}
}

// GET /agents a page at a time (Shared agent-update-cli 4-5): pages until
// end give every live agent once, in the unpaged order; a page is at most 1
// MiB however long the instructions; no parameter is the first page; name
// finds that name under every parent; a bad parameter is 400; a pod token
// is 403 whatever it asks.
func TestAgentListPagesOverHTTP(t *testing.T) { agentListPages(t, nil, false) }

// F5: the agent made last (twin) is made in the same second as the small
// ones, and agents of one second are in id order: about one time in a
// hundred its id is right after the one deleted below, and the page after
// that one starts with it. The service's randomness with this seed gives
// such ids every time.
func TestAgentListPagesTwinRightAfterTheDeleted(t *testing.T) {
	var seed [32]byte
	seed[0] = 37
	agentListPages(t, mrand.NewChaCha8(seed), true)
}

// agentListPages: rnd is the service's randomness (nil: crypto/rand), so a
// test can give it the ids it wants; twinNext says the ids put twin right
// after the agent it deletes, which the test checks first.
func agentListPages(t *testing.T, rnd io.Reader, twinNext bool) {
	f := newFixture(t)
	if rnd != nil {
		f.svc = New(f.st, testRules, f.clk.now, rnd)
	}
	c := f.serve(t)
	_, tok, by := f.first(t, "laptop")
	long := strings.Repeat(" ", 21000) // 63 KB in, 126 KB out: JSON writes it as
	spawn := func(body string) wire.Agent {
		var a wire.Agent
		read(t, c.do("POST", "/api/v1/agents", body, bearer(tok)...), http.StatusCreated, &a)
		return a
	}
	var roots []wire.Agent
	for i := range 12 {
		roots = append(roots, spawn(fmt.Sprintf(`{"name":"big%d","harness":"pi","model":"m1","instructions":"%s","lifetime":{"type":"standing","pod":"on_demand"}}`, i, long)))
	}
	for i := range 3 {
		spawn(fmt.Sprintf(`{"parent":%q,"name":"kid","lifetime":{"type":"standing","pod":"on_demand"}}`, roots[i].ID))
	}
	f.clk.add(time.Second)
	for i := range 101 {
		spawn(fmt.Sprintf(`{"name":"small%d","harness":"pi","model":"m1","lifetime":{"type":"standing","pod":"on_demand"}}`, i))
	}
	var want []string
	all, _, err := f.svc.ListAgents(ctx, by, store.AgentPage{Limit: 500})
	for _, a := range all {
		want = append(want, string(a.ID))
	}
	if err != nil || len(want) != 116 {
		t.Fatalf("%d agents, %v", len(want), err)
	}
	page := func(query string) (wire.AgentList, int) {
		t.Helper()
		resp := c.do("GET", "/api/v1/agents"+query, "", bearer(tok)...)
		b, _ := io.ReadAll(resp.Body)
		var l wire.AgentList
		if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &l) != nil {
			t.Fatalf("%s: %d %.200s", query, resp.StatusCode, b)
		}
		return l, len(b)
	}
	readAll := func(query string) (ids []string, pages int) {
		after := ""
		for ; ; pages++ {
			q := query
			if after != "" {
				q += "&after=" + after
			}
			l, size := page("?" + q)
			vs, _ := url.ParseQuery(query)
			if size > 1<<20 || pages > 200 || (!l.End && len(l.Agents) == 0) || l.After != after || l.Name != vs.Get("name") {
				t.Fatalf("%s: page %d of %d bytes, %d agents, after %q, end %v", q, pages, size, len(l.Agents), l.After, l.End)
			}
			for _, a := range l.Agents {
				ids = append(ids, a.ID)
			}
			if want := after; len(l.Agents) > 0 {
				want = l.Agents[len(l.Agents)-1].ID
				if l.Next != want {
					t.Fatalf("%s: next %q, want %q", q, l.Next, want)
				}
			}
			if l.End {
				return ids, pages + 1
			}
			after = l.Next
		}
	}
	for _, q := range []string{"", "limit=1", "limit=7", "limit=500"} {
		if got, pages := readAll(q); !slices.Equal(got, want) || (q == "limit=500" && pages < 2) {
			t.Errorf("%q: %d pages, %v", q, pages, got)
		}
	}
	// No parameter: the first page only, at most 1 MiB; after the long ones,
	// 100 by default.
	if l, size := page(""); l.End || size > 1<<20 || len(l.Agents) >= 12 {
		t.Errorf("first page: %d agents, %d bytes, end %v", len(l.Agents), size, l.End)
	}
	if l, _ := page("?after=" + want[14]); len(l.Agents) != 100 || l.End || l.Next != want[114] {
		t.Errorf("default limit: %d agents, next %q, end %v", len(l.Agents), l.Next, l.End)
	}
	if kids, pages := readAll("name=kid&limit=2"); len(kids) != 3 || pages != 2 {
		t.Errorf("name: %v in %d pages", kids, pages)
	}
	if l, _ := page("?name=nobody"); len(l.Agents) != 0 || !l.End || l.Next != "" {
		t.Errorf("no such name: %+v", l)
	}
	// A valid U+FFFD is a name like any other, and comes back as it is.
	fffd := spawn(`{"name":"twin�","harness":"pi","model":"m1","lifetime":{"type":"standing","pod":"on_demand"}}`)
	if l, _ := page("?name=twin%EF%BF%BD"); len(l.Agents) != 1 || l.Agents[0].ID != fffd.ID || l.Name != "twin�" {
		t.Errorf("U+FFFD: %+v", l)
	}
	if l, size := page("?name=a" + strings.Repeat("%E2%80%A8", 62) + "a"); len(l.Agents) != 0 || size > 1<<10 {
		t.Errorf("the longest name, escaped: %d bytes", size)
	}
	// A deleted agent's id goes on; it is in no page. What comes after it is
	// what came after it in the unpaged order before it was deleted: twin
	// too is there now, in the same second as want[20] and want[21], so
	// that is not want[21] when twin's id is between theirs (F5).
	var now []string
	all, _, err = f.svc.ListAgents(ctx, by, store.AgentPage{Limit: 500})
	for _, a := range all {
		now = append(now, string(a.ID))
	}
	i := slices.Index(now, want[20])
	if err != nil || i < 0 || i+1 >= len(now) {
		t.Fatalf("%v, want[20] at %d of %d", err, i, len(now))
	}
	if twinNext && now[i+1] != fffd.ID {
		t.Fatalf("the seed no longer puts twin right after want[20]: %v", now[i-1:i+3])
	}
	deleteAgent(t, f.path, domain.AgentID(want[20]))
	if l, _ := page("?limit=1&after=" + want[20]); len(l.Agents) != 1 || l.Agents[0].ID != now[i+1] {
		t.Errorf("after a deleted agent: %+v, want %s", l.Agents, now[i+1])
	}
	for _, q := range []string{"after=ag_nope", "after=", "after=" + want[0] + "&after=" + want[1], "limit=0", "limit=501", "limit=01", "limit=x", "name=", "name=a&name=b",
		"name=twin%FF", "name=" + strings.Repeat("a", 65), "name=a%00", "name=%20a"} { // review #71 r3: no name an agent may have
		failure(t, c.do("GET", "/api/v1/agents?"+q, "", bearer(tok)...), http.StatusBadRequest, wire.ErrInvalid)
	}
	_, pod, err := f.svc.NewPodRun(ctx, domain.AgentID(want[0]), "")
	if err != nil {
		t.Fatal(err)
	}
	var podPage wire.AgentList
	read(t, c.do("GET", "/api/v1/agents", "", bearer(pod)...), http.StatusOK, &podPage)
	for _, got := range podPage.Agents {
		if got.ID != want[0] && got.Parent == nil {
			t.Errorf("pod list leaked root agent %s", got.ID)
		}
	}
	failure(t, c.do("GET", "/api/v1/agents?limit=0", "", bearer(pod)...), http.StatusBadRequest, wire.ErrInvalid)
	for _, q := range []string{"?after=ag_nope", "?after=" + now[0]} {
		if now[0] == want[0] {
			continue
		}
		failure(t, c.do("GET", "/api/v1/agents"+q, "", bearer(pod)...), http.StatusForbidden, wire.ErrForbidden)
	}
}
