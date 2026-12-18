package adapter

import "testing"

func TestCheckKeeperLine(t *testing.T) {
	validCred := []byte(`{"type":"credential","credential":{"access_token":"abc"},"valid_until":"2026-12-18T18:00:00Z"}`)
	kl, err := CheckKeeperLine(validCred)
	if err != nil || kl.Type != KeeperCredential || kl.ValidUntil != "2026-12-18T18:00:00Z" || len(kl.Credential) == 0 {
		t.Fatalf("valid credential: %+v err=%v", kl, err)
	}
	validNeeds := []byte(`{"type":"needs_login","why":"expired refresh"}`)
	kl, err = CheckKeeperLine(validNeeds)
	if err != nil || kl.Type != KeeperNeedsLogin || kl.Why != "expired refresh" {
		t.Fatalf("valid needs_login: %+v err=%v", kl, err)
	}
	if kl, err := CheckKeeperLine([]byte(`{"type":"needs_login"}`)); err != nil || kl.Type != KeeperNeedsLogin {
		t.Fatalf("minimal needs_login: %+v err=%v", kl, err)
	}

	for _, bad := range []string{
		``,
		`not json`,
		`{"type":"credential","credential":"tok"}`,
		`{"type":"credential","credential":{"a":1},"valid_until":"not-time"}`,
		`{"type":"credential","credential":{"a":1},"valid_until":"2026-12-18T18:00:00Z","extra":1}`,
		`{"type":"credential","credential":{"a":1},"credential":{"a":2},"valid_until":"2026-12-18T18:00:00Z"}`,
		`{"type":"needs_login","why":null}`,
		`{"type":"needs_login","extra":"x"}`,
		`{"type":"other"}`,
	} {
		if _, err := CheckKeeperLine([]byte(bad)); err == nil {
			t.Errorf("expected error for %s", bad)
		}
	}
}
