package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/jsonin"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"
)

// Creating and reading agents (Shared 2026-11-26-spawn). The human only for
// now: an agent's own Spawn comes with approvals.

// maxAgentName is in characters, as a device name.
const maxAgentName = 64

// Rules is what the chart values own and DecideSpawn needs. cmd/factoryd
// reads it at start and passes it to New; nothing here changes it.
type Rules struct {
	Harnesses map[domain.HarnessName]bool // the registered ones
	Limits    domain.Limits               // valid (Limits.Validate) before it gets here
}

func (s *Service) Spawn(ctx context.Context, by domain.Principal, req domain.SpawnRequest) (domain.Agent, error) {
	_, caller, err := callerPrincipal(by)
	if err != nil {
		return domain.Agent{}, err
	}
	if caller != "" && (req.Parent == nil || *req.Parent != caller) {
		return domain.Agent{}, &Error{Code: wire.ErrRefused, Reason: string(domain.RefuseNotYourSubtree), Message: "an agent may only create agents under itself"}
	}
	rnd, err := s.randomText(10)
	if err != nil {
		return domain.Agent{}, err
	}
	id, now := domain.AgentID(wire.AgentIDPrefix+rnd), s.now()
	var on domain.AgentID
	if req.Parent != nil {
		on = *req.Parent
	}
	d, err := s.st.Spawn(ctx, now, on, func(w domain.World) (domain.SpawnDecision, json.RawMessage, error) {
		w.Registered, w.Limits = s.rules.Harnesses, s.rules.Limits
		switch d := domain.DecideSpawn(by, req, w).(type) {
		case domain.SpawnAllowed:
			d.Resolved.ID, d.Resolved.CreatedAt = id, now
			p, err := towire.JSON(wire.AgentCreatedPayload{By: towire.Principal(by), Agent: wireAgentConfig(d.Resolved)})
			return d, p, err
		case domain.SpawnRefused:
			p, err := towire.JSON(wire.SpawnRefusedPayload{By: towire.Principal(by), Request: wireSpawnRequest(req), Why: string(d.Why), Detail: d.Detail})
			return d, p, err
		case domain.SpawnNeedsApproval:
			return domain.SpawnRefused{Why: "approval_required", Detail: "approval is required to create this agent"}, nil, nil
		default:
			return d, nil, nil
		}
	})
	if err != nil {
		return domain.Agent{}, err
	}
	switch d := d.(type) {
	case domain.SpawnAllowed:
		return d.Resolved, nil
	case domain.SpawnRefused:
		return domain.Agent{}, &Error{Code: wire.ErrRefused, Reason: string(d.Why), Message: "the creation rules refused it: " + string(d.Why)}
	}
	return domain.Agent{}, fmt.Errorf("api: unexpected spawn decision %T", d)
}

func (s *Service) ListAgents(ctx context.Context, by domain.Principal, p store.AgentPage) ([]domain.Agent, bool, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return nil, false, err
	}
	if !isUser {
		if p.After != "" {
			tree, err := s.st.AgentAncestry(ctx, p.After, caller)
			if err != nil {
				return nil, false, err
			}
			if p.After != caller && !tree.IsDescendant(p.After, caller) {
				return nil, false, refuse(wire.ErrForbidden, "this caller may not list from that agent")
			}
		}
		p.SubtreeOf = caller
	}
	as, end, err := s.st.Agents(ctx, p)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, invalid("after: no such agent")
	}
	return as, end, err
}

func (s *Service) GetAgent(ctx context.Context, by domain.Principal, id domain.AgentID) (domain.Agent, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return domain.Agent{}, err
	}
	if !isUser {
		tree, err := s.st.AgentAncestry(ctx, id, caller)
		if err != nil {
			return domain.Agent{}, err
		}
		if id != caller && !tree.IsDescendant(id, caller) {
			return domain.Agent{}, refuse(wire.ErrForbidden, "this caller may not read the agent")
		}
	}
	a, err := s.st.Agent(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return domain.Agent{}, refuse(wire.ErrNotFound, "no such agent")
	}
	return a, err
}

// AgentPatch is a change of an agent: nil = leave as it is.
type AgentPatch struct {
	Model, Instructions *string
}

func (s *Service) UpdateAgent(ctx context.Context, by domain.Principal, id domain.AgentID, p AgentPatch) (domain.Agent, error) {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return domain.Agent{}, err
	}
	var tree domain.Tree
	if !isUser {
		if tree, err = s.st.AgentAncestry(ctx, id, caller); err != nil {
			return domain.Agent{}, err
		}
		if !tree.IsDescendant(id, caller) {
			return domain.Agent{}, refuse(wire.ErrForbidden, "this caller may not change the agent")
		}
	}
	a, err := s.st.UpdateAgent(ctx, s.now(), id, func(a domain.Agent) (string, string, json.RawMessage, error) {
		if tree == nil {
			tree = domain.NewTree(map[domain.AgentID]domain.Agent{a.ID: a})
		}
		switch {
		case a.DeletedAt != nil:
			return "", "", nil, &Error{Code: wire.ErrRefused, Reason: "agent_deleted", Message: "the agent is deleted"}
		case !domain.CanAct(by, a, domain.ActManage, tree):
			return "", "", nil, refuse(wire.ErrForbidden, "this caller may not change the agent")
		}
		c := wire.AgentChangedPayload{By: towire.Principal(by)}
		model, instructions := a.Model, a.Instructions
		if p.Model != nil && *p.Model != model {
			c.Model, model = &wire.Change{From: model, To: *p.Model}, *p.Model
		}
		if p.Instructions != nil && *p.Instructions != instructions {
			c.Instructions, instructions = &wire.Change{From: instructions, To: *p.Instructions}, *p.Instructions
		}
		if c.Model == nil && c.Instructions == nil {
			return model, instructions, nil, nil
		}
		payload, err := towire.JSON(c)
		return model, instructions, payload, err
	})
	if errors.Is(err, store.ErrNotFound) {
		return domain.Agent{}, refuse(wire.ErrNotFound, "no such agent")
	}
	return a, err
}

func isHuman(by domain.Principal) bool {
	dev, ok := by.Device()
	return by.IsUser() && ok && dev != ""
}

func callerPrincipal(by domain.Principal) (isUser bool, agent domain.AgentID, err error) {
	if isHuman(by) {
		return true, "", nil
	}
	if ag, ok := by.Agent(); ok && ag != "" {
		return false, ag, nil
	}
	return false, "", refuse(wire.ErrForbidden, "caller principal is not permitted")
}

func (s *Service) checkDescendant(ctx context.Context, by domain.Principal, target domain.AgentID) error {
	isUser, caller, err := callerPrincipal(by)
	if err != nil {
		return err
	}
	if isUser {
		return nil
	}
	tree, err := s.st.AgentAncestry(ctx, target, caller)
	if err != nil {
		return err
	}
	if !tree.IsDescendant(target, caller) {
		return refuse(wire.ErrForbidden, "caller may only act on a descendant agent")
	}
	return nil
}

// ---- The request on the wire -----------------------------------------------------

// spawnRequestFrom reads the body of POST /api/v1/agents and checks what
// needs no World (the list in DecideSpawn's comment): a name; a lifetime of
// a known kind (standing only, yet); permissions no, approval or yes; a root
// names its harness and its model; a child names both or neither. Anything
// else is ErrInvalid, with the field's name and never its value. Unknown
// fields are ignored.
func spawnRequestFrom(body []byte) (domain.SpawnRequest, error) {
	var req domain.SpawnRequest
	f, err := jsonin.Object(body)
	if err != nil {
		return req, invalid("body: want one JSON object: " + err.Error())
	}
	if raw, ok := f["parent"]; ok {
		p, err := str(raw, "parent")
		if err != nil {
			return req, err
		}
		if p == "" {
			return req, invalid("parent: want an agent id, or leave it out for a root")
		}
		id := domain.AgentID(p)
		req.Parent = &id
	}
	name, err := str(f["name"], "name")
	if err != nil {
		return req, err
	}
	if req.Name, err = checkAgentName(name); err != nil {
		return req, err
	}
	harness, err := optName(f, "harness")
	if err != nil {
		return req, err
	}
	req.Harness = domain.HarnessName(harness)
	if req.Model, err = optName(f, "model"); err != nil {
		return req, err
	}
	switch {
	case req.Parent == nil && (harness == "" || req.Model == ""):
		return req, invalid("harness, model: a root names both")
	case (harness == "") != (req.Model == ""):
		return req, invalid("harness, model: name both, or neither to run the parent's")
	}
	if req.Instructions, err = optStr(f, "instructions"); err != nil {
		return req, err
	}
	if req.Lifetime, err = lifetimeFrom(f["lifetime"]); err != nil {
		return req, err
	}
	if raw, ok := f["grants"]; ok {
		g, err := grantsFrom(raw)
		if err != nil {
			return req, err
		}
		req.Grants = &g
	}
	if raw, ok := f["spawn"]; ok {
		p, err := spawnPolicyFrom(raw)
		if err != nil {
			return req, err
		}
		req.Spawn = &p
	}
	return req, nil
}

// agentPatchFrom reads the body of PATCH /api/v1/agents/{id}
// (wire.AgentPatch): one JSON object whose fields are all known (model,
// instructions), each a string, model not empty, at least one of them.
// Anything else is ErrInvalid, naming the field and never its value. Unlike
// the other bodies, an unknown field is refused: in a patch it is an order
// this server cannot carry out.
func agentPatchFrom(body []byte) (AgentPatch, error) {
	var p AgentPatch
	f, err := jsonin.Object(body)
	if err != nil {
		return p, invalid("body: want one JSON object: " + err.Error())
	}
	for _, name := range slices.Sorted(maps.Keys(f)) {
		switch {
		case name == "model" || name == "instructions":
		case slices.Contains(fixedAgentFields, name): // a name of ours, so naming it echoes nothing
			return p, invalid(name + ": cannot be changed; send model or instructions")
		default:
			return p, invalid("body: a field this server does not know; send model or instructions")
		}
	}
	if len(f) == 0 {
		return p, invalid("body: name model or instructions, or both")
	}
	if _, ok := f["model"]; ok {
		m, err := optName(f, "model")
		if err != nil {
			return p, err
		}
		p.Model = &m
	}
	if raw, ok := f["instructions"]; ok {
		i, err := str(raw, "instructions")
		if err != nil {
			return p, err
		}
		p.Instructions = &i
	}
	return p, nil
}

// fixedAgentFields are the other fields of wire.Agent: a patch that names
// one is refused by that name.
var fixedAgentFields = []string{"id", "parent", "name", "harness", "lifetime", "grants", "spawn", "created_at", "deleted_at"}

func lifetimeFrom(raw json.RawMessage) (domain.Lifetime, error) {
	f, err := jsonin.Object(raw)
	if err != nil {
		return nil, invalid("lifetime: want an object")
	}
	typ, err := str(f["type"], "lifetime.type")
	if err != nil {
		return nil, err
	}
	switch typ {
	case wire.LifetimeStanding:
		pod, err := str(f["pod"], "lifetime.pod")
		if err != nil {
			return nil, err
		}
		if pod != wire.PodAlways && pod != wire.PodOnDemand {
			return nil, invalid(`lifetime.pod: want "always" or "on_demand"`)
		}
		return domain.Standing{Pod: domain.PodMode(pod)}, nil
	case wire.LifetimeOneTask:
		return nil, invalid("lifetime: one_task agents are not available yet")
	}
	return nil, invalid(`lifetime.type: want "standing"`)
}

func grantsFrom(raw json.RawMessage) (domain.Grants, error) {
	var g domain.Grants
	f, err := jsonin.Object(raw)
	if err != nil {
		return g, invalid("grants: want an object")
	}
	refs, ok := f["secret_refs"]
	var list []json.RawMessage
	if !ok || len(refs) == 0 || refs[0] != '[' || json.Unmarshal(refs, &list) != nil {
		return g, invalid("grants.secret_refs: want an array of names")
	}
	for _, r := range list {
		s, err := str(r, "grants.secret_refs")
		if err != nil || s == "" {
			return g, invalid("grants.secret_refs: want an array of names")
		}
		g.SecretRefs = append(g.SecretRefs, s)
	}
	if g.LoginGroup, err = optStr(f, "login_group"); err != nil {
		return g, err
	}
	return g, nil
}

func spawnPolicyFrom(raw json.RawMessage) (domain.SpawnPolicy, error) {
	var p domain.SpawnPolicy
	f, err := jsonin.Object(raw)
	if err != nil {
		return p, invalid("spawn: want an object")
	}
	for _, c := range []struct {
		name string
		to   *domain.Permission
	}{{"disposable", &p.Disposable}, {"standing", &p.Standing}} {
		v, err := str(f[c.name], "spawn."+c.name)
		if err != nil {
			return p, err
		}
		switch perm := domain.Permission(v); perm {
		case domain.Never, domain.WithApproval, domain.Freely:
			*c.to = perm
		default:
			return p, invalid("spawn." + c.name + `: want "no", "approval" or "yes"`)
		}
	}
	return p, nil
}

// str reads a JSON string, not null; a missing field (nil) is invalid.
func str(raw json.RawMessage, name string) (string, error) {
	var v string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &v) != nil {
		return "", invalid(name + ": want a string")
	}
	return v, nil
}

// optStr: "" when the field is left out; a string when it is there.
func optStr(f map[string]json.RawMessage, name string) (string, error) {
	raw, ok := f[name]
	if !ok {
		return "", nil
	}
	return str(raw, name)
}

// optName: "" when left out; when there, a string that is not empty.
func optName(f map[string]json.RawMessage, name string) (string, error) {
	v, err := optStr(f, name)
	if _, there := f[name]; err == nil && there && v == "" {
		return "", invalid(name + ": not empty; leave it out instead")
	}
	return v, err
}

func invalid(msg string) error { return refuse(wire.ErrInvalid, msg) }

// checkAgentName is the one rule of an agent's name, for a name to store
// (POST /agents) and a name to look for (GET /agents?name=): valid UTF-8,
// 1 to 64 characters, no control characters, and no space at either end
// (refused, not trimmed, so the name stored is the name sent and the
// openapi pattern says the same). UTF-8 first: a bad byte counts as one
// character and JSON writes it back as U+FFFD, another name (review #71 r3).
func checkAgentName(name string) (string, error) {
	if !utf8.ValidString(name) {
		return "", invalid("name: not UTF-8")
	}
	n := utf8.RuneCountInString(name)
	r0, _ := utf8.DecodeRuneInString(name)
	r1, _ := utf8.DecodeLastRuneInString(name)
	if n == 0 || n > maxAgentName || strings.ContainsFunc(name, unicode.IsControl) || edgeSpace(r0) || edgeSpace(r1) {
		return "", invalid(fmt.Sprintf("name: 1 to %d characters, no control characters, no space at either end", maxAgentName))
	}
	return name, nil
}

// edgeSpace is the white space of the openapi pattern (ECMAScript \s) that is
// not a control character: unicode.IsSpace and U+FEFF.
func edgeSpace(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' }

// ---- domain -> wire --------------------------------------------------------------

func wireAgent(a domain.Agent) wire.Agent {
	c := wireAgentConfig(a)
	return wire.Agent{ID: c.ID, Parent: c.Parent, Name: c.Name, Harness: c.Harness, Model: c.Model, Instructions: c.Instructions,
		Lifetime: c.Lifetime, Grants: c.Grants, Spawn: c.Spawn, CreatedAt: a.CreatedAt, DeletedAt: a.DeletedAt}
}

func wireAgentConfig(a domain.Agent) wire.AgentConfig {
	c := wire.AgentConfig{ID: string(a.ID), Name: a.Name, Harness: string(a.Harness), Model: a.Model, Instructions: a.Instructions,
		Lifetime: wireLifetime(a.Lifetime), Grants: wireGrants(a.Grants), Spawn: wireSpawnPolicy(a.Spawn)}
	if a.Parent != nil {
		p := string(*a.Parent)
		c.Parent = &p
	}
	return c
}

func wireSpawnRequest(r domain.SpawnRequest) wire.SpawnRequest {
	w := wire.SpawnRequest{Name: r.Name, Harness: string(r.Harness), Model: r.Model, Instructions: r.Instructions, Lifetime: wireLifetime(r.Lifetime)}
	if r.Parent != nil {
		p := string(*r.Parent)
		w.Parent = &p
	}
	if r.Grants != nil {
		g := wireGrants(*r.Grants)
		w.Grants = &g
	}
	if r.Spawn != nil {
		p := wireSpawnPolicy(*r.Spawn)
		w.Spawn = &p
	}
	return w
}

func wireLifetime(l domain.Lifetime) wire.Lifetime {
	switch l := l.(type) {
	case domain.Standing:
		return wire.Lifetime{Type: wire.LifetimeStanding, Pod: string(l.Pod)}
	case domain.OneTask:
		return wire.Lifetime{Type: wire.LifetimeOneTask, Task: l.Task}
	}
	return wire.Lifetime{}
}

func wireGrants(g domain.Grants) wire.Grants {
	return wire.Grants{SecretRefs: append([]string{}, g.SecretRefs...), LoginGroup: g.LoginGroup}
}

func wireSpawnPolicy(p domain.SpawnPolicy) wire.SpawnPolicy {
	return wire.SpawnPolicy{Disposable: string(p.Disposable), Standing: string(p.Standing)}
}
