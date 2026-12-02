package control

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/internal/towire"
)

// The stories the verify skill's selftest feeds stage3 order (items 3 and
// 4): every stream there is one of them with one thing changed
// (stage3-streams.tsv). So the checker is tried on records the loop and
// the store wrote, not on records written for the checker.
const stage3Stories = "../../.claude/skills/verify-factory/stage3-"

type story struct {
	*podFixture
	hook *imageHook
	seq  map[domain.PodRunID]int64
}

// imageHook: the fake cluster, with something done once when the loop
// asks for an image, which it does after a pass's Schedule transaction and
// before that pass's NewPodRun: as an API request of another goroutine
// lands.
type imageHook struct {
	*cluster
	once func()
}

func (h *imageHook) Image(n domain.HarnessName) (string, bool) {
	if f := h.once; f != nil {
		h.once = nil
		f()
	}
	return h.cluster.Image(n)
}

func newStory(t *testing.T) *story {
	lim := podLimits
	lim.MaxRunningPods, lim.MaxAlwaysOnPods = 3, 2
	f := newPodFixture(t, lim, agent("ag_always", domain.AlwaysOn), agent("ag_a", domain.OnDemand), agent("ag_b", domain.OnDemand),
		agent("ag_c", domain.OnDemand), agent("ag_s1", domain.OnDemand), agent("ag_s2", domain.OnDemand))
	h := &imageHook{cluster: f.cl}
	f.loop = New(f.st, f.rn, f.pods, Config{Limits: lim, Now: func() time.Time { return f.now }, Cluster: h})
	return &story{f, h, map[domain.PodRunID]int64{}}
}

func (f *story) step() { f.now = f.now.Add(time.Second); f.tick() }

// end: the adapter's turn_end, made in the pod at `at`, stored now.
func (f *story) end(id domain.TurnID, a domain.AgentID, outcome, text string, at time.Time) {
	f.t.Helper()
	run := f.live()[a]
	f.seq[run]++
	line := fmt.Sprintf(`{"type":"turn_end","turn_id":%q,"outcome":%q,"final_text":%q}`, id, outcome, text)
	if _, err := f.st.AppendAdapterEvents(ctx, a, run, []domain.Event{{Seq: f.seq[run], Turn: id, At: at, Type: "turn_end", Payload: json.RawMessage(line)}}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *story) ask(id domain.TurnID, a domain.AgentID, text string) {
	f.turn(id, a)
	f.step()
	f.connect(a)
	f.step()
	f.end(id, a, "completed", text, f.now)
	f.step()
}

// is: the records the loop and the store wrote, as the Follow sends them
// (towire.Record) with the five types stage3 asks for, a line each, are the
// file stage3-NAME.jsonl. A pod_started record keeps its time (the start of
// its run, which stage3 reads); the others lose theirs: the store writes a
// turn's end at its own clock, which no test sets. STAGE3_STORY=write
// writes the file.
func (f *story) is(name string) {
	f.t.Helper()
	evs, _, err := f.st.EventsAfter(ctx, 0, store.EventFilter{Types: []string{"pod_started", "pod_stopped", "turn_state", "turn_abort", "turn_end"}}, 1000)
	if err != nil {
		f.t.Fatal(err)
	}
	var got bytes.Buffer
	for _, e := range evs {
		b, err := json.Marshal(towire.Record(e))
		if err != nil {
			f.t.Fatal(err)
		}
		var rec map[string]json.RawMessage
		if err := json.Unmarshal(b, &rec); err != nil {
			f.t.Fatal(err)
		}
		if e.Type != "pod_started" {
			delete(rec, "at")
		}
		if b, err = json.Marshal(rec); err != nil {
			f.t.Fatal(err)
		}
		fmt.Fprintf(&got, "%s\n", b)
	}
	file := stage3Stories + name + ".jsonl"
	if os.Getenv("STAGE3_STORY") == "write" {
		if err := os.WriteFile(file, got.Bytes(), 0o644); err != nil {
			f.t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(file)
	if err != nil {
		f.t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		f.t.Errorf("the story is not %s any more (STAGE3_STORY=write writes it; then selftest stage3 says which streams of stage3-streams.tsv it changes):\n%s", file, got.Bytes())
	}
}

// TestStage3Story: the story stage3's items 1 to 4 tell, with three rooms.
func TestStage3Story(t *testing.T) {
	f := newStory(t)
	// 1: the always agent's pod.
	f.step()
	f.connect("ag_always")
	f.step()
	// 2: its pod is deleted and comes back.
	delete(f.cl.pods, f.live()["ag_always"])
	f.now = f.now.Add(DefaultSyncEvery)
	f.step()
	f.step()
	f.connect("ag_always")
	// 3: a and b answer and idle; c's turn evicts a.
	f.ask("tu_a", "ag_a", "Seen in this session: a")
	f.now = f.now.Add(time.Minute)
	f.ask("tu_b", "ag_b", "Seen in this session: b")
	f.now = f.now.Add(time.Minute)
	f.ask("tu_c", "ag_c", "Seen in this session: c")
	// 4: two slow turns run; a new always agent's turn waits; one abort.
	f.now = f.now.Add(time.Minute)
	f.turn("tu_1", "ag_s1")
	f.turn("tu_2", "ag_s2")
	f.step()
	f.connect("ag_s1", "ag_s2")
	f.step()
	if _, err := f.st.Spawn(ctx, f.now, "", func(domain.World) (domain.SpawnDecision, json.RawMessage, error) {
		return domain.SpawnAllowed{Resolved: agent("ag_always2", domain.AlwaysOn)}, json.RawMessage(`{}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	f.turn("tu_3", "ag_always2")
	f.step()
	f.step()
	if _, err := f.st.AbortTurn(ctx, "tu_1", f.now, json.RawMessage(`{"by":{"type":"user","id":"dv_1"},"reason":"requested"}`)); err != nil {
		t.Fatal(err)
	}
	f.step()
	f.end("tu_1", "ag_s1", "aborted", "", f.now)
	f.step()
	f.connect("ag_always2")
	f.step()
	f.end("tu_3", "ag_always2", "completed", "Seen in this session: after room", f.now)
	f.step()
	f.is("story")
}

// TestStage3StoryOverlap: a's and b's turns overlap. b's ends first in its
// pod, but its turn_end is stored after a's (a runner that was not
// connected spools). So b has rested longer though its last record is the
// later one, and c's turn evicts b: who goes is read from the times, not
// from the places of the records.
func TestStage3StoryOverlap(t *testing.T) {
	f := newStory(t)
	f.step()
	f.connect("ag_always")
	f.step()
	f.turn("tu_a", "ag_a")
	f.turn("tu_b", "ag_b")
	f.step()
	f.connect("ag_a", "ag_b")
	f.step()
	f.now = f.now.Add(10 * time.Second)
	bEnded := f.now
	f.now = f.now.Add(10 * time.Second)
	f.end("tu_a", "ag_a", "completed", "Seen in this session: a", f.now)
	f.step()
	f.now = f.now.Add(10 * time.Second)
	f.end("tu_b", "ag_b", "completed", "Seen in this session: b", bEnded)
	f.step()
	f.now = f.now.Add(time.Minute)
	f.ask("tu_c", "ag_c", "Seen in this session: c")
	f.is("story-overlap")
}

// TestStage3StoryAlwaysGone: item 3 where the always pod is gone just
// before c asks. The pass after the pod_gone schedules the always agent
// into the room it left; c's turn is accepted inside that pass (between
// its Schedule and its NewPodRun); the next pass, full again, evicts a for
// c. The server is right, and a room was free when c asked: from the
// records nobody can tell that the room was the always agent's to take
// again, so stage3 order 3 says 못함, never ok, never FAIL (Shared
// 2026-12-02-s7b-occupancy rationale 9-1).
func TestStage3StoryAlwaysGone(t *testing.T) {
	f := newStory(t)
	f.step()
	f.connect("ag_always")
	f.step()
	f.ask("tu_a", "ag_a", "Seen in this session: a")
	f.now = f.now.Add(time.Minute)
	f.ask("tu_b", "ag_b", "Seen in this session: b")
	f.now = f.now.Add(time.Minute)
	delete(f.cl.pods, f.live()["ag_always"])
	f.now = f.now.Add(DefaultSyncEvery)
	f.step() // pod_gone
	f.hook.once = func() { f.turn("tu_c", "ag_c") }
	f.step() // the always agent starts again; c's turn lands inside the pass
	f.connect("ag_always")
	f.step()
	f.connect("ag_c")
	f.step()
	f.end("tu_c", "ag_c", "completed", "Seen in this session: c", f.now)
	f.step()
	f.is("story-always-gone")
}
