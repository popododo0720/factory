// Package gateway is the runner port: it accepts the WebSocket a pod dials,
// stores the records it sends and acks them. Everything that arrives here
// comes from a pod and is untrusted: the agent has a shell in the container
// the runner runs in.
//
// This first part only takes records in. Connected, Dispatch, Abort, Deliver
// and Credential (sketch/server.go), keepers, context_change and deltas for
// Stream come later.
//
//	gw := gateway.New(st, podAuth)
//	http.Serve(runnerListener, gw) // its own listener, cluster-internal only
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/proto/adapter"
)

// Pod is who a runner connection is.
type Pod struct {
	Agent domain.AgentID
	Run   domain.PodRunID
}

// PodAuth turns the bearer token of a connecting runner into its Pod, or an
// error for an unknown or ended pod run. The implementation belongs to
// internal/api, next to Authenticate, so that a token becomes an identity in
// one place; cmd/factoryd passes it in.
type PodAuth func(ctx context.Context, bearer string) (Pod, error)

// Records is the part of the store the gateway writes to.
type Records interface {
	AppendAdapterEvents(ctx context.Context, agent domain.AgentID, run domain.PodRunID, events []domain.Event) (ackedSeq int64, err error)
}

// readLimit: an adapter line may be adapter.MaxLineBytes long, and the
// envelope around it is small. The library's default (32 KiB) would cut the
// connection on the first large tool result, and again on every resend.
const readLimit = adapter.MaxLineBytes + 4<<10

// Gateway serves the runner port.
type Gateway struct {
	st   Records
	auth PodAuth
}

func New(st Records, auth PodAuth) *Gateway { return &Gateway{st: st, auth: auth} }

// ServeHTTP upgrades one runner connection. The token comes in the
// Authorization header only; without a valid one there is no upgrade. Per
// message: record(), store, ack. A message record() refuses, a store error or
// a seq gap closes the connection and stores nothing of that message: the
// gateway never skips a seq, and the runner resends from its last ack.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		http.Error(w, "no pod token", http.StatusUnauthorized)
		return
	}
	pod, err := g.auth(r.Context(), bearer)
	if err != nil {
		http.Error(w, "unknown pod token", http.StatusUnauthorized)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept has answered
	}
	defer c.CloseNow()
	c.SetReadLimit(readLimit)
	ctx := r.Context()
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			return // closed, too big (the library closes with 1009) or broken
		}
		if typ != websocket.MessageText {
			c.Close(websocket.StatusUnsupportedData, "text messages only")
			return
		}
		var m runnerwire.FromRunner
		if err := json.Unmarshal(data, &m); err != nil {
			c.Close(websocket.StatusPolicyViolation, "not a message")
			return
		}
		e, live, err := record(pod, m)
		if err != nil {
			c.Close(websocket.StatusPolicyViolation, reason(err))
			return
		}
		if live {
			continue // deltas reach Stream once it exists
		}
		acked, err := g.st.AppendAdapterEvents(ctx, pod.Agent, pod.Run, []domain.Event{e})
		if err != nil {
			c.Close(websocket.StatusInternalError, "not stored; resend from the last ack")
			return
		}
		ack, _ := json.Marshal(runnerwire.ToRunner{Type: runnerwire.TypeAck, AckSeq: acked})
		if err := c.Write(ctx, websocket.MessageText, ack); err != nil {
			return
		}
	}
}

// stored are the adapter line types that become records. "ready" never
// crosses this wire; "delta" is live only.
var stored = map[string]bool{
	adapter.EvStepStart: true, adapter.EvToolStart: true, adapter.EvToolEnd: true, adapter.EvStepEnd: true,
	adapter.EvContext: true, adapter.EvNote: true, adapter.EvTurnEnd: true,
}

var errMessage = errors.New("gateway")

// record is the one place a message from a pod is checked and becomes a
// domain.Event. Pure. live is true for a delta, which has no record.
//
//   - m.PodRun is the pod run of the token
//   - m.Event is one JSON object with a string "type" and "turn_id"
//   - turn_id is adapter.ValidID
//   - m.Seq is 0 exactly when type is "delta"; never negative
//   - m.Seq >= 1: type is a stored type, and m.At is set
//
// The Event has Seq, Turn, At, Type and Payload set. Payload is the object
// without "type" and "turn_id" (they are columns); every other field keeps its
// value as sent, known to this server or not.
func record(pod Pod, m runnerwire.FromRunner) (e domain.Event, live bool, err error) {
	bad := func(format string, a ...any) (domain.Event, bool, error) {
		return domain.Event{}, false, fmt.Errorf("%w: seq %d: "+format, append([]any{errMessage, m.Seq}, a...)...)
	}
	if m.PodRun != string(pod.Run) {
		return bad("pod run %q is not this connection's", m.PodRun)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(m.Event, &obj); err != nil || obj == nil {
		return bad("event is not a JSON object")
	}
	var typ, turn string
	if json.Unmarshal(obj["type"], &typ) != nil || json.Unmarshal(obj["turn_id"], &turn) != nil {
		return bad("event needs a string type and turn_id")
	}
	if !adapter.ValidID(turn) {
		return bad("turn_id %q is not an id", turn)
	}
	switch {
	case m.Seq < 0:
		return bad("negative seq")
	case (m.Seq == 0) != (typ == adapter.EvDelta):
		return bad("type %q: seq 0 is for deltas, and only for them", typ)
	case m.Seq == 0:
		return domain.Event{}, true, nil
	case !stored[typ]:
		return bad("type %q is not a record", typ)
	case m.At.IsZero():
		return bad("no time")
	}
	delete(obj, "type")
	delete(obj, "turn_id")
	var payload bytes.Buffer
	enc := json.NewEncoder(&payload)
	enc.SetEscapeHTML(false) // keep "<" as sent, not as \u003c
	if err := enc.Encode(obj); err != nil {
		return bad("payload: %v", err)
	}
	return domain.Event{Seq: m.Seq, Turn: domain.TurnID(turn), At: m.At, Type: typ, Payload: bytes.TrimSuffix(payload.Bytes(), []byte("\n"))}, false, nil
}

// reason fits an error into a close frame, which holds 123 bytes of UTF-8;
// a longer one makes Close fail and the runner sees no reason at all.
func reason(err error) string {
	r := err.Error()
	if len(r) > 123 {
		r = strings.ToValidUTF8(r[:120], "") + "..."
	}
	return r
}
