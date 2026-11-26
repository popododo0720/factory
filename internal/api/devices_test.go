package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	wire "github.com/popododo0720/factory/proto/api"
)

var (
	ctx = context.Background()
	t0  = time.Date(2026, 11, 25, 8, 0, 0, 0, time.UTC)
)

// clock is the injected time.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// recorder is the real store, with every value handed to it kept.
type recorder struct {
	*store.Store
	mu   sync.Mutex
	args [][]byte // every hash, id, name and payload the store was given
	// duringPair, if set, runs while PairDevice checks the code.
	duringPair func()
	// beforeEvents, if set, runs before each EventsAfter reads.
	beforeEvents atomic.Pointer[func()]
}

func (r *recorder) EventsAfter(ctx context.Context, after int64, f store.EventFilter, limit int) ([]domain.Event, int64, error) {
	if h := r.beforeEvents.Load(); h != nil {
		(*h)()
	}
	return r.Store.EventsAfter(ctx, after, f, limit)
}

func (r *recorder) keep(vs ...[]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range vs {
		r.args = append(r.args, bytes.Clone(v))
	}
}

func (r *recorder) AddPairingCode(ctx context.Context, h []byte, exp time.Time, by domain.DeviceID, now time.Time) error {
	r.keep(h, []byte(by))
	return r.Store.AddPairingCode(ctx, h, exp, by, now)
}

func (r *recorder) PairDevice(ctx context.Context, h []byte, now time.Time, d domain.Device, th []byte,
	payload func(domain.DeviceID) (json.RawMessage, error)) error {
	r.keep(h, th, []byte(d.ID), []byte(d.Name))
	if r.duringPair != nil {
		r.duringPair()
	}
	return r.Store.PairDevice(ctx, h, now, d, th, func(by domain.DeviceID) (json.RawMessage, error) {
		p, err := payload(by)
		r.keep(p)
		return p, err
	})
}

func (r *recorder) DeviceByTokenHash(ctx context.Context, th []byte) (domain.Device, error) {
	r.keep(th)
	return r.Store.DeviceByTokenHash(ctx, th)
}

func (r *recorder) RevokeDevice(ctx context.Context, id domain.DeviceID, now time.Time, p json.RawMessage) error {
	r.keep([]byte(id), p)
	return r.Store.RevokeDevice(ctx, id, now, p)
}

type fixture struct {
	svc  *Service
	st   *recorder
	clk  *clock
	path string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "factory.db")
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fixture{st: &recorder{Store: st}, clk: &clock{t: t0}, path: path}
	f.svc = New(f.st, testRules, f.clk.now, nil)
	return f
}

// first pairs the first device the way `factoryd pair` does.
func (f *fixture) first(t *testing.T, name string) (domain.Device, string, domain.Principal) {
	t.Helper()
	p, err := f.svc.NewLocalPairing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return f.pair(t, p.Code, name)
}

func (f *fixture) pair(t *testing.T, code, name string) (domain.Device, string, domain.Principal) {
	t.Helper()
	d, token, err := f.svc.Pair(ctx, code, name)
	if err != nil {
		t.Fatalf("pair %q: %v", code, err)
	}
	by, err := f.svc.Authenticate(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	return d, token, by
}

func (f *fixture) records(t *testing.T) []domain.Event {
	t.Helper()
	evs, _, err := f.st.EventsAfter(ctx, 0, store.EventFilter{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func code(t *testing.T, err error) wire.ErrorCode {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		return ""
	}
	return e.Code
}

// The whole flow, and the exact records it leaves (proto/api payloads).
func TestPairingFlow(t *testing.T) {
	f := newFixture(t)
	laptop, _, me := f.first(t, "  laptop cli ")
	if laptop.Name != "laptop cli" || !strings.HasPrefix(string(laptop.ID), "dv_") || !laptop.CreatedAt.Equal(t0) {
		t.Errorf("first device %+v", laptop)
	}
	if dev, _ := me.Device(); dev != laptop.ID || !me.IsUser() {
		t.Errorf("token authenticates as %+v", me)
	}
	f.clk.add(time.Minute)
	p, err := f.svc.NewPairing(ctx, me)
	if err != nil || !p.ExpiresAt.Equal(t0.Add(time.Minute+CodeTTL)) || len(p.Code) != 9 || p.Code[4] != '-' {
		t.Fatalf("NewPairing: %+v %v", p, err)
	}
	phone, phoneToken, _ := f.pair(t, p.Code, "phone")
	if err := f.svc.RevokeDevice(ctx, me, phone.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Authenticate(ctx, phoneToken); code(t, err) != wire.ErrUnauthenticated {
		t.Errorf("revoked token: %v", err)
	}

	want := []struct{ typ, payload string }{
		{domain.ServerDevicePaired, fmt.Sprintf(`{"device":%q,"name":"laptop cli"}`, laptop.ID)},
		{domain.ServerDevicePaired, fmt.Sprintf(`{"device":%q,"name":"phone","by":{"type":"user","device":%q}}`, phone.ID, laptop.ID)},
		{domain.ServerDeviceRevoked, fmt.Sprintf(`{"device":%q,"by":{"type":"user","device":%q}}`, phone.ID, laptop.ID)},
	}
	got := f.records(t)
	if len(got) != len(want) {
		t.Fatalf("%d records, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].Type != w.typ || string(got[i].Payload) != w.payload || got[i].Source != domain.SourceServer || got[i].Agent != "" {
			t.Errorf("record %d: %s %s %s, want %s %s", i, got[i].Source, got[i].Type, got[i].Payload, w.typ, w.payload)
		}
	}
	// The payloads read back into the wire types with the same values.
	var paired wire.DevicePairedPayload
	var revoked wire.DeviceRevokedPayload
	if json.Unmarshal(got[1].Payload, &paired) != nil || paired.Device != string(phone.ID) || paired.By == nil || paired.By.Device != string(laptop.ID) ||
		json.Unmarshal(got[2].Payload, &revoked) != nil || revoked.By.Type != wire.PrincipalUser {
		t.Errorf("payloads read back as %+v, %+v", paired, revoked)
	}
}

// Only SHA-256 hashes of the code and the token reach the store: not in any
// argument, not in a record, not in the database files.
func TestOnlyHashesReachTheStore(t *testing.T) {
	f := newFixture(t)
	p, err := f.svc.NewLocalPairing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	typed := strings.ToLower(p.Code) // as a person may type it
	_, token, me := f.pair(t, typed, "laptop")
	p2, _ := f.svc.NewPairing(ctx, me)
	_, token2, _ := f.pair(t, p2.Code, "phone")

	norm := func(c string) string { return strings.ReplaceAll(c, "-", "") }
	secrets := []string{p.Code, norm(p.Code), typed, token, p2.Code, norm(p2.Code), token2}
	hashes := map[string]bool{}
	for _, s := range []string{norm(p.Code), norm(p2.Code), token, token2} {
		h := sha256.Sum256([]byte(s))
		hashes[string(h[:])] = true
	}
	seen := map[string]bool{}
	for _, a := range f.st.args {
		for _, s := range secrets {
			if bytes.Contains(a, []byte(s)) {
				t.Errorf("the store was given %q, which holds the secret %q", a, s)
			}
		}
		if len(a) == store.HashLen {
			if !hashes[string(a)] {
				t.Errorf("the store was given a 32-byte value that is no hash of a code or token: %x", a)
			}
			seen[string(a)] = true
		}
	}
	if len(seen) != len(hashes) {
		t.Errorf("the store saw %d of the %d hashes", len(seen), len(hashes))
	}
	f.st.Close()
	files, _ := filepath.Glob(f.path + "*")
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range secrets {
			if bytes.Contains(b, []byte(s)) {
				t.Errorf("%s holds the secret %q", filepath.Base(file), s)
			}
		}
	}
	if len(files) == 0 {
		t.Fatal("no database files")
	}
}

func TestCodeIsOneTimeAndTenMinutes(t *testing.T) {
	f := newFixture(t)
	_, _, me := f.first(t, "laptop")
	p, _ := f.svc.NewPairing(ctx, me)
	f.pair(t, p.Code, "phone")
	if _, _, err := f.svc.Pair(ctx, p.Code, "tablet"); code(t, err) != wire.ErrPairingCode {
		t.Errorf("second use: %v", err)
	}
	late, _ := f.svc.NewPairing(ctx, me)
	ok, _ := f.svc.NewPairing(ctx, me)
	f.clk.add(CodeTTL - time.Nanosecond)
	f.pair(t, ok.Code, "just in time")
	f.clk.add(time.Nanosecond)
	if _, _, err := f.svc.Pair(ctx, late.Code, "too late"); code(t, err) != wire.ErrPairingCode {
		t.Errorf("code at ten minutes: %v", err)
	}
}

// A person reads the code off a screen: case, dashes, spaces, O for 0 and
// I or L for 1 do not matter.
func TestCodeTyping(t *testing.T) {
	if got := normalizeCode(" k7qd-2m9x\t"); got != "K7QD2M9X" {
		t.Errorf("normalized %q", got)
	}
	if normalizeCode("0O1IL") != "00111" {
		t.Error("Crockford letters are not read as digits")
	}
	for _, c := range []string{"K7QD2M9", "K7QD2M9XX", "K7QD2M9U", "K7QD2M9É", ""} {
		if wellFormedCode(normalizeCode(c)) {
			t.Errorf("%q accepted", c)
		}
	}
	f := newFixture(t)
	seen := map[string]bool{}
	for range 200 {
		p, err := f.svc.NewLocalPairing(ctx)
		if err != nil || !wellFormedCode(normalizeCode(p.Code)) || normalizeCode(p.Code) != strings.ReplaceAll(p.Code, "-", "") {
			t.Fatalf("code %q, %v", p.Code, err)
		}
		seen[p.Code] = true
	}
	if len(seen) != 200 {
		t.Errorf("%d different codes of 200", len(seen))
	}
	p, _ := f.svc.NewLocalPairing(ctx)
	f.pair(t, " "+strings.ToLower(strings.ReplaceAll(p.Code, "-", " "))+" ", "phone")
}

// Wrong codes are counted server-wide; then every Pair is refused for LockFor,
// a right code too. A bad name is not a wrong code and keeps the code.
func TestWrongCodesLockPairing(t *testing.T) {
	f := newFixture(t)
	for i := range MaxWrongCodes - 1 {
		wrong := "0000-000" + string(codeAlphabet[i])
		if i%3 == 0 {
			wrong = "nope" // malformed counts too
		}
		if _, _, err := f.svc.Pair(ctx, wrong, "x"); code(t, err) != wire.ErrPairingCode {
			t.Fatalf("wrong code %d: %v", i, err)
		}
	}
	f.clk.add(time.Hour) // the count does not fade
	p, _ := f.svc.NewLocalPairing(ctx)
	if _, _, err := f.svc.Pair(ctx, p.Code, " "); code(t, err) != wire.ErrInvalid {
		t.Errorf("empty name: %v", err)
	}
	if _, _, err := f.svc.Pair(ctx, p.Code, strings.Repeat("x", maxDeviceName+1)); code(t, err) != wire.ErrInvalid {
		t.Errorf("long name: %v", err)
	}
	if _, _, err := f.svc.Pair(ctx, p.Code, "a\nb"); code(t, err) != wire.ErrInvalid {
		t.Errorf("control character: %v", err)
	}
	if _, _, err := f.svc.Pair(ctx, "ZZZZ-ZZZZ", "x"); code(t, err) != wire.ErrPairingCode {
		t.Fatalf("last wrong code: %v", err)
	}
	f.clk.add(LockFor - 1500*time.Millisecond)
	_, _, err := f.svc.Pair(ctx, p.Code, "phone")
	var e *Error
	if !errors.As(err, &e) || e.Code != wire.ErrPairingLocked || e.RetryAfter != 1500*time.Millisecond {
		t.Fatalf("right code while locked: %v", err)
	}
	f.clk.add(1500 * time.Millisecond)
	f.pair(t, p.Code, "phone") // the code survived the names and the lock
}

// Concurrent guessers get exactly MaxWrongCodes answers before the lock.
func TestLockCountsConcurrentGuesses(t *testing.T) {
	f := newFixture(t)
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		counts = map[wire.ErrorCode]int{}
	)
	for i := range 4 * MaxWrongCodes {
		wg.Go(func() {
			_, _, err := f.svc.Pair(ctx, fmt.Sprintf("0000-%04d", i), "x")
			mu.Lock()
			counts[code(t, err)]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if counts[wire.ErrPairingCode] != MaxWrongCodes || counts[wire.ErrPairingLocked] != 3*MaxWrongCodes {
		t.Errorf("answers %v", counts)
	}
}

// Pairing codes, the device list and revoking are for the human only.
func TestOnlyTheHumanManagesDevices(t *testing.T) {
	f := newFixture(t)
	laptop, _, _ := f.first(t, "laptop")
	before := len(f.records(t))
	for name, by := range map[string]domain.Principal{
		"agent":             domain.AgentPrincipal("ag_1"),
		"system":            domain.SystemPrincipal(),
		"nobody":            {},
		"human, no device ": domain.UserPrincipal(""),
	} {
		if _, err := f.svc.NewPairing(ctx, by); code(t, err) != wire.ErrForbidden {
			t.Errorf("%s NewPairing: %v", name, err)
		}
		if _, err := f.svc.ListDevices(ctx, by); code(t, err) != wire.ErrForbidden {
			t.Errorf("%s ListDevices: %v", name, err)
		}
		if err := f.svc.RevokeDevice(ctx, by, laptop.ID); code(t, err) != wire.ErrForbidden {
			t.Errorf("%s RevokeDevice: %v", name, err)
		}
	}
	if n := len(f.records(t)); n != before {
		t.Errorf("refused calls wrote %d records", n-before)
	}
	if ds, _ := f.st.ListDevices(ctx); len(ds) != 1 || ds[0].RevokedAt != nil {
		t.Errorf("devices %+v", ds)
	}
}

func TestAuthenticate(t *testing.T) {
	f := newFixture(t)
	_, token, _ := f.first(t, "laptop")
	for _, bad := range []string{"", "x", token + "x", strings.ToUpper(token)} {
		if _, err := f.svc.Authenticate(ctx, bad); code(t, err) != wire.ErrUnauthenticated {
			t.Errorf("%q: %v", bad, err)
		}
	}
	lastSeen := func() time.Time {
		d, _ := f.st.DeviceByTokenHash(ctx, hashOf(token))
		return d.LastSeen
	}
	f.clk.add(touchEvery - time.Second)
	f.svc.Authenticate(ctx, token)
	if !lastSeen().Equal(t0) {
		t.Errorf("last_seen written within %v: %v", touchEvery, lastSeen())
	}
	f.clk.add(time.Second)
	f.svc.Authenticate(ctx, token)
	if !lastSeen().Equal(t0.Add(touchEvery)) {
		t.Errorf("last_seen %v, want %v", lastSeen(), t0.Add(touchEvery))
	}
}

func TestRevokeDevice(t *testing.T) {
	f := newFixture(t)
	laptop, token, me := f.first(t, "laptop")
	if err := f.svc.RevokeDevice(ctx, me, "dv_nope"); code(t, err) != wire.ErrNotFound {
		t.Errorf("unknown device: %v", err)
	}
	f.clk.add(time.Hour)
	if err := f.svc.RevokeDevice(ctx, me, laptop.ID); err != nil { // sign out
		t.Fatal(err)
	}
	if err := f.svc.RevokeDevice(ctx, me, laptop.ID); err != nil {
		t.Errorf("second revoke: %v", err)
	}
	if _, err := f.svc.Authenticate(ctx, token); code(t, err) != wire.ErrUnauthenticated {
		t.Errorf("revoked token: %v", err)
	}
	ds, err := f.svc.ListDevices(ctx, me) // the principal outlives its token within a request
	if err != nil || len(ds) != 1 || ds[0].RevokedAt == nil || !ds[0].RevokedAt.Equal(t0.Add(time.Hour)) {
		t.Errorf("devices %+v %v", ds, err)
	}
	if n := len(f.records(t)); n != 2 {
		t.Errorf("%d records, want paired + one revoked", n)
	}
}

// Without randomness nothing is issued or paired.
func TestNoRandomnessNoSecrets(t *testing.T) {
	f := newFixture(t)
	p, _ := f.svc.NewLocalPairing(ctx)
	f.svc.rand = bytes.NewReader(nil)
	if _, err := f.svc.NewLocalPairing(ctx); err == nil {
		t.Error("code issued without randomness")
	}
	if _, _, err := f.svc.Pair(ctx, p.Code, "phone"); err == nil || code(t, err) != "" {
		t.Errorf("pair without randomness: %v", err)
	}
	if len(f.records(t)) != 0 {
		t.Error("records written")
	}
}

// The lock lasts LockFor from the moment the last wrong code is known to be
// wrong, however long the store took to say so.
func TestLockStartsWhenTheCodeIsFoundWrong(t *testing.T) {
	f := newFixture(t)
	for range MaxWrongCodes - 1 {
		f.svc.Pair(ctx, "nope", "x")
	}
	f.st.duringPair = func() { f.clk.add(30 * time.Second) }
	if _, _, err := f.svc.Pair(ctx, "ZZZZ-ZZZZ", "x"); code(t, err) != wire.ErrPairingCode {
		t.Fatalf("last wrong code: %v", err)
	}
	f.st.duringPair = nil
	_, _, err := f.svc.Pair(ctx, "ZZZZ-ZZZZ", "x")
	var e *Error
	if !errors.As(err, &e) || e.Code != wire.ErrPairingLocked || e.RetryAfter != LockFor {
		t.Errorf("right after the lock: %v, want locked for %v", err, LockFor)
	}
}

// onlyOne fails a read that overlaps another one.
type onlyOne struct{ busy atomic.Bool }

func (r *onlyOne) Read(b []byte) (int, error) {
	if !r.busy.CompareAndSwap(false, true) {
		return 0, errors.New("concurrent read")
	}
	defer r.busy.Store(false)
	time.Sleep(50 * time.Microsecond)
	return rand.Read(b)
}

// The injected reader is never read from two goroutines at once.
func TestRandomnessReadsAreSerialized(t *testing.T) {
	f := newFixture(t)
	f.svc = New(f.st, testRules, f.clk.now, &onlyOne{})
	_, _, me := f.first(t, "laptop")
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for range 20 {
		wg.Go(func() {
			p, err := f.svc.NewPairing(ctx, me)
			if err == nil {
				_, _, err = f.svc.Pair(ctx, p.Code, "phone")
			}
			errs <- err
		})
		wg.Go(func() { _, err := f.svc.NewLocalPairing(ctx); errs <- err })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}
