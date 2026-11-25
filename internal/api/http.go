package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

// maxBody is the largest request body: the requests here are a few fields.
const maxBody = 64 << 10

// NewHandler serves /api/v1 on the api port. It only decodes, calls svc and
// encodes; the rules are svc's. publicURL is the address clients type in, for
// the pairing link; "" leaves the link out. The runner port is another
// listener with another handler (internal/gateway).
func NewHandler(svc *Service, publicURL string) http.Handler {
	h := &handler{svc: svc, publicURL: publicURL}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/pairings", h.method(http.MethodPost, h.newPairing))
	mux.HandleFunc("/api/v1/pair", h.method(http.MethodPost, h.pair))
	mux.HandleFunc("/api/v1/devices", h.method(http.MethodGet, h.listDevices))
	mux.HandleFunc("/api/v1/devices/{id}", h.method(http.MethodDelete, h.revokeDevice))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, refuse(wire.ErrNotFound, "no such call: "+r.URL.Path))
	})
	return mux
}

type handler struct {
	svc       *Service
	publicURL string
}

// method answers any other method with a JSON error, as every failure is.
func (h *handler) method(m string, f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != m {
			w.Header().Set("Allow", m)
			writeErrorStatus(w, http.StatusMethodNotAllowed, refuse(wire.ErrInvalid, r.Method+" is not allowed here; use "+m))
			return
		}
		f(w, r)
	}
}

// principal authenticates the request from its Authorization header, the
// only place a token is read from.
func (h *handler) principal(w http.ResponseWriter, r *http.Request) (domain.Principal, bool) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		token = ""
	}
	p, err := h.svc.Authenticate(r.Context(), token)
	if err != nil {
		writeError(w, err)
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
		writeError(w, err)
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
	var req wire.PairRequest
	if !readJSON(w, r, &req) {
		return
	}
	d, token, err := h.svc.Pair(r.Context(), req.Code, req.Name)
	if err != nil {
		writeError(w, err)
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
		writeError(w, err)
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
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func wireDevice(d domain.Device) wire.Device {
	return wire.Device{ID: string(d.ID), Name: d.Name, CreatedAt: d.CreatedAt, LastSeen: d.LastSeen, RevokedAt: d.RevokedAt}
}

// readJSON reads one JSON object of at most maxBody bytes. Unknown fields are
// ignored, as a newer client may send them; anything after the object is not.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, refuse(wire.ErrInvalid, "body: more than 64 KiB, or unreadable"))
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(v); err != nil || bytes.TrimSpace(body)[0] != '{' {
		writeError(w, refuse(wire.ErrInvalid, "body: want one JSON object"))
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		writeError(w, refuse(wire.ErrInvalid, "body: data after the JSON object"))
		return false
	}
	return true
}

func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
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

func writeError(w http.ResponseWriter, err error) { writeErrorStatus(w, 0, err) }

// writeErrorStatus answers err as a wire.ErrorResponse. A refusal (*Error)
// keeps its code and message; any other error is the server's own failure,
// logged here and answered as "unavailable" without its text. status 0 means
// the code's status.
func writeErrorStatus(w http.ResponseWriter, status int, err error) {
	var e *Error
	if !errors.As(err, &e) {
		log.Printf("api: %v", err)
		e = &Error{Code: wire.ErrUnavailable, Message: "internal error; try again"}
	}
	out := wire.Error{Code: e.Code, Message: e.Message}
	if e.Code == wire.ErrPairingLocked {
		out.RetryAfterS = retryAfterS(e.RetryAfter)
		w.Header().Set("Retry-After", strconv.FormatInt(out.RetryAfterS, 10))
	}
	if status == 0 {
		status = statusOf[e.Code]
	}
	writeJSON(w, status, wire.ErrorResponse{Error: out})
}

// retryAfterS is the time left in whole seconds, rounded up: at least 1, so
// a client never retries at once and the field is never left out.
func retryAfterS(d time.Duration) int64 {
	return max(1, int64(math.Ceil(d.Seconds())))
}
