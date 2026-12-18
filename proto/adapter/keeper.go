package adapter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

func CheckKeeperLine(raw []byte) (KeeperLine, error) {
	if len(raw) > MaxLineBytes {
		return KeeperLine{}, fmt.Errorf("keeper line longer than %d bytes", MaxLineBytes)
	}
	raw = bytes.Trim(raw, " \t\r")
	var fields map[string]json.RawMessage
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) || json.Unmarshal(raw, &fields) != nil {
		return KeeperLine{}, fmt.Errorf("keeper line must be one JSON object")
	}
	if !utf8.Valid(raw) {
		return KeeperLine{}, fmt.Errorf("keeper line is not valid UTF-8")
	}
	if k := twiceKey(raw); k != "" {
		return KeeperLine{}, fmt.Errorf("keeper line names key %q twice", k)
	}
	var typ string
	if rawTyp, ok := fields["type"]; !ok || json.Unmarshal(rawTyp, &typ) != nil {
		return KeeperLine{}, fmt.Errorf("keeper line missing string type")
	}
	var kl KeeperLine
	switch typ {
	case KeeperCredential:
		for k := range fields {
			if k != "type" && k != "credential" && k != "valid_until" {
				return KeeperLine{}, fmt.Errorf("credential line has unknown field %q", k)
			}
		}
		cred, ok := fields["credential"]
		if !ok || len(bytes.TrimSpace(cred)) == 0 {
			return KeeperLine{}, fmt.Errorf("credential line missing credential")
		}
		var validUntil string
		vuRaw, ok := fields["valid_until"]
		if !ok || len(vuRaw) == 0 || vuRaw[0] != '"' || json.Unmarshal(vuRaw, &validUntil) != nil {
			return KeeperLine{}, fmt.Errorf("credential line missing string valid_until")
		}
		if _, err := time.Parse(time.RFC3339, validUntil); err != nil {
			return KeeperLine{}, fmt.Errorf("credential line invalid RFC3339 valid_until: %w", err)
		}
		if err := json.Unmarshal(raw, &kl); err != nil {
			return KeeperLine{}, err
		}
		return kl, nil

	case KeeperNeedsLogin:
		for k := range fields {
			if k != "type" && k != "why" {
				return KeeperLine{}, fmt.Errorf("needs_login line has unknown field %q", k)
			}
		}
		if rawWhy, ok := fields["why"]; ok {
			var why string
			if len(rawWhy) == 0 || rawWhy[0] != '"' || json.Unmarshal(rawWhy, &why) != nil {
				return KeeperLine{}, fmt.Errorf("needs_login why must be a string")
			}
		}
		if err := json.Unmarshal(raw, &kl); err != nil {
			return KeeperLine{}, err
		}
		return kl, nil

	default:
		return KeeperLine{}, fmt.Errorf("unknown keeper line type %q", strings.TrimSpace(typ))
	}
}
