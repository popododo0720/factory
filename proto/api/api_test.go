package api

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 25, 8, 3, 11, 201000000, time.UTC)

// The JSON shapes the API promises (rationale 4-7, sketch/records.go).
func TestWireShapes(t *testing.T) {
	revoked := t0.Add(time.Hour)
	for _, tc := range []struct {
		v    any
		want string
	}{
		{Principal{Type: PrincipalUser, Device: "dv_01"}, `{"type":"user","device":"dv_01"}`},
		{Principal{Type: PrincipalUser}, `{"type":"user"}`},
		{Principal{Type: PrincipalAgent, Agent: "ag_12"}, `{"type":"agent","agent":"ag_12"}`},
		{Principal{Type: PrincipalSystem}, `{"type":"system"}`},
		{Device{ID: "dv_01", Name: "phone", CreatedAt: t0, LastSeen: t0},
			`{"id":"dv_01","name":"phone","created_at":"2026-11-25T08:03:11.201Z","last_seen":"2026-11-25T08:03:11.201Z"}`},
		{Device{ID: "dv_01", Name: "phone", CreatedAt: t0, LastSeen: t0, RevokedAt: &revoked},
			`{"id":"dv_01","name":"phone","created_at":"2026-11-25T08:03:11.201Z","last_seen":"2026-11-25T08:03:11.201Z","revoked_at":"2026-11-25T09:03:11.201Z"}`},
		{DevicePairedPayload{Device: "dv_02", Name: "phone"}, `{"device":"dv_02","name":"phone"}`},
		{DevicePairedPayload{Device: "dv_02", Name: "phone", By: &Principal{Type: PrincipalUser, Device: "dv_01"}},
			`{"device":"dv_02","name":"phone","by":{"type":"user","device":"dv_01"}}`},
		{DeviceRevokedPayload{Device: "dv_02", By: Principal{Type: PrincipalUser, Device: "dv_02"}},
			`{"device":"dv_02","by":{"type":"user","device":"dv_02"}}`},
		{ErrorResponse{Error{Code: ErrPairingLocked, Message: "too many wrong codes", RetryAfterS: 30}},
			`{"error":{"code":"pairing_locked","message":"too many wrong codes","retry_after_s":30}}`},
		{Agent{ID: "ag_1", Name: "lead", Harness: "pi", Model: "m1", Lifetime: Lifetime{Type: LifetimeStanding, Pod: PodAlways},
			Grants: Grants{SecretRefs: []string{}}, Spawn: SpawnPolicy{Disposable: "no", Standing: "no"}, CreatedAt: t0},
			`{"id":"ag_1","name":"lead","harness":"pi","model":"m1","instructions":"","lifetime":{"type":"standing","pod":"always"},` +
				`"grants":{"secret_refs":[]},"spawn":{"disposable":"no","standing":"no"},"created_at":"2026-11-25T08:03:11.201Z"}`},
		{SpawnRequest{Parent: new(string), Name: "sub", Lifetime: Lifetime{Type: LifetimeStanding, Pod: PodOnDemand}},
			`{"parent":"","name":"sub","instructions":"","lifetime":{"type":"standing","pod":"on_demand"}}`},
		{ErrorResponse{Error{Code: ErrRefused, Message: "no", Reason: "name_taken"}},
			`{"error":{"code":"refused","message":"no","reason":"name_taken"}}`},
		{TurnState{Type: TurnQueued, Reason: new("")}, `{"type":"queued","reason":""}`},
		{TurnState{Type: TurnRunning, StartedAt: &t0}, `{"type":"running","started_at":"2026-11-25T08:03:11.201Z"}`},
		{TurnState{Type: TurnDone, Outcome: "completed", FinalText: new(""), Error: new(""), EndedAt: &t0},
			`{"type":"done","outcome":"completed","final_text":"","error":"","ended_at":"2026-11-25T08:03:11.201Z"}`},
		{Turn{ID: "tu_1", Session: "se_1", Agent: "ag_1", From: Principal{Type: PrincipalUser, Device: "dv_1"}, Input: "hi",
			State: TurnState{Type: TurnQueued, Reason: new("capacity")}, CreatedAt: t0},
			`{"id":"tu_1","session":"se_1","agent":"ag_1","from":{"type":"user","device":"dv_1"},"input":"hi","state":{"type":"queued","reason":"capacity"},"created_at":"2026-11-25T08:03:11.201Z"}`},
		{SendRequest{Input: "hi"}, `{"input":"hi"}`},
		{ContextChangePayload{SystemPromptChanged: true}, `{"system_prompt_changed":true}`},
		{ContextChangePayload{ToolsAdded: []string{"a"}, ToolsRemoved: []string{"b"}, ModelFrom: "m1", ModelTo: "m2"},
			`{"system_prompt_changed":false,"tools_added":["a"],"tools_removed":["b"],"model_from":"m1","model_to":"m2"}`},
		{SendRequest{Session: &SessionRef{Type: SessionThis, ID: "se_1"}, Input: "hi", Key: "k1"}, `{"session":{"type":"this","id":"se_1"},"input":"hi","key":"k1"}`},
		{TurnInputPayload{From: Principal{Type: PrincipalUser, Device: "dv_1"}, Session: "se_1", Input: "hi"},
			`{"from":{"type":"user","device":"dv_1"},"session":"se_1","input":"hi"}`},
		{ErrorResponse{Error{Code: ErrRefused, Message: "no", Reason: "one_task_target"}},
			`{"error":{"code":"refused","message":"no","reason":"one_task_target"}}`},
	} {
		b, err := json.Marshal(tc.v)
		if err != nil || string(b) != tc.want {
			t.Errorf("%T: got %s %v, want %s", tc.v, b, err, tc.want)
			continue
		}
		// Round trip: the same JSON reads back into an equal value.
		back := reflect.New(reflect.TypeOf(tc.v))
		if err := json.Unmarshal(b, back.Interface()); err != nil || !reflect.DeepEqual(back.Elem().Interface(), tc.v) {
			t.Errorf("%T: %s reads back as %+v, %v", tc.v, b, back.Elem().Interface(), err)
		}
	}
}

// A client of an older version reads newer JSON: unknown fields are ignored.
func TestUnknownFieldsAreIgnored(t *testing.T) {
	var d Device
	if err := json.Unmarshal([]byte(`{"id":"dv_01","name":"phone","platform":"ios","created_at":"2026-11-25T08:03:11.201Z","last_seen":"2026-11-25T08:03:11.201Z"}`), &d); err != nil || d.ID != "dv_01" {
		t.Errorf("got %+v, %v", d, err)
	}
	var e ErrorResponse
	if err := json.Unmarshal([]byte(`{"error":{"code":"forbidden","message":"m","hint":"x"}}`), &e); err != nil || e.Error.Code != ErrForbidden {
		t.Errorf("got %+v, %v", e, err)
	}
}

// ErrorCodes returns exactly the ErrorCode constants of this package, once each,
// in a slice the caller owns.
func TestErrorCodesListsEveryConstant(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "api.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var consts []ErrorCode
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, s := range g.Specs {
			vs := s.(*ast.ValueSpec)
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "ErrorCode" {
				continue
			}
			v, _ := strconv.Unquote(vs.Values[0].(*ast.BasicLit).Value)
			consts = append(consts, ErrorCode(v))
		}
	}
	got := ErrorCodes()
	got[0] = "changed"
	if ErrorCodes()[0] == "changed" {
		t.Error("ErrorCodes returns a shared slice")
	}
	got = ErrorCodes()
	slices.Sort(got)
	slices.Sort(consts)
	if !slices.Equal(got, consts) || len(slices.Compact(slices.Clone(got))) != len(got) {
		t.Errorf("ErrorCodes %v, constants %v", got, consts)
	}
}
