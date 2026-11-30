package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
)

// decideWith runs the real rules, as internal/api does, with these limits.
func decideWith(by domain.Principal, req domain.SpawnRequest, id domain.AgentID, lim domain.Limits) func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
	return func(w domain.World) (domain.SpawnDecision, json.RawMessage, error) {
		w.Registered, w.Limits = map[domain.HarnessName]bool{"pi": true}, lim
		switch d := domain.DecideSpawn(by, req, w).(type) {
		case domain.SpawnAllowed:
			d.Resolved.ID, d.Resolved.CreatedAt = id, t0
			return d, created, nil
		case domain.SpawnRefused:
			return d, json.RawMessage(`{"why":"` + string(d.Why) + `"}`), nil
		default:
			return d, nil, nil
		}
	}
}

var (
	human = domain.UserPrincipal("dv_1")
	lim   = domain.Limits{MaxDepth: 3, MaxChildren: 8, MaxRunningPods: 6, MaxAlwaysOnPods: 3}
)

func rootReq(name string) domain.SpawnRequest {
	return domain.SpawnRequest{Name: name, Harness: "pi", Model: "m1", Lifetime: domain.Standing{Pod: domain.OnDemand}}
}

// decide sees the live agents by id, parent and name, the agent `on` in
// full (deleted too), the tree and the always-on count; Registered and
// Limits are left to it.
func TestSpawnShowsTheWorld(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created) // always on
	gone := agent("ag_2")
	gone.Name = "gone"
	createAgent(s, gone, created) // always on, deleted below
	sub := agent("ag_3")
	sub.Name, sub.Parent, sub.Lifetime = "sub", new(domain.AgentID), domain.Standing{Pod: domain.OnDemand}
	*sub.Parent = "ag_1"
	createAgent(s, sub, created)
	if _, err := s.db.Exec(`UPDATE agents SET deleted_at = 1 WHERE id = 'ag_2'`); err != nil {
		t.Fatal(err)
	}
	look := func(on domain.AgentID) domain.World {
		var seen domain.World
		s.Spawn(ctx, t0, on, func(w domain.World) (domain.SpawnDecision, json.RawMessage, error) {
			seen = w
			return nil, nil, errors.New("stop")
		})
		return seen
	}
	w := look("")
	if len(w.Agents) != 2 || w.Agents["ag_3"].Name != "sub" || *w.Agents["ag_3"].Parent != "ag_1" || w.Agents["ag_1"].Instructions != "" ||
		w.AlwaysOnPods != 1 || w.Tree.Depth("ag_3") != 1 || len(w.Tree.Children("ag_1")) != 1 || w.Registered != nil || w.Limits != (domain.Limits{}) {
		t.Errorf("world %+v", w)
	}
	if w := look("ag_1"); !reflect.DeepEqual(w.Agents["ag_1"], agent("ag_1")) {
		t.Errorf("on in full: %+v", w.Agents["ag_1"])
	}
	if w := look("ag_2"); len(w.Agents) != 3 || w.Agents["ag_2"].DeletedAt == nil || w.Agents["ag_2"].Instructions != "be brief" {
		t.Errorf("a deleted on: %+v", w.Agents)
	}
	if w := look("ag_nope"); len(w.Agents) != 2 {
		t.Errorf("an unknown on: %+v", w.Agents)
	}
}

// Deleted ancestors still count for depth: root -> deleted mid -> deleted
// mid2 -> live parent, and maxDepth 3 refuses a child of that parent.
func TestDeletedAncestorCountsForDepth(t *testing.T) {
	s := newStore(t)
	var parent *domain.AgentID
	for _, id := range []domain.AgentID{"ag_root", "ag_mid", "ag_mid2", "ag_p"} {
		a := agent(id)
		a.Name, a.Parent, a.Lifetime = string(id), parent, domain.Standing{Pod: domain.OnDemand}
		if err := createAgent(s, a, created); err != nil {
			t.Fatal(err)
		}
		parent = &a.ID
	}
	if _, err := s.db.Exec(`UPDATE agents SET deleted_at = 1 WHERE id IN ('ag_mid', 'ag_mid2')`); err != nil {
		t.Fatal(err)
	}
	l := lim
	l.MaxDepth = 3
	p := domain.AgentID("ag_p")
	req := domain.SpawnRequest{Parent: &p, Name: "x", Lifetime: domain.Standing{Pod: domain.OnDemand}}
	d, err := s.Spawn(ctx, t0, p, decideWith(human, req, "ag_x", l))
	if r, ok := d.(domain.SpawnRefused); err != nil || !ok || r.Why != domain.RefuseDepthLimit {
		t.Errorf("%#v, %v", d, err)
	}
	// The deleted mid is in the world, marked deleted, and is no live name.
	var seen domain.World
	s.Spawn(ctx, t0, p, func(w domain.World) (domain.SpawnDecision, json.RawMessage, error) {
		seen = w
		return nil, nil, errors.New("stop")
	})
	if m, ok := seen.Agents["ag_mid"]; !ok || m.DeletedAt == nil || *m.Parent != "ag_root" || seen.Tree.Depth("ag_p") != 3 {
		t.Errorf("world %+v", seen.Agents)
	}
	if n := count(t, s, "agents"); n != 4 {
		t.Errorf("%d agents", n)
	}
}

// A refusal stores its record and no agent; the record is on `on` only when
// that agent exists.
func TestSpawnRefusedRecordsOnly(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	for _, c := range []struct {
		on   domain.AgentID
		want domain.AgentID
	}{{"ag_1", "ag_1"}, {"ag_nope", ""}, {"", ""}} {
		req := rootReq("lead") // taken
		d, err := s.Spawn(ctx, t0, c.on, decideWith(human, req, "ag_2", lim))
		if r, ok := d.(domain.SpawnRefused); err != nil || !ok || r.Why != domain.RefuseNameTaken {
			t.Fatalf("on %q: %#v, %v", c.on, d, err)
		}
		evs := all(t, s)
		if last := evs[len(evs)-1]; last.Type != domain.ServerSpawnRefused || last.Agent != c.want || !last.At.Equal(t0) ||
			string(last.Payload) != `{"why":"name_taken"}` {
			t.Errorf("on %q: record %+v", c.on, last)
		}
	}
	if n := count(t, s, "agents"); n != 1 {
		t.Errorf("%d agents", n)
	}
}

// What the store cannot carry out, and a decide that fails, write nothing.
func TestSpawnWritesNothingElse(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	one := agent("ag_2")
	one.Name, one.Lifetime = "one", domain.OneTask{Task: "x"}
	for name, f := range map[string]func(domain.World) (domain.SpawnDecision, json.RawMessage, error){
		"approval": func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
			return domain.SpawnNeedsApproval{}, created, nil
		},
		"nil": func(domain.World) (domain.SpawnDecision, json.RawMessage, error) { return nil, created, nil },
		"one task": func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
			return domain.SpawnAllowed{Resolved: one}, created, nil
		},
		"decide fails": func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
			return nil, nil, errors.New("encode")
		},
		"refused, null": func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
			return domain.SpawnRefused{}, json.RawMessage(`null`), nil
		},
		// the second lock: a writer that skipped the name rule
		"same name": func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
			a := agent("ag_3")
			return domain.SpawnAllowed{Resolved: a}, created, nil
		},
	} {
		if _, err := s.Spawn(ctx, t0, "ag_1", f); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if n, r := count(t, s, "agents"), len(all(t, s)); n != 1 || r != 1 {
		t.Errorf("%d agents, %d records", n, r)
	}
}

// A live name is unique among siblings; another parent, or a deleted
// namesake, does not count.
func TestNameIndex(t *testing.T) {
	s := newStore(t)
	createAgent(s, agent("ag_1"), created)
	b := agent("ag_2")
	b.Name, b.Parent = "lead", new(domain.AgentID)
	*b.Parent = "ag_1"
	if err := createAgent(s, b, created); err != nil {
		t.Errorf("same name under another parent: %v", err)
	}
	s.db.Exec(`UPDATE agents SET deleted_at = 1 WHERE id = 'ag_1'`)
	if err := createAgent(s, agent("ag_3"), created); err != nil {
		t.Errorf("the name of a deleted root: %v", err)
	}
	if err := createAgent(s, agent("ag_4"), created); err == nil {
		t.Error("two live roots named lead")
	}
	upper := agent("ag_5")
	upper.Name = "Lead"
	if err := createAgent(s, upper, created); err != nil {
		t.Errorf("names compare by bytes: %v", err)
	}
}

// The proof of Shared agent-update-cli 4-5 (proof/agent_page.py) on the
// store: paging until end gives every live agent once, in the unpaged order,
// whatever the limit and the byte budget, with five agents to each
// created_at (ties across page edges), with a name, and with the cursor's
// agent deleted between pages.
func TestAgentsPagesEveryLiveAgentOnce(t *testing.T) {
	s := newStore(t)
	var want []domain.AgentID
	byName := map[string][]domain.AgentID{}
	for i := range 60 {
		a := agent(domain.AgentID(fmt.Sprintf("ag_%02d", (i*37)%60))) // ids not in made order
		a.Name, a.CreatedAt = fmt.Sprint("root", i), t0.Add(time.Duration(i/5)*time.Second)
		a.Instructions = strings.Repeat("x", []int{10, 3000, 9000}[i%3])
		if i >= 6 {
			p := domain.AgentID(fmt.Sprintf("ag_%02d", ((i%6)*37)%60))
			a.Parent, a.Name = &p, fmt.Sprint([]string{"lead", "dev"}[i%2], i/6) // a name under several parents
		}
		if err := createAgent(s, a, created); err != nil {
			t.Fatal(i, err)
		}
		byName[a.Name] = append(byName[a.Name], a.ID)
	}
	s.db.Exec(`UPDATE agents SET deleted_at = 1 WHERE id = 'ag_37'`)
	for _, a := range mustAll(t, s, AgentPage{Limit: 1000}) {
		want = append(want, a.ID)
	}
	if len(want) != 59 {
		t.Fatalf("%d live agents", len(want))
	}
	var order []domain.AgentID
	rows, _ := s.db.Query(`SELECT id FROM agents WHERE deleted_at IS NULL ORDER BY created_at, id`)
	for rows.Next() {
		var id domain.AgentID
		rows.Scan(&id)
		order = append(order, id)
	}
	rows.Close()
	if !slices.Equal(want, order) {
		t.Fatalf("one page %v, want %v", want, order)
	}
	for _, limit := range []int{1, 4, 5, 7, 100} {
		for _, budget := range []int{0, 1, 12000} {
			used := 0
			fits := func(a domain.Agent) bool {
				n := len(a.Instructions)
				if budget > 0 && used > 0 && used+n > budget {
					return false
				}
				used += n
				return true
			}
			var got []domain.AgentID
			after := domain.AgentID("")
			for calls := 0; ; calls++ {
				used = 0
				page, end, err := s.Agents(ctx, AgentPage{After: after, Limit: limit, Fits: fits})
				if err != nil || calls > 100 || (!end && len(page) == 0) {
					t.Fatalf("limit %d budget %d: %d agents, end %v, %v", limit, budget, len(page), end, err)
				}
				if len(page) > limit || (budget > 1 && len(page) > 1 && used > budget) {
					t.Errorf("limit %d budget %d: a page of %d, %d bytes", limit, budget, len(page), used)
				}
				for _, a := range page {
					got = append(got, a.ID)
				}
				if end {
					break
				}
				after = page[len(page)-1].ID
			}
			if !slices.Equal(got, want) {
				t.Errorf("limit %d budget %d: %v", limit, budget, got)
			}
		}
	}
	if len(byName["lead1"]) != 3 {
		t.Fatalf("lead1: %v, want three over two pages", byName["lead1"])
	}
	for name, ids := range byName {
		var live []domain.AgentID
		for _, id := range want {
			if slices.Contains(ids, id) {
				live = append(live, id)
			}
		}
		var got []domain.AgentID
		for _, a := range mustAll(t, s, AgentPage{Name: name, Limit: 2}) {
			got = append(got, a.ID)
		}
		if !slices.Equal(got, live) {
			t.Errorf("name %q: %v, want %v", name, got, live)
		}
	}
	// The cursor's agent deleted between pages: the next page goes on.
	var got []domain.AgentID
	after := domain.AgentID("")
	for {
		page, end, err := s.Agents(ctx, AgentPage{After: after, Limit: 3})
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range page {
			got = append(got, a.ID)
		}
		if end {
			break
		}
		after = page[len(page)-1].ID
		s.db.Exec(`UPDATE agents SET deleted_at = 1 WHERE id = ?`, string(after))
	}
	if !slices.Equal(got, want) {
		t.Errorf("deleting the cursor: %v", got)
	}
	if _, _, err := s.Agents(ctx, AgentPage{After: "ag_none", Limit: 1}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown after: %v", err)
	}
}

// Review #71 r1: a page reads from the cursor in an index's order and stops
// at its limit; it does not scan and sort every live agent.
func TestAgentPagesUseAnIndex(t *testing.T) {
	s := newStore(t)
	for _, c := range []struct {
		byName, after bool
		index         string
	}{{false, false, "agents_live_order"}, {false, true, "agents_live_order"}, {true, false, "agents_live_name_order"}, {true, true, "agents_live_name_order"}} {
		args := []any{}
		if c.byName {
			args = append(args, "n")
		}
		if c.after {
			args = append(args, 1, "ag_1")
		}
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+agentPageQuery(c.byName, c.after), append(args, 10)...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			rows.Scan(&id, &parent, &notused, &detail)
			plan = append(plan, detail)
		}
		rows.Close()
		p := strings.Join(plan, "; ")
		if !strings.Contains(p, "USING INDEX "+c.index) || strings.Contains(p, "TEMP B-TREE") || strings.Contains(p, "SCAN") && c.byName {
			t.Errorf("name %v, after %v: %s", c.byName, c.after, p)
		}
		t.Logf("name %v, after %v: %s", c.byName, c.after, p)
	}
}

// mustAll pages p until end.
func mustAll(t *testing.T, s *Store, p AgentPage) []domain.Agent {
	t.Helper()
	var all []domain.Agent
	for {
		page, end, err := s.Agents(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, page...)
		if end {
			return all
		}
		p.After = page[len(page)-1].ID
	}
}

// Read, decide and write are one transaction: Spawns from many connections
// at once, in this process and through a second Store on the same file, do
// not get past the children limit.
func TestSpawnLimitHoldsUnderRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	a, b := open(t, path), open(t, path)
	lead := agent("ag_lead")
	if err := createAgent(a, lead, created); err != nil {
		t.Fatal(err)
	}
	l := lim
	l.MaxChildren = 5
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := []*Store{a, b}[i%2]
			req := domain.SpawnRequest{Parent: &lead.ID, Name: fmt.Sprint("c", i), Lifetime: domain.Standing{Pod: domain.OnDemand}}
			if _, err := s.Spawn(ctx, t0, lead.ID, decideWith(human, req, domain.AgentID(fmt.Sprint("ag_c", i)), l)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var kids, refused int
	a.db.QueryRow(`SELECT COUNT(*) FROM agents WHERE parent = 'ag_lead'`).Scan(&kids)
	a.db.QueryRow(`SELECT COUNT(*) FROM events WHERE type = 'spawn_refused' AND agent = 'ag_lead'`).Scan(&refused)
	if kids != 5 || refused != 35 {
		t.Errorf("%d children, %d refusals; want 5 and 35", kids, refused)
	}
}
