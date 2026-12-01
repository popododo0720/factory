package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/internal/domain"
)

// markStore fails RunConnected once when told, and counts its calls.
type markStore struct {
	Records
	fail  atomic.Bool
	calls atomic.Int32
}

func (m *markStore) RunConnected(ctx context.Context, run domain.PodRunID, now time.Time) error {
	m.calls.Add(1)
	if m.fail.Swap(false) {
		return errors.New("busy")
	}
	return m.Records.RunConnected(ctx, run, now)
}

// unstarted: the failed starts the store has for the fixture's agent.
func (f *fixture) unstarted(t *testing.T) domain.Unstarted {
	t.Helper()
	var out domain.Unstarted
	if _, err := f.st.Schedule(context.Background(), time.Now(), func(s domain.Snapshot) domain.Plan {
		out = s.Unstarted[pod.Agent]
		return domain.Plan{}
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// A connection is listed only once the store has recorded its run as
// connected (stage 3 module-map rule 12): one that could not be recorded is
// closed and never listed, and the run that is listed ends as a run that
// was connected: no failed start.
func TestListedOnlyOnceRecordedAsConnected(t *testing.T) {
	f := newFixture(t)
	m := &markStore{Records: f.st}
	m.fail.Store(true)
	f.gw.st = m
	r := f.connect(t) // the hello comes first
	if _, err := r.next(); websocket.CloseStatus(err) != websocket.StatusInternalError {
		t.Fatalf("want 1011 after the hello, got %v", err)
	}
	f.gw.Wait() // that connection's handler has returned: it will list nothing more
	if n := len(f.gw.Connected()); n != 0 || f.wakes.Load() != 0 || m.calls.Load() != 1 {
		t.Fatalf("not recorded, yet: listed %d, %d wakes, %d calls", n, f.wakes.Load(), m.calls.Load())
	}
	f.connect(t)
	eventually(t, "listed", func() bool { return f.gw.Connected()[pod.Run] == pod.Agent })
	if err := f.st.EndPodRun(context.Background(), pod.Run, time.Now(), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if u := f.unstarted(t); u.N != 0 {
		t.Errorf("the listed run ended as a failed start: %+v", u)
	}
}

// A run whose runner never came ends as a failed start.
func TestNeverConnectedEndsAsAFailedStart(t *testing.T) {
	f := newFixture(t)
	if err := f.st.EndPodRun(context.Background(), pod.Run, time.Now(), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if u := f.unstarted(t); u.N != 1 {
		t.Errorf("unstarted %+v, want N 1", u)
	}
}

// A runner that dials again for a run already recorded as connected writes
// nothing: no commit, so nothing wakes on the store's AfterCommit (stage 3
// 12-8 S3c). It is listed again all the same.
func TestDialingAgainWritesNothing(t *testing.T) {
	f := newFixture(t)
	m := &markStore{Records: f.st}
	f.gw.st = m
	r := f.connect(t)
	eventually(t, "listed", func() bool { return f.gw.Connected()[pod.Run] == pod.Agent })
	var commits atomic.Int32
	f.st.AfterCommit(func() { commits.Add(1) })
	r.c.Close(websocket.StatusNormalClosure, "")
	eventually(t, "gone", func() bool { return len(f.gw.Connected()) == 0 })
	f.connect(t)
	eventually(t, "listed again", func() bool { return f.gw.Connected()[pod.Run] == pod.Agent })
	if n := m.calls.Load(); n != 2 {
		t.Errorf("RunConnected called %d times, want once per connection", n)
	}
	if n := commits.Load(); n != 0 {
		t.Errorf("dialing again committed %d times", n)
	}
}
