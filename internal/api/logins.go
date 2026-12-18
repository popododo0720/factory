package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/jsonin"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"
)

const keeperTokenPrefix = "kt_"

func (s *Service) CreateLogin(ctx context.Context, by domain.Principal, req wire.CreateLoginRequest) (wire.Login, error) {
	if _, _, err := callerPrincipal(by); err != nil {
		return wire.Login{}, err
	}
	if !domain.CanManageLogins(by) {
		return wire.Login{}, refuse(wire.ErrForbidden, "only a human may manage logins")
	}
	if req.Harness == "" || !utf8.ValidString(req.Harness) {
		return wire.Login{}, invalid("harness: want a harness name")
	}
	if len(s.rules.Harnesses) > 0 && !s.rules.Harnesses[domain.HarnessName(req.Harness)] {
		return wire.Login{}, &Error{Code: wire.ErrRefused, Reason: string(domain.RefuseUnknownHarness), Message: "harness is not registered"}
	}
	if _, err := checkLoginGroup(req.Group); err != nil {
		return wire.Login{}, err
	}
	rnd, err := s.randomText(10)
	if err != nil {
		return wire.Login{}, err
	}
	id := domain.LoginID(wire.LoginIDPrefix + rnd)
	l := domain.Login{
		ID:      id,
		Harness: domain.HarnessName(req.Harness),
		Group:   req.Group,
		State:   domain.ApplyKeeperNeedsLogin("needs login"),
	}
	payload, err := towire.JSON(wire.LoginAddedPayload{
		Login:   string(id),
		Harness: req.Harness,
		Group:   req.Group,
		By:      towire.Principal(by),
	})
	if err != nil {
		return wire.Login{}, err
	}
	rec, err := s.st.CreateLogin(ctx, s.now(), l, payload)
	if err != nil {
		return wire.Login{}, err
	}
	return towire.Login(rec.Login, rec.CreatedAt)
}

func (s *Service) ListLogins(ctx context.Context, by domain.Principal) (wire.LoginList, error) {
	if _, _, err := callerPrincipal(by); err != nil {
		return wire.LoginList{}, err
	}
	if !domain.CanManageLogins(by) {
		return wire.LoginList{}, refuse(wire.ErrForbidden, "only a human may manage logins")
	}
	recs, err := s.st.Logins(ctx)
	if err != nil {
		return wire.LoginList{}, err
	}
	out := make([]wire.Login, 0, len(recs))
	for _, rec := range recs {
		wl, err := towire.Login(rec.Login, rec.CreatedAt)
		if err != nil {
			return wire.LoginList{}, err
		}
		out = append(out, wl)
	}
	return wire.LoginList{Logins: out}, nil
}

func (s *Service) GetLogin(ctx context.Context, by domain.Principal, id domain.LoginID) (wire.Login, error) {
	if _, _, err := callerPrincipal(by); err != nil {
		return wire.Login{}, err
	}
	if !domain.CanManageLogins(by) {
		return wire.Login{}, refuse(wire.ErrForbidden, "only a human may manage logins")
	}
	rec, err := s.st.Login(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return wire.Login{}, refuse(wire.ErrNotFound, "no such login")
	}
	if err != nil {
		return wire.Login{}, err
	}
	return towire.Login(rec.Login, rec.CreatedAt)
}

func (s *Service) DeleteLogin(ctx context.Context, by domain.Principal, id domain.LoginID) error {
	if _, _, err := callerPrincipal(by); err != nil {
		return err
	}
	if !domain.CanManageLogins(by) {
		return refuse(wire.ErrForbidden, "only a human may manage logins")
	}
	payload, err := towire.JSON(wire.LoginDeletedPayload{
		Login: string(id),
		By:    towire.Principal(by),
	})
	if err != nil {
		return err
	}
	err = s.st.DeleteLogin(ctx, s.now(), id, payload)
	if errors.Is(err, store.ErrNotFound) {
		return refuse(wire.ErrNotFound, "no such login")
	}
	return err
}

func (s *Service) SetLoginCredential(ctx context.Context, by domain.Principal, id domain.LoginID, req wire.SetCredentialRequest) (wire.Login, error) {
	if _, _, err := callerPrincipal(by); err != nil {
		return wire.Login{}, err
	}
	if !domain.CanManageLogins(by) {
		return wire.Login{}, refuse(wire.ErrForbidden, "only a human may manage logins")
	}
	if len(req.Credential) == 0 {
		return wire.Login{}, invalid("credential: want one JSON object")
	}
	if _, err := jsonin.Object(req.Credential); err != nil {
		return wire.Login{}, invalid("credential: want one JSON object: " + err.Error())
	}
	if req.ValidUntil.IsZero() {
		return wire.Login{}, invalid("valid_until: want an RFC3339 timestamp")
	}
	rec, err := s.st.SetLoginCredential(ctx, s.now(), id, req.Credential, req.ValidUntil.UTC())
	switch {
	case errors.Is(err, store.ErrNotFound):
		return wire.Login{}, refuse(wire.ErrNotFound, "no such login")
	case errors.Is(err, store.ErrExpiredCredential):
		return wire.Login{}, invalid("valid_until must be in the future")
	case err != nil:
		return wire.Login{}, err
	}
	return towire.Login(rec.Login, rec.CreatedAt)
}

func (s *Service) NewKeeperToken(ctx context.Context, id domain.LoginID) (string, error) {
	rnd, err := s.randomText(32)
	if err != nil {
		return "", err
	}
	tok := keeperTokenPrefix + rnd
	if err := s.st.SetKeeperToken(ctx, id, hashOf(tok)); err != nil {
		return "", err
	}
	return tok, nil
}

func (s *Service) LoginOfKeeper(ctx context.Context, bearer string) (domain.Login, error) {
	unauth := refuse(wire.ErrUnauthenticated, "no valid token")
	if !strings.HasPrefix(bearer, keeperTokenPrefix) {
		return domain.Login{}, unauth
	}
	l, err := s.st.LoginByKeeperTokenHash(ctx, hashOf(bearer))
	if errors.Is(err, store.ErrNotFound) {
		return domain.Login{}, unauth
	}
	return l, err
}

func checkLoginGroup(group string) (string, error) {
	if !utf8.ValidString(group) {
		return "", invalid("group: not UTF-8")
	}
	n := utf8.RuneCountInString(group)
	if n == 0 || n > maxAgentName {
		return "", invalid("group: 1 to 64 characters")
	}
	for _, r := range group {
		if r < 0x20 || r == 0x7f {
			return "", invalid("group: no control characters")
		}
	}
	if strings.TrimSpace(group) != group {
		return "", invalid("group: no leading or trailing spaces")
	}
	return group, nil
}

func (h *handler) createLogin(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, r, refuse(wire.ErrInvalid, "body: more than 64 KiB, or unreadable"))
		return
	}
	fields, err := jsonin.Object(body)
	if err != nil {
		writeError(w, r, invalid("body: want one JSON object: "+err.Error()))
		return
	}
	for k := range fields {
		if k != "harness" && k != "group" {
			writeError(w, r, invalid("body: unknown field"))
			return
		}
	}
	harness, err := str(fields["harness"], "harness")
	if err != nil {
		writeError(w, r, err)
		return
	}
	group, err := str(fields["group"], "group")
	if err != nil {
		writeError(w, r, err)
		return
	}
	out, err := h.svc.CreateLogin(r.Context(), by, wire.CreateLoginRequest{Harness: harness, Group: group})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (h *handler) listLogins(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	out, err := h.svc.ListLogins(r.Context(), by)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) getLogin(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	out, err := h.svc.GetLogin(r.Context(), by, domain.LoginID(r.PathValue("id")))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) deleteLogin(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	if err := h.svc.DeleteLogin(r.Context(), by, domain.LoginID(r.PathValue("id"))); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) setLoginCredential(w http.ResponseWriter, r *http.Request) {
	by, ok := h.principal(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, r, refuse(wire.ErrInvalid, "body: more than 64 KiB, or unreadable"))
		return
	}
	fields, err := jsonin.Object(body)
	if err != nil {
		writeError(w, r, invalid("body: want one JSON object: "+err.Error()))
		return
	}
	for k := range fields {
		if k != "credential" && k != "valid_until" {
			writeError(w, r, invalid("body: unknown field"))
			return
		}
	}
	credRaw, ok := fields["credential"]
	if !ok || len(credRaw) == 0 {
		writeError(w, r, invalid("credential: want one JSON object"))
		return
	}
	vuStr, err := str(fields["valid_until"], "valid_until")
	if err != nil {
		writeError(w, r, err)
		return
	}
	vu, err := time.Parse(time.RFC3339, vuStr)
	if err != nil {
		writeError(w, r, invalid("valid_until: want an RFC3339 timestamp"))
		return
	}
	out, err := h.svc.SetLoginCredential(r.Context(), by, domain.LoginID(r.PathValue("id")), wire.SetCredentialRequest{
		Credential: credRaw,
		ValidUntil: vu,
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	writeJSON(w, http.StatusOK, out)
}
