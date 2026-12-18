package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/jsonin"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"
)

// maxBody is the largest request body: the requests here are a few fields.
const maxBody = 64 << 10

// NewHandler serves /api/v1 on the api port. It only decodes, calls svc and
// encodes; the rules are svc's. publicURL is the address clients type in, for
// the pairing link; "" leaves the link out. The runner port is another
// listener with another handler (internal/gateway).
//
// Any origin may call the API (sketch/server.go): the token travels in the
// Authorization header, which a browser never adds on its own, and no cookie
// is read. So every answer allows every origin, without credentials, and a
// preflight is answered here, before routing.
func NewHandler(svc *Service, publicURL string) http.Handler {
	h := &handler{svc: svc, publicURL: publicURL}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/pairings", h.method(http.MethodPost, h.newPairing))
	mux.HandleFunc("/api/v1/pair", h.method(http.MethodPost, h.pair))
	mux.HandleFunc("/api/v1/devices", h.method(http.MethodGet, h.listDevices))
	mux.HandleFunc("/api/v1/devices/{id}", h.method(http.MethodDelete, h.revokeDevice))
	mux.HandleFunc("/api/v1/agents", h.methods(map[string]http.HandlerFunc{http.MethodGet: h.listAgents, http.MethodPost: h.spawn}))
	mux.HandleFunc("/api/v1/agents/{id}", h.methods(map[string]http.HandlerFunc{http.MethodGet: h.getAgent, http.MethodPatch: h.updateAgent}))
	mux.HandleFunc("/api/v1/agents/{id}/turns", h.method(http.MethodPost, h.send))
	mux.HandleFunc("/api/v1/agents/{id}/handoff", h.method(http.MethodGet, h.agentHandoff))
	mux.HandleFunc("/api/v1/report", h.method(http.MethodPost, h.report))
	mux.HandleFunc("/api/v1/turns/{id}", h.method(http.MethodGet, h.getTurn))
	mux.HandleFunc("/api/v1/turns/{id}/stream", h.method(http.MethodGet, h.streamTurn))
	mux.HandleFunc("/api/v1/turns/{id}/abort", h.method(http.MethodPost, h.abortTurn))
	mux.HandleFunc("/api/v1/watches", h.methods(map[string]http.HandlerFunc{http.MethodGet: h.watches, http.MethodPost: h.createWatch}))
	mux.HandleFunc("/api/v1/watches/{id}", h.method(http.MethodGet, h.getWatch))
	mux.HandleFunc("/api/v1/watches/{id}/reset", h.method(http.MethodPost, h.resetWatch))
	mux.HandleFunc("/api/v1/watches/{id}/pause", h.method(http.MethodPost, h.pauseWatch))
	mux.HandleFunc("/api/v1/logins", h.methods(map[string]http.HandlerFunc{http.MethodGet: h.listLogins, http.MethodPost: h.createLogin}))
	mux.HandleFunc("/api/v1/logins/{id}", h.methods(map[string]http.HandlerFunc{http.MethodGet: h.getLogin, http.MethodDelete: h.deleteLogin}))
	mux.HandleFunc("/api/v1/logins/{id}/credential", h.method(http.MethodPost, h.setLoginCredential))
	mux.HandleFunc("/api/v1/follow", h.method(http.MethodGet, h.follow))
	mux.HandleFunc("/api/v1/records", h.method(http.MethodGet, h.records))
	mux.HandleFunc("/api/v1/records/search", h.method(http.MethodGet, h.searchRecords))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, refuse(wire.ErrNotFound, "no such call"))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Expose-Headers", "Retry-After")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Last-Event-ID")
			w.Header().Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// The mux would answer a path such as /api/v1//devices or
		// /api/v1/./devices with an HTML redirect.
		if p := r.URL.Path; p == "" || path.Clean(p) != p {
			writeError(w, r, refuse(wire.ErrNotFound, "no such call"))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type handler struct {
	svc       *Service
	publicURL string
}

// method answers any other method with a JSON error, as every failure is.
func (h *handler) method(m string, f http.HandlerFunc) http.HandlerFunc {
	return h.methods(map[string]http.HandlerFunc{m: f})
}

func (h *handler) methods(fs map[string]http.HandlerFunc) http.HandlerFunc {
	allow := slices.Sorted(maps.Keys(fs))
	return func(w http.ResponseWriter, r *http.Request) {
		f, ok := fs[r.Method]
		if !ok {
			w.Header().Set("Allow", strings.Join(allow, ", "))
			writeErrorStatus(w, r, http.StatusMethodNotAllowed, refuse(wire.ErrInvalid, "method not allowed here; use "+strings.Join(allow, " or ")))
			return
		}
		f(w, r)
	}
}

// principal authenticates the request from its Authorization header, the
// only place a token is read from.
func (h *handler) principal(w http.ResponseWriter, r *http.Request) (domain.Principal, bool) {
	p, err := h.svc.Authenticate(r.Context(), bearerToken(r))
	if err != nil {
		writeError(w, r, err)
		return domain.Principal{}, false
	}
	return p, true
}

func (h *handler) newPairing(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, err := h.svc.NewPairing(r.Context(), by)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	writeJSON(w, http.StatusCreated, h.wirePairing(p))
}

func (h *handler) wirePairing(p Pairing) wire.Pairing {
	return wire.Pairing{Code: p.Code, ExpiresAt: p.ExpiresAt, Link: PairingLink(h.publicURL, p.Code)}
}

// PairingLink is the server address and the code in one string, for a QR
// code; "" without a public URL. The code is in the fragment, which a browser
// never sends, so it stays out of proxy logs.
func PairingLink(publicURL, code string) string {
	if publicURL = strings.TrimRight(publicURL, "/"); publicURL == "" {
		return ""
	}
	return publicURL + "/#pair=" + code
}

func (h *handler) pair(w http.ResponseWriter, r *http.Request) {
	req, ok := readStrings(w, r, "code", "name") // wire.PairRequest
	if !ok {
		return
	}
	d, token, err := h.svc.Pair(r.Context(), req["code"], req["name"])
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	writeJSON(w, http.StatusCreated, wire.Paired{Device: wireDevice(d), Token: token})
}

func (h *handler) listDevices(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	ds, err := h.svc.ListDevices(r.Context(), by)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := wire.DeviceList{Devices: make([]wire.Device, 0, len(ds))}
	for _, d := range ds {
		out.Devices = append(out.Devices, wireDevice(d))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) revokeDevice(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	if err := h.svc.RevokeDevice(r.Context(), by, domain.DeviceID(r.PathValue("id"))); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) spawn(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	if _, _, err := callerPrincipal(by); err != nil {
		writeError(w, r, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, r, refuse(wire.ErrInvalid, "body: more than 64 KiB, or unreadable"))
		return
	}
	req, err := spawnRequestFrom(body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	a, err := h.svc.Spawn(r.Context(), by, req)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, wireAgent(a))
}

func (h *handler) listAgents(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	if _, _, err := callerPrincipal(by); err != nil {
		writeError(w, r, err)
		return
	}
	p, err := agentPageFrom(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := wire.AgentList{Agents: []wire.Agent{}, After: string(p.After), Name: p.Name, Next: string(p.After)}
	used := 0
	p.Fits = func(a domain.Agent) bool {
		b, err := towire.JSON(wireAgent(a))
		n := len(b) + 1 // and a comma
		if err != nil || (used > 0 && used+n > agentPageBytes) {
			return false
		}
		used += n
		return true
	}
	as, end, err := h.svc.ListAgents(r.Context(), by, p)
	if err != nil {
		writeError(w, r, err)
		return
	}
	for _, a := range as {
		out.Agents = append(out.Agents, wireAgent(a))
	}
	if len(as) > 0 {
		out.Next = string(as[len(as)-1].ID)
	}
	out.End = end
	writeJSON(w, http.StatusOK, out)
}

const (
	defaultAgentLimit = 100
	maxAgentLimit     = 500
	// agentPageBytes bounds the agents of a page as JSON, so that the whole
	// answer is at most 1 MiB: what is left is for {"agents":[],"after":…,
	// "name":…,"next":…,"end":false} with two ids and a name (64
	// characters, each 6 bytes at the most in JSON). One agent is far below it (maxBody bounds
	// its instructions; JSON makes a byte six at the most).
	agentPageBytes = 1<<20 - 1<<10
)

// agentPageFrom reads the query of GET /api/v1/agents: after (an agent id),
// limit (1 to 500; absent = 100) and name, each once at most. Parameters it
// does not know are ignored.
func agentPageFrom(r *http.Request) (store.AgentPage, error) {
	p := store.AgentPage{Limit: defaultAgentLimit}
	vs, err := query(r)
	if err != nil {
		return p, err
	}
	after, set, err := oneParam(vs, "after")
	switch {
	case err != nil:
		return p, err
	case set && after == "":
		return p, invalid("after: an agent id")
	}
	p.After = domain.AgentID(after)
	limit, set, err := numParam(vs, "limit", 1, maxAgentLimit)
	if err != nil {
		return p, err
	}
	if set {
		p.Limit = int(limit)
	}
	// The name is one an agent may have, by the rule POST /agents uses
	// (checkAgentName): so the name the answer carries back is the one the
	// store looked for, not a bad byte turned U+FFFD, and it is small
	// (review #71 r3).
	name, set, err := oneParam(vs, "name")
	switch {
	case err != nil:
		return p, err
	case set:
		if _, err := checkAgentName(name); err != nil {
			return p, err
		}
	}
	p.Name = name
	return p, nil
}

func (h *handler) getAgent(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	a, err := h.svc.GetAgent(r.Context(), by, domain.AgentID(r.PathValue("id")))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wireAgent(a))
}

func (h *handler) updateAgent(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	target := domain.AgentID(r.PathValue("id"))
	if err := h.svc.checkDescendant(r.Context(), by, target); err != nil {
		writeError(w, r, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, r, refuse(wire.ErrInvalid, "body: more than 64 KiB, or unreadable"))
		return
	}
	p, err := agentPatchFrom(body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	a, err := h.svc.UpdateAgent(r.Context(), by, target, p)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wireAgent(a))
}

func (h *handler) send(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	target := domain.AgentID(r.PathValue("id"))
	if err := h.svc.checkDescendant(r.Context(), by, target); err != nil {
		writeError(w, r, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, r, refuse(wire.ErrInvalid, "body: more than 64 KiB, or unreadable"))
		return
	}
	ref, input, key, async, err := sendRequestFrom(body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	t, created, err := h.svc.Send(r.Context(), by, target, ref, input, key, async)
	if err != nil {
		writeError(w, r, err)
		return
	}
	status := http.StatusOK // a repeat of the key: the first turn
	if created {
		status = http.StatusCreated
	}
	writeTurn(w, r, status, t)
}

func (h *handler) report(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	if _, isAgent := by.Agent(); !isAgent {
		writeError(w, r, refuse(wire.ErrForbidden, "only an agent may report to its parent"))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, r, refuse(wire.ErrInvalid, "body: more than 64 KiB, or unreadable"))
		return
	}
	ref, input, key, err := reportRequestFrom(body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	t, created, err := h.svc.Report(r.Context(), by, ref, input, key)
	if err != nil {
		writeError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeTurn(w, r, status, t)
}

func (h *handler) getTurn(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	t, err := h.svc.Turn(r.Context(), by, domain.TurnID(r.PathValue("id")))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeTurn(w, r, http.StatusOK, t)
}

func (h *handler) abortTurn(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	t, err := h.svc.Abort(r.Context(), by, domain.TurnID(r.PathValue("id")))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeTurn(w, r, http.StatusOK, t)
}

func writeTurn(w http.ResponseWriter, r *http.Request, status int, t domain.Turn) {
	wt, err := towire.Turn(t)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, status, wt)
}

func wireDevice(d domain.Device) wire.Device {
	return wire.Device{ID: string(d.ID), Name: d.Name, CreatedAt: d.CreatedAt, LastSeen: d.LastSeen, RevokedAt: d.RevokedAt}
}

// readStrings reads a body that is one JSON object of at most maxBody bytes,
// in which each of names is there once, spelled exactly, with a string value.
// Anything else is ErrInvalid, before any rule runs: a body of the wrong
// shape is not a wrong pairing code and is not counted as one. Unknown fields
// are ignored, as a newer client may send them.
func readStrings(w http.ResponseWriter, r *http.Request, names ...string) (map[string]string, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, r, refuse(wire.ErrInvalid, "body: more than 64 KiB, or unreadable"))
		return nil, false
	}
	fields, err := jsonin.Object(body)
	if err != nil {
		writeError(w, r, refuse(wire.ErrInvalid, "body: want one JSON object: "+err.Error()))
		return nil, false
	}
	out := make(map[string]string, len(names))
	for _, n := range names {
		var v string
		raw, ok := fields[n]
		if !ok || len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &v) != nil {
			writeError(w, r, refuse(wire.ErrInvalid, n+": want a string"))
			return nil, false
		}
		out[n] = v
	}
	return out, true
}

func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	// The JSON is not escaped for HTML (towire.JSON): no browser may sniff
	// it as HTML instead.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // towire.JSON: "<" as it is
	enc.Encode(v)
}

// statusOf is the HTTP status of each error code.
var statusOf = map[wire.ErrorCode]int{
	wire.ErrUnauthenticated: http.StatusUnauthorized,
	wire.ErrForbidden:       http.StatusForbidden,
	wire.ErrNotFound:        http.StatusNotFound,
	wire.ErrInvalid:         http.StatusBadRequest,
	wire.ErrRefused:         http.StatusConflict,
	wire.ErrPairingCode:     http.StatusBadRequest,
	wire.ErrPairingLocked:   http.StatusTooManyRequests,
	wire.ErrUnavailable:     http.StatusServiceUnavailable,
}

func writeError(w http.ResponseWriter, r *http.Request, err error) { writeErrorStatus(w, r, 0, err) }

// writeErrorStatus answers err as a wire.ErrorResponse. A refusal (*Error)
// keeps its code and message, which never echo the request. Any other error
// is the server's own failure: answered as "unavailable" with an incident id,
// and logged with that id, the route and a class only, never the error's
// text, which may carry input. status 0 means the code's status.
func writeErrorStatus(w http.ResponseWriter, r *http.Request, status int, err error) {
	var e *Error
	if !errors.As(err, &e) {
		id := incident()
		log.Printf("api: internal error %s on %s %q: %s", id, r.Method, r.Pattern, errorClass(err))
		e = &Error{Code: wire.ErrUnavailable, Message: "internal error " + id + "; try again"}
	}
	out := wire.Error{Code: e.Code, Message: e.Message, Reason: e.Reason}
	if e.Code == wire.ErrPairingLocked {
		out.RetryAfterS = retryAfterS(e.RetryAfter)
		w.Header().Set("Retry-After", strconv.FormatInt(out.RetryAfterS, 10))
	}
	if status == 0 {
		status = statusOf[e.Code]
	}
	if status == http.StatusUnauthorized { // RFC 9110 §11.6.1
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	writeJSON(w, status, wire.ErrorResponse{Error: out})
}

// retryAfterS is the time left in whole seconds, rounded up: at least 1, so
// a client never retries at once and the field is never left out.
func retryAfterS(d time.Duration) int64 {
	return max(1, int64(math.Ceil(d.Seconds())))
}

// errorClass names what kind of failure err is, without its text.
func errorClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	}
	return "store or encoding"
}

// incident is a random id that ties an answer to its log line.
func incident() string {
	var b [6]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
