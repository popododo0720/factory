package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/proto/adapter"
)

// counting notes how many store calls of the run are in flight at once.
type counting struct {
	Records
	in, max atomic.Int32
	calls   atomic.Int32
}

func (c *counting) AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, evs []domain.Event) (int64, error) {
	n := c.in.Add(1)
	defer c.in.Add(-1)
	for {
		m := c.max.Load()
		if n <= m || c.max.CompareAndSwap(m, n) {
			break
		}
	}
	c.calls.Add(1)
	time.Sleep(2 * time.Millisecond) // widen the overlap; not ctx-aware, like a call in flight
	return c.Records.AppendAdapterEvents(ctx, agent, run, evs)
}

// Many connections of one pod run at once, each reading its hello and
// sending the next record: at no time do two of them work.
func TestStormOneAtATime(t *testing.T) {
	f := newFixture(t)
	cnt := &counting{Records: f.st}
	f.gw.st = cnt
	var wg sync.WaitGroup
	for range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 6 {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				c, _, err := f.dial(t, http.Header{"Authorization": {"Bearer tok"}})
				if err != nil {
					cancel()
					continue
				}
				if _, b, err := c.Read(ctx); err == nil {
					var hello runnerwire.ToRunner
					if json.Unmarshal(b, &hello) == nil && hello.Type == runnerwire.TypeAck {
						seq := hello.AckSeq + 1
						out, _ := json.Marshal(msg(seq, line(seq, adapter.EvNote)))
						if c.Write(ctx, websocket.MessageText, out) == nil {
							c.Read(ctx) // the ack, or the end
						}
					}
				}
				c.CloseNow()
				cancel()
			}
		}()
	}
	wg.Wait()
	f.gw.Wait()
	evs := f.records(t)
	for i, e := range evs {
		if e.Seq != int64(i+1) {
			t.Fatalf("record %d has seq %d", i, e.Seq)
		}
	}
	t.Logf("store calls %d, records %d, most at once %d", cnt.calls.Load(), len(evs), cnt.max.Load())
	if cnt.max.Load() != 1 || len(evs) == 0 {
		t.Errorf("most store calls of the run at once: %d (records %d)", cnt.max.Load(), len(evs))
	}
}
