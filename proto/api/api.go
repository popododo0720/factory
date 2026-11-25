// Package api holds the wire types of the public HTTP API: plain data with
// JSON tags, nothing else. It imports only the standard library and is what
// the CLI and any Go client import.
//
// Within /api/v1 fields are only ever added; a client ignores fields and
// record types it does not know.
//
// A closed type is ONE flat struct with a "type" tag (Principal below): Go
// cannot decode into an interface field. internal/domain has no JSON of its
// own; internal/api converts in both directions and checks requests there.
// Ids are plain strings here.
//
// This first part has what pairing and devices need (rationale 4-7).
package api

import "time"

// ---- Principal on the wire -------------------------------------------------------
//
//	{"type": "user", "device": "dv_01"}   a human, through that device
//	{"type": "user"}                      the human as an addressee: Approval.Approver
//	{"type": "agent", "agent": "ag_12"}
//	{"type": "system"}                    the server itself
//
// Ids only, no names: a client resolves them with GetAgent (answers for
// deleted agents too) and ListDevices (lists revoked devices too). A client
// knows its own device id from Pair, which is how it renders "me".
//
// A Principal read from JSON is data. It never carries authority: only
// Authenticate makes a domain.Principal, and the zero domain.Principal is
// nobody.
type Principal struct {
	Type   string `json:"type"` // PrincipalUser | PrincipalAgent | PrincipalSystem
	Device string `json:"device,omitempty"`
	Agent  string `json:"agent,omitempty"`
}

const (
	PrincipalUser   = "user"
	PrincipalAgent  = "agent"
	PrincipalSystem = "system"
)

// ---- Devices -----------------------------------------------------------------------

// Device is one paired client: a CLI install, a desktop app, a phone.
// ListDevices lists revoked devices too.
type Device struct {
	ID        string     `json:"id"`   // "dv_…"
	Name      string     `json:"name"` // chosen at pairing: "laptop cli", "phone"
	CreatedAt time.Time  `json:"created_at"`
	LastSeen  time.Time  `json:"last_seen"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// ---- Record payloads ---------------------------------------------------------------

// Server record types this part writes. Their payloads follow.
const (
	RecordDevicePaired  = "device_paired"
	RecordDeviceRevoked = "device_revoked"
)

// DevicePairedPayload is the payload of device_paired. The record has no
// agent. Never the token or the code.
type DevicePairedPayload struct {
	Device string     `json:"device"`
	Name   string     `json:"name"`
	By     *Principal `json:"by,omitempty"` // who issued the code; absent for a `factoryd pair` code
}

// DeviceRevokedPayload is the payload of device_revoked. The record has no
// agent.
type DeviceRevokedPayload struct {
	Device string    `json:"device"`
	By     Principal `json:"by"`
}

// ---- Errors ------------------------------------------------------------------------

// ErrorResponse is the body of every failed call:
//
//	{"error": {"code": "…", "message": "…", "reason": "…", "retry_after_s": 30}}
type ErrorResponse struct {
	Error Error `json:"error"`
}

// Error: code is closed (ErrorCode). message is English, for logs; a client
// shows its own text per code. reason is set with ErrRefused (a refuse reason,
// or "one_task_target" for a Send to a disposable agent); retry_after_s with
// ErrPairingLocked: the time left, rounded UP to whole seconds, so it is
// always at least 1 and never omitted.
type Error struct {
	Code        ErrorCode `json:"code"`
	Message     string    `json:"message"`
	Reason      string    `json:"reason,omitempty"`
	RetryAfterS int64     `json:"retry_after_s,omitempty"`
}

// ErrorCode is the closed list of error codes.
type ErrorCode string

const (
	ErrUnauthenticated ErrorCode = "unauthenticated" // no token, unknown or revoked: back to the connect screen
	ErrForbidden       ErrorCode = "forbidden"       // the rules say this principal may not
	ErrNotFound        ErrorCode = "not_found"
	ErrInvalid         ErrorCode = "invalid" // malformed request; message names the field
	ErrRefused         ErrorCode = "refused" // a rule turned it down; see reason
	// ErrPairingCode: the code is wrong, expired or already used. Not told
	// apart, on purpose: the server keeps only hashes of live codes, and a
	// guesser learns nothing.
	ErrPairingCode   ErrorCode = "pairing_code_invalid"
	ErrPairingLocked ErrorCode = "pairing_locked" // too many wrong codes server-wide
	ErrUnavailable   ErrorCode = "unavailable"    // starting or shutting down; try again
)

// ErrorCodes returns every ErrorCode, in a new slice.
func ErrorCodes() []ErrorCode {
	return []ErrorCode{
		ErrUnauthenticated, ErrForbidden, ErrNotFound, ErrInvalid, ErrRefused,
		ErrPairingCode, ErrPairingLocked, ErrUnavailable,
	}
}
