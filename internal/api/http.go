package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"path"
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
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, refuse(wire.ErrNotFound, "no such call"))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Expose-Headers", "Retry-After")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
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
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != m {
			w.Header().Set("Allow", m)
			writeErrorStatus(w, r, http.StatusMethodNotAllowed, refuse(wire.ErrInvalid, "method not allowed here; use "+m))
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

// CheckPublicURL says whether s can start a pairing link: "" (no link), or an
// absolute http or https address with a host (a name, an IPv4 address or an
// IPv6 literal; see checkHost), a port (if any) in 1-65535, a
// path (if any) in canonical form (no "//", "." or ".." segments, so a URL
// parser leaves it as written), and no user, query or fragment, in printable
// ASCII without spaces. Anything else would make a link a client cannot read,
// or reads differently, so factoryd refuses to start with it. The error never
// repeats s: a user part may hold a password.
func CheckPublicURL(s string) error {
	if s == "" {
		return nil
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return errors.New("spaces, control or non-ASCII characters")
		}
	}
	if strings.ContainsAny(s, "?#") {
		return errors.New("no query or fragment")
	}
	u, err := url.Parse(s)
	switch {
	case err != nil:
		return errors.New("not a URL")
	case u.Scheme != "http" && u.Scheme != "https":
		return errors.New("want http:// or https://")
	case u.Hostname() == "":
		return errors.New("no host")
	case u.User != nil:
		return errors.New("no user")
	}
	if err := checkHost(u); err != nil {
		return err
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return errors.New("port out of 1-65535")
		}
	}
	if p, c := u.Path, path.Clean(u.Path); u.RawPath != "" || p != "" && p != c && (c == "/" || p != c+"/") {
		return errors.New(`path not in canonical form ("//", "." or "..", or a non-canonical escape)`)
	}
	return nil
}

// checkHost refuses a host a WHATWG URL parser (browsers, Node) would refuse
// where Go's parser does not: an IPv6 literal that is no address or has a
// zone, and a host whose last label is a number, which such a parser reads as
// an IPv4 address, that is not four numbers 0-255 ("999.999.999.999",
// "1.2.3", "0x7f.1"). Other names are left to DNS.
func checkHost(u *url.URL) error {
	h := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		if a, err := netip.ParseAddr(h); err != nil || a.Zone() != "" {
			return errors.New("not an IPv6 address, or one with a zone")
		}
		return nil
	}
	name := strings.TrimSuffix(h, ".")
	last := name[strings.LastIndexByte(name, '.')+1:]
	if !isNumber(last) {
		return nil
	}
	if a, err := netip.ParseAddr(name); err != nil || !a.Is4() {
		return errors.New("host reads as an IPv4 address but is not four numbers 0-255")
	}
	return nil
}

// isNumber: digits, or 0x and hex digits: a label WHATWG parses as a number.
func isNumber(label string) bool {
	digits := "0123456789"
	if len(label) >= 2 && label[0] == '0' && (label[1] == 'x' || label[1] == 'X') {
		label, digits = label[2:], "0123456789abcdefABCDEF"
		if label == "" {
			return true
		}
	}
	return label != "" && strings.Trim(label, digits) == ""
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
	fields, err := objectFields(body)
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

// objectFields reads one JSON object into its top-level fields and refuses
// anything else: not an object, a key twice, data after it.
func objectFields(data []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not an object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, errors.New("malformed")
		}
		k := tok.(string) // inside an object the decoder yields only string keys
		if _, dup := fields[k]; dup {
			return nil, errors.New("a key twice")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, errors.New("malformed")
		}
		fields[k] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, errors.New("malformed")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the object")
	}
	return fields, nil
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
	out := wire.Error{Code: e.Code, Message: e.Message}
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
