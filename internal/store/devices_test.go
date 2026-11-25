package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
)

var ctx = context.Background()

func hash(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

func paired(dev domain.DeviceID, _ time.Time) func(domain.DeviceID) (json.RawMessage, error) {
	return func(by domain.DeviceID) (json.RawMessage, error) {
		return json.Marshal(map[string]string{"device": string(dev), "by": string(by)})
	}
}

func device(id domain.DeviceID, at time.Time) domain.Device {
	return domain.Device{ID: id, Name: "phone", CreatedAt: at}
}

func count(t *testing.T, s *Store, table string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func newStore(t *testing.T) *Store { return open(t, filepath.Join(t.TempDir(), "f.db")) }

func TestPairDevice(t *testing.T) {
	s := newStore(t)
	if err := s.AddPairingCode(ctx, hash("K7QD-2M9X"), t0.Add(10*time.Minute), "dv_01", t0); err != nil {
		t.Fatal(err)
	}
	var gotBy domain.DeviceID = "unset"
	rec := paired("dv_02", t0.Add(time.Minute))
	err := s.PairDevice(ctx, hash("K7QD-2M9X"), t0.Add(time.Minute), device("dv_02", t0.Add(time.Minute)), hash("token-2"),
		func(by domain.DeviceID) (json.RawMessage, error) { gotBy = by; return rec(by) })
	if err != nil || gotBy != "dv_01" {
		t.Fatalf("pair: %v, issued by %q", err, gotBy)
	}
	d, err := s.DeviceByTokenHash(ctx, hash("token-2"))
	if err != nil || d.ID != "dv_02" || d.Name != "phone" || !d.CreatedAt.Equal(t0.Add(time.Minute)) || !d.LastSeen.Equal(d.CreatedAt) || d.RevokedAt != nil {
		t.Errorf("device %+v, %v", d, err)
	}
	evs := all(t, s)
	// The store decides type, source, scope and time; the caller only the payload.
	if len(evs) != 1 || evs[0].Source != domain.SourceServer || evs[0].Type != domain.ServerDevicePaired || evs[0].Agent != "" ||
		evs[0].Turn != "" || !evs[0].At.Equal(t0.Add(time.Minute)) || string(evs[0].Payload) != `{"by":"dv_01","device":"dv_02"}` {
		t.Errorf("records %+v", evs)
	}
	if n := count(t, s, "pairing_codes"); n != 0 {
		t.Errorf("%d codes left", n)
	}
	// A code from `factoryd pair` has no issuer.
	s.AddPairingCode(ctx, hash("FIRST"), t0.Add(10*time.Minute), "", t0)
	if err := s.PairDevice(ctx, hash("FIRST"), t0, device("dv_03", t0), hash("token-3"),
		func(by domain.DeviceID) (json.RawMessage, error) { gotBy = by; return rec(by) }); err != nil || gotBy != "" {
		t.Errorf("factoryd pair code: %v, issued by %q", err, gotBy)
	}
}

// Codes are single use and expire; a wrong, used or expired code is the
// same error and adds nothing.
func TestPairingCodeIsOneTimeAndExpires(t *testing.T) {
	s := newStore(t)
	s.AddPairingCode(ctx, hash("A"), t0.Add(10*time.Minute), "", t0)
	s.AddPairingCode(ctx, hash("OLD"), t0.Add(10*time.Minute), "", t0)
	if err := s.PairDevice(ctx, hash("A"), t0, device("dv_1", t0), hash("t1"), paired("dv_1", t0)); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		code string
		at   time.Time
	}{
		"used again": {"A", t0},
		"unknown":    {"B", t0},
		"expired":    {"OLD", t0.Add(10 * time.Minute)}, // valid until, not at, expiry
	} {
		err := s.PairDevice(ctx, hash(tc.code), tc.at, device("dv_x", tc.at), hash("tx"), paired("dv_x", tc.at))
		if !errors.Is(err, ErrCodeInvalid) {
			t.Errorf("%s: err %v, want ErrCodeInvalid", name, err)
		}
	}
	if n, r := count(t, s, "devices"), len(all(t, s)); n != 1 || r != 1 {
		t.Errorf("%d devices, %d records; want 1, 1", n, r)
	}
	if n := count(t, s, "pairing_codes"); n != 0 {
		t.Errorf("the expired code is still stored")
	}
	// Adding a code sweeps expired ones.
	s.AddPairingCode(ctx, hash("C"), t0.Add(time.Minute), "", t0)
	s.AddPairingCode(ctx, hash("D"), t0.Add(time.Hour), "", t0.Add(2*time.Minute))
	if n := count(t, s, "pairing_codes"); n != 1 {
		t.Errorf("%d codes, want only D", n)
	}
}

// A pairing that fails after the code was found stores nothing and leaves
// the code usable.
func TestFailedPairingKeepsTheCode(t *testing.T) {
	s := newStore(t)
	s.AddPairingCode(ctx, hash("A"), t0.Add(10*time.Minute), "", t0)
	s.AddPairingCode(ctx, hash("B"), t0.Add(10*time.Minute), "", t0)
	if err := s.PairDevice(ctx, hash("A"), t0, device("dv_1", t0), hash("t1"), paired("dv_1", t0)); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	for name, try := range map[string]func() error{
		"record fails": func() error {
			return s.PairDevice(ctx, hash("B"), t0, device("dv_2", t0), hash("t2"),
				func(domain.DeviceID) (json.RawMessage, error) { return nil, boom })
		},
		"payload not JSON": func() error {
			return s.PairDevice(ctx, hash("B"), t0, device("dv_2", t0), hash("t2"),
				func(domain.DeviceID) (json.RawMessage, error) { return json.RawMessage("{"), nil })
		},
		"no payload": func() error {
			return s.PairDevice(ctx, hash("B"), t0, device("dv_2", t0), hash("t2"),
				func(domain.DeviceID) (json.RawMessage, error) { return nil, nil })
		},
		"payload null": func() error {
			return s.PairDevice(ctx, hash("B"), t0, device("dv_2", t0), hash("t2"),
				func(domain.DeviceID) (json.RawMessage, error) { return json.RawMessage("null"), nil })
		},
		"payload not an object": func() error {
			return s.PairDevice(ctx, hash("B"), t0, device("dv_2", t0), hash("t2"),
				func(domain.DeviceID) (json.RawMessage, error) { return json.RawMessage(`["dv_2"]`), nil })
		},
		"no payload func": func() error { return s.PairDevice(ctx, hash("B"), t0, device("dv_2", t0), hash("t2"), nil) },
		"same device id": func() error {
			return s.PairDevice(ctx, hash("B"), t0, device("dv_1", t0), hash("t2"), paired("dv_1", t0))
		},
		"same token": func() error {
			return s.PairDevice(ctx, hash("B"), t0, device("dv_2", t0), hash("t1"), paired("dv_2", t0))
		},
		"empty id": func() error { return s.PairDevice(ctx, hash("B"), t0, device("", t0), hash("t2"), paired("", t0)) },
		"no time": func() error {
			return s.PairDevice(ctx, hash("B"), t0, device("dv_2", time.Time{}), hash("t2"), paired("dv_2", t0))
		},
	} {
		if err := try(); err == nil || errors.Is(err, ErrCodeInvalid) {
			t.Errorf("%s: err %v", name, err)
		}
	}
	if n, r := count(t, s, "devices"), len(all(t, s)); n != 1 || r != 1 {
		t.Errorf("%d devices, %d records; want 1, 1", n, r)
	}
	if err := s.PairDevice(ctx, hash("B"), t0, device("dv_2", t0), hash("t2"), paired("dv_2", t0)); err != nil {
		t.Errorf("code B no longer works: %v", err)
	}
}

// Only 32-byte hashes go in, through the API and through raw SQL.
func TestOnlyHashesAreStored(t *testing.T) {
	s := newStore(t)
	if err := s.AddPairingCode(ctx, []byte("K7QD-2M9X"), t0.Add(time.Minute), "", t0); err == nil {
		t.Error("raw code accepted")
	}
	s.AddPairingCode(ctx, hash("A"), t0.Add(time.Minute), "", t0)
	if err := s.PairDevice(ctx, hash("A"), t0, device("dv_1", t0), []byte("raw-token"), paired("dv_1", t0)); err == nil {
		t.Error("raw token accepted")
	}
	for _, q := range []string{
		`INSERT INTO devices (id, name, token_hash, created_at, last_seen) VALUES ('dv_9', 'x', 'raw-token-raw-token-raw-token-32', 0, 0)`,
		`INSERT INTO devices (id, name, token_hash, created_at, last_seen) VALUES ('dv_9', 'x', x'00', 0, 0)`,
		`INSERT INTO pairing_codes (code_hash, expires_at) VALUES ('K7QD-2M9X', 0)`,
	} {
		if _, err := s.db.Exec(q); err == nil {
			t.Errorf("%s: allowed", q)
		}
	}
}

func TestRevokeDevice(t *testing.T) {
	s := newStore(t)
	s.AddPairingCode(ctx, hash("A"), t0.Add(time.Minute), "", t0)
	s.PairDevice(ctx, hash("A"), t0, device("dv_1", t0), hash("t1"), paired("dv_1", t0))
	revokedRec := json.RawMessage(`{"device":"dv_1"}`)
	if err := s.RevokeDevice(ctx, "dv_1", t0.Add(time.Hour), revokedRec); err != nil {
		t.Fatal(err)
	}
	d, err := s.DeviceByTokenHash(ctx, hash("t1"))
	if err != nil || d.RevokedAt == nil || !d.RevokedAt.Equal(t0.Add(time.Hour)) {
		t.Errorf("revoked device %+v, %v", d, err)
	}
	if err := s.RevokeDevice(ctx, "dv_1", t0.Add(2*time.Hour), revokedRec); err != nil {
		t.Errorf("second revoke: %v", err)
	}
	if err := s.RevokeDevice(ctx, "dv_9", t0, revokedRec); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown device: %v", err)
	}
	if err := s.RevokeDevice(ctx, "dv_1", t0, json.RawMessage("nope")); err != nil {
		t.Errorf("revoking a revoked device: %v", err)
	}
	evs := all(t, s)
	if len(evs) != 2 || evs[1].Type != domain.ServerDeviceRevoked || evs[1].Source != domain.SourceServer || evs[1].Agent != "" ||
		evs[1].Turn != "" || !evs[1].At.Equal(t0.Add(time.Hour)) || string(evs[1].Payload) != `{"device":"dv_1"}` {
		t.Errorf("records %+v, want paired then one revoked", evs)
	}
	if d, _ := s.DeviceByTokenHash(ctx, hash("t1")); !d.RevokedAt.Equal(t0.Add(time.Hour)) {
		t.Errorf("second revoke moved revoked_at to %v", d.RevokedAt)
	}
	if _, err := s.DeviceByTokenHash(ctx, hash("nope")); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown token: %v", err)
	}
}

func TestListAndTouchDevices(t *testing.T) {
	s := newStore(t)
	for i, id := range []domain.DeviceID{"dv_b", "dv_a"} {
		at := t0.Add(time.Duration(i) * time.Minute)
		code := hash(string(id))
		s.AddPairingCode(ctx, code, at.Add(time.Minute), "", at)
		if err := s.PairDevice(ctx, code, at, device(id, at), hash("t"+string(id)), paired(id, at)); err != nil {
			t.Fatal(err)
		}
	}
	s.RevokeDevice(ctx, "dv_b", t0.Add(time.Hour), json.RawMessage(`{}`))
	if err := s.TouchDevice(ctx, "dv_a", t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.TouchDevice(ctx, "dv_a", t0.Add(2*time.Hour)) // never backwards
	ds, err := s.ListDevices(ctx)
	if err != nil || len(ds) != 2 || ds[0].ID != "dv_b" || ds[0].RevokedAt == nil || ds[1].ID != "dv_a" || !ds[1].LastSeen.Equal(t0.Add(3*time.Hour)) {
		t.Errorf("devices %+v, %v", ds, err)
	}
}

// Every write checks its times before turning them into nanoseconds.
func TestTimesOutOfRangeAreRefused(t *testing.T) {
	s := newStore(t)
	s.AddPairingCode(ctx, hash("A"), t0.Add(time.Minute), "", t0)
	s.PairDevice(ctx, hash("A"), t0, device("dv_1", t0), hash("t1"), paired("dv_1", t0))
	late := time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.TouchDevice(ctx, "dv_1", late); err == nil {
		t.Error("touch in 2500 accepted")
	}
	if err := s.RevokeDevice(ctx, "dv_1", late, json.RawMessage(`{}`)); err == nil {
		t.Error("revoke in 2500 accepted")
	}
	if err := s.AddPairingCode(ctx, hash("B"), late, "", t0); err == nil {
		t.Error("code expiring in 2500 accepted")
	}
	if d, _ := s.DeviceByTokenHash(ctx, hash("t1")); d.RevokedAt != nil || !d.LastSeen.Equal(t0) {
		t.Errorf("device changed: %+v", d)
	}
	// A failed revoke wrote nothing, and a bad payload aborts a good revoke.
	if err := s.RevokeDevice(ctx, "dv_1", t0, json.RawMessage("null")); err == nil {
		t.Error("revoke with a null payload accepted")
	}
	if err := s.RevokeDevice(ctx, "dv_1", t0, json.RawMessage("{")); err == nil {
		t.Error("revoke with a payload that is not JSON accepted")
	}
	if d, _ := s.DeviceByTokenHash(ctx, hash("t1")); d.RevokedAt != nil || len(all(t, s)) != 1 {
		t.Errorf("revoke left state behind: %+v", d)
	}
}
