// Package api is the server's application surface: the rules behind the HTTP
// API, the one place a token becomes a domain.Principal (Authenticate), and
// the conversion between the wire types of proto/api and internal/domain.
//
// This first part has pairing and devices (rationale 4-7). It has no HTTP:
// the handlers come next and only decode, call a method and encode.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"
)

// Rules of rationale 4-7 that have a number.
const (
	// CodeTTL: a pairing code is valid for ten minutes, once.
	CodeTTL = 10 * time.Minute
	// MaxWrongCodes wrong codes, counted server-wide, lock Pair for LockFor.
	// A code has 40 random bits, so this only has to stop a guesser, not a
	// person who mistypes.
	MaxWrongCodes = 10
	LockFor       = time.Minute
	// touchEvery: Authenticate writes last_seen at most this often per device.
	touchEvery = time.Minute
	// maxDeviceName is in characters.
	maxDeviceName = 64
)

// Store is what this part needs of internal/store. Every []byte is a SHA-256
// hash: the token and the code themselves never leave this package.
type Store interface {
	AddPairingCode(ctx context.Context, codeHash []byte, expiresAt time.Time, issuedBy domain.DeviceID, now time.Time) error
	PairDevice(ctx context.Context, codeHash []byte, now time.Time, dev domain.Device, tokenHash []byte,
		payload func(issuedBy domain.DeviceID) (json.RawMessage, error)) error
	DeviceByTokenHash(ctx context.Context, tokenHash []byte) (domain.Device, error)
	TouchDevice(ctx context.Context, id domain.DeviceID, now time.Time) error
	ListDevices(ctx context.Context) ([]domain.Device, error)
	RevokeDevice(ctx context.Context, id domain.DeviceID, now time.Time, payload json.RawMessage) error

	Spawn(ctx context.Context, now time.Time, on domain.AgentID,
		decide func(domain.World) (domain.SpawnDecision, json.RawMessage, error)) (domain.SpawnDecision, error)
	Agents(ctx context.Context, p store.AgentPage) ([]domain.Agent, bool, error)
	Agent(ctx context.Context, id domain.AgentID) (domain.Agent, error)
	AgentAncestry(ctx context.Context, ids ...domain.AgentID) (domain.Tree, error)
	AgentSet(ctx context.Context, root domain.AgentID, below bool) (store.AgentSet, error)
	UpdateAgent(ctx context.Context, now time.Time, id domain.AgentID,
		change func(a domain.Agent) (model, instructions string, agentChanged json.RawMessage, err error)) (domain.Agent, error)
	StartPodRun(ctx context.Context, agent domain.AgentID, run domain.PodRunID, tokenHash []byte, now time.Time, payload json.RawMessage) error
	ReplacePodRun(ctx context.Context, agent domain.AgentID, run domain.PodRunID, tokenHash []byte, now time.Time, payload json.RawMessage, reason string) (domain.PodRunID, error)
	PodRunByTokenHash(ctx context.Context, tokenHash []byte) (domain.AgentID, domain.PodRunID, error)
	EndPodRun(ctx context.Context, run domain.PodRunID, now time.Time, payload json.RawMessage) error
	EndAbortedPodRun(ctx context.Context, run domain.PodRunID, turn domain.TurnID, now time.Time, payload json.RawMessage) error

	CreateTurn(ctx context.Context, now time.Time, n store.NewTurn,
		prepare func(target domain.Agent, t domain.Turn, tree domain.Tree) (json.RawMessage, error)) (domain.Turn, bool, error)
	Turn(ctx context.Context, id domain.TurnID) (domain.Turn, error)
	AbortTurn(ctx context.Context, turn domain.TurnID, now time.Time, payload json.RawMessage) (domain.Turn, error)

	EventsAfter(ctx context.Context, afterID int64, f store.EventFilter, limit int) ([]domain.Event, int64, error)
	EventsBefore(ctx context.Context, beforeID int64, f store.EventFilter, limit int) ([]domain.Event, int64, error)
	LastEventID(ctx context.Context) (int64, error)
	SearchEvents(ctx context.Context, q store.SearchQuery) ([]store.SearchHit, error)
	SessionEvents(ctx context.Context, agent domain.AgentID, session domain.SessionID) (domain.SessionID, []domain.Event, error)

	CreateWatch(ctx context.Context, now time.Time, w domain.Watch,
		prepare func(target domain.Agent, tree domain.Tree) (json.RawMessage, error)) (domain.Watch, error)
	Watch(ctx context.Context, id domain.WatchID) (domain.Watch, error)
	Watches(ctx context.Context, subtreeOf domain.AgentID) ([]domain.Watch, error)
	UpdateWatch(ctx context.Context, now time.Time, id domain.WatchID,
		mutate func(w domain.Watch, target domain.Agent, tree domain.Tree) (domain.Watch, string, json.RawMessage, error)) (domain.Watch, error)
	ActiveWatchIDs(ctx context.Context) ([]domain.WatchID, error)
	AdvanceWatch(ctx context.Context, now time.Time, id domain.WatchID, mint store.WatchMint, registered map[domain.HarnessName]bool,
		prepare func(domain.WatchStepInput) (domain.WatchStepOutput, error)) (domain.Watch, domain.WatchAction, error)

	CreateLogin(ctx context.Context, now time.Time, l domain.Login, payload json.RawMessage) (store.LoginRecord, error)
	Login(ctx context.Context, id domain.LoginID) (store.LoginRecord, error)
	Logins(ctx context.Context) ([]store.LoginRecord, error)
	DeleteLogin(ctx context.Context, now time.Time, id domain.LoginID, payload json.RawMessage) error
	SetLoginCredential(ctx context.Context, now time.Time, id domain.LoginID, cred []byte, validUntil time.Time) (store.LoginRecord, error)
	SetLoginNeedsHuman(ctx context.Context, now time.Time, id domain.LoginID, why string) (store.LoginRecord, error)
	LoginCredential(ctx context.Context, id domain.LoginID) ([]byte, time.Time, error)
	SetKeeperToken(ctx context.Context, id domain.LoginID, tokenHash []byte) error
	LoginByKeeperTokenHash(ctx context.Context, tokenHash []byte) (domain.Login, error)
}

var _ Store = (*store.Store)(nil)

// Error is a refusal the HTTP layer sends as wire.ErrorResponse. Any other
// error is the server's own failure.
type Error struct {
	Code    wire.ErrorCode
	Message string
	// Reason is set with ErrRefused: why.
	Reason string
	// RetryAfter is set with ErrPairingLocked: the time left on the lock.
	RetryAfter time.Duration
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

func refuse(code wire.ErrorCode, msg string) error { return &Error{Code: code, Message: msg} }

// Service holds the rules. Safe for concurrent use.
type Service struct {
	st     Store
	rules  Rules
	now    func() time.Time
	randMu sync.Mutex // the injected reader need not be safe for concurrent use
	rand   io.Reader

	feed feed // wakes and ends the streams

	mu          sync.Mutex // serializes Pair, so the wrong-code count is exact
	wrong       int
	lockedUntil time.Time
}

// New returns a Service with the creation rules. now and rnd are the clock
// and the randomness; nil means time.Now and crypto/rand. now is called from many goroutines at once
// and must be safe for that, as time.Now is; reads from rnd are serialized
// here.
func New(st Store, rules Rules, now func() time.Time, rnd io.Reader) *Service {
	if now == nil {
		now = time.Now
	}
	if rnd == nil {
		rnd = rand.Reader
	}
	return &Service{st: st, rules: rules, feed: newFeed(), now: func() time.Time { return now().UTC().Round(0) }, rand: rnd}
}

// Pairing is shown once to the human who asked for it.
type Pairing struct {
	Code      string // "K7QD-2M9X": 40 random bits
	ExpiresAt time.Time
}

// Authenticate is the one place a bearer token becomes a Principal: a device
// token -> domain.UserPrincipal(device), the token of an agent's live pod run
// -> domain.AgentPrincipal(agent) (pods.go). The token says its kind (a pod
// token starts with podTokenPrefix) and only that kind's table is asked. An
// empty, unknown, revoked or ended token is ErrUnauthenticated. bearer is the
// token alone, without "Bearer ".
func (s *Service) Authenticate(ctx context.Context, bearer string) (domain.Principal, error) {
	unauth := refuse(wire.ErrUnauthenticated, "no valid token")
	if bearer == "" {
		return domain.Principal{}, unauth
	}
	if isPodToken(bearer) {
		agent, _, err := s.st.PodRunByTokenHash(ctx, hashOf(bearer))
		if errors.Is(err, store.ErrNotFound) {
			return domain.Principal{}, unauth
		}
		if err != nil {
			return domain.Principal{}, err
		}
		return domain.AgentPrincipal(agent), nil
	}
	d, err := s.st.DeviceByTokenHash(ctx, hashOf(bearer))
	if errors.Is(err, store.ErrNotFound) {
		return domain.Principal{}, unauth
	}
	if err != nil {
		return domain.Principal{}, err
	}
	if d.RevokedAt != nil {
		return domain.Principal{}, unauth
	}
	if now := s.now(); now.Sub(d.LastSeen) >= touchEvery {
		if err := s.st.TouchDevice(ctx, d.ID, now); err != nil {
			return domain.Principal{}, err
		}
	}
	return domain.UserPrincipal(d.ID), nil
}

// NewPairing makes a one-time code for the next device: human only (through a
// paired device), valid CodeTTL, single use.
func (s *Service) NewPairing(ctx context.Context, by domain.Principal) (Pairing, error) {
	dev, err := human(by)
	if err != nil {
		return Pairing{}, err
	}
	return s.newPairing(ctx, dev)
}

// NewLocalPairing makes the code `factoryd pair` prints, inside the server
// pod. Whoever can run it already has the database, so it asks for no
// principal. It is never reachable over HTTP.
func (s *Service) NewLocalPairing(ctx context.Context) (Pairing, error) { return s.newPairing(ctx, "") }

func (s *Service) newPairing(ctx context.Context, issuedBy domain.DeviceID) (Pairing, error) {
	code, err := s.newCode()
	if err != nil {
		return Pairing{}, err
	}
	now := s.now()
	p := Pairing{Code: code, ExpiresAt: now.Add(CodeTTL)}
	if err := s.st.AddPairingCode(ctx, hashOf(normalizeCode(code)), p.ExpiresAt, issuedBy, now); err != nil {
		return Pairing{}, err
	}
	return p, nil
}

// Pair needs no token. It trades a code for a new device and its token; the
// token is returned here once and never again. A wrong, expired or used code
// is ErrPairingCode, and counts: after MaxWrongCodes of them, server-wide,
// every Pair is ErrPairingLocked for LockFor, a right code too. A bad device
// name is ErrInvalid; it does not use the code and does not count.
func (s *Service) Pair(ctx context.Context, code, deviceName string) (domain.Device, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if left := s.lockedUntil.Sub(now); left > 0 {
		return domain.Device{}, "", &Error{Code: wire.ErrPairingLocked, Message: "too many wrong pairing codes", RetryAfter: left}
	}
	name, err := checkDeviceName(deviceName)
	if err != nil {
		return domain.Device{}, "", err
	}
	norm := normalizeCode(code)
	if !wellFormedCode(norm) {
		return domain.Device{}, "", s.wrongCode()
	}
	id, err := s.randomText(10)
	if err != nil {
		return domain.Device{}, "", err
	}
	token, err := s.randomText(32)
	if err != nil {
		return domain.Device{}, "", err
	}
	dev := domain.Device{ID: domain.DeviceID("dv_" + id), Name: name, CreatedAt: now, LastSeen: now}
	err = s.st.PairDevice(ctx, hashOf(norm), now, dev, hashOf(token), func(issuedBy domain.DeviceID) (json.RawMessage, error) {
		p := wire.DevicePairedPayload{Device: string(dev.ID), Name: dev.Name}
		if issuedBy != "" {
			by := towire.Principal(domain.UserPrincipal(issuedBy))
			p.By = &by
		}
		return towire.JSON(p)
	})
	if errors.Is(err, store.ErrCodeInvalid) {
		return domain.Device{}, "", s.wrongCode()
	}
	if err != nil {
		return domain.Device{}, "", err
	}
	return dev, token, nil
}

// wrongCode counts one wrong code; s.mu is held. The lock starts when the
// failure is counted, not when the request came in, so a slow store check
// does not shorten it.
func (s *Service) wrongCode() error {
	if s.wrong++; s.wrong >= MaxWrongCodes {
		s.wrong, s.lockedUntil = 0, s.now().Add(LockFor)
	}
	return refuse(wire.ErrPairingCode, "pairing code is wrong, expired or used")
}

// ListDevices lists every device, revoked ones too, oldest first. Human only.
func (s *Service) ListDevices(ctx context.Context, by domain.Principal) ([]domain.Device, error) {
	if _, err := human(by); err != nil {
		return nil, err
	}
	return s.st.ListDevices(ctx)
}

// RevokeDevice ends that device's token. Human only; a device may revoke
// itself (sign out). Revoking a revoked device is not an error and writes no
// second record. Closing its open streams comes with the streams.
func (s *Service) RevokeDevice(ctx context.Context, by domain.Principal, id domain.DeviceID) error {
	if _, err := human(by); err != nil {
		return err
	}
	payload, err := towire.JSON(wire.DeviceRevokedPayload{Device: string(id), By: towire.Principal(by)})
	if err != nil {
		return err
	}
	err = s.st.RevokeDevice(ctx, id, s.now(), payload)
	if errors.Is(err, store.ErrNotFound) {
		return refuse(wire.ErrNotFound, "no such device")
	}
	return err
}

// human: domain.CanManageDevices, and the human must be acting through a
// device, as every principal Authenticate makes does.
func human(by domain.Principal) (domain.DeviceID, error) {
	dev, ok := by.Device()
	if !domain.CanManageDevices(by) || !ok || dev == "" {
		return "", refuse(wire.ErrForbidden, "devices are managed by the human only")
	}
	return dev, nil
}

func checkDeviceName(name string) (string, error) {
	name = strings.TrimSpace(name)
	n := utf8.RuneCountInString(name)
	bad := !utf8.ValidString(name) || n == 0 || n > maxDeviceName ||
		strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) })
	if bad {
		return "", refuse(wire.ErrInvalid, fmt.Sprintf("name: 1 to %d characters, no control characters", maxDeviceName))
	}
	return name, nil
}

// ---- Codes, tokens, hashes ---------------------------------------------------------

// codeAlphabet is Crockford's base32: no I, L, O, U, so a code read aloud or
// off a phone screen is not mistyped.
const codeAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newCode: 8 symbols of 5 bits = 40 random bits, as "XXXX-XXXX".
func (s *Service) newCode() (string, error) {
	var b [5]byte
	if err := s.read(b[:]); err != nil {
		return "", err
	}
	v := uint64(b[0])<<32 | uint64(b[1])<<24 | uint64(b[2])<<16 | uint64(b[3])<<8 | uint64(b[4])
	var c [9]byte
	for i, j := 7, 8; i >= 0; i, j = i-1, j-1 {
		if j == 4 {
			c[j] = '-'
			j--
		}
		c[j] = codeAlphabet[v&31]
		v >>= 5
	}
	return string(c[:]), nil
}

// normalizeCode is what is hashed: upper case, no dashes or spaces, and the
// letters Crockford reads as digits (O -> 0, I and L -> 1).
func normalizeCode(code string) string {
	return strings.Map(func(r rune) rune {
		switch r = unicode.ToUpper(r); {
		case r == '-' || unicode.IsSpace(r):
			return -1
		case r == 'O':
			return '0'
		case r == 'I' || r == 'L':
			return '1'
		}
		return r
	}, code)
}

func wellFormedCode(norm string) bool {
	return len(norm) == 8 && strings.Trim(norm, codeAlphabet) == ""
}

// randomText: n random bytes, base64url without padding.
func (s *Service) randomText(n int) (string, error) {
	b := make([]byte, n)
	if err := s.read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (s *Service) read(b []byte) error {
	s.randMu.Lock()
	defer s.randMu.Unlock()
	_, err := io.ReadFull(s.rand, b)
	return err
}

// hashOf is the only form in which a token or a code reaches the store.
func hashOf(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}
