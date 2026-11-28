// Package towire turns domain values into proto/api wire values. Pure.
//
// SKETCH: new leaf package internal/towire. Imports only the standard
// library, internal/domain and proto/api (archtest rule).
//
// Why it exists: the store writes turn_state records on its own, inside
// transactions that no code of internal/api takes part in (a turn_end
// arriving on the runner port, a plan being applied). It needs the wire shape
// of a TurnState, and internal/api imports the store, so the converter cannot
// live there. Outbound conversion (domain -> wire) is here, once. Inbound
// (wire -> domain, with the request checks) stays in internal/api.
package towire

import (
	"github.com/popododo0720/factory/internal/domain"
	api "github.com/popododo0720/factory/proto/api"
)

// api.TurnState does not exist yet: plan B adds it to proto/api.
func TurnState(s domain.TurnState) api.TurnState { panic("not implemented") }

func Principal(p domain.Principal) api.Principal { panic("not implemented") } // moves here from internal/api
