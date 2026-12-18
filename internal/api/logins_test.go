package api

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	wire "github.com/popododo0720/factory/proto/api"
)

func TestLoginHTTPCRUDAndAuthz(t *testing.T) {
	f := newFixture(t)
	_, devTok, by := f.first(t, "laptop")
	c := f.serve(t)

	ag, err := f.svc.Spawn(ctx, by, domain.SpawnRequest{
		Name: "worker", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.AlwaysOn},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, podTok, err := f.svc.NewPodRun(ctx, ag.ID, "pi:1")
	if err != nil {
		t.Fatal(err)
	}

	failure(t, c.do("POST", "/api/v1/logins", `{"harness":"unknown","group":"claude"}`, bearer(devTok)...), http.StatusConflict, wire.ErrRefused)
	failure(t, c.do("POST", "/api/v1/logins", `{"harness":"pi","group":"claude","extra":1}`, bearer(devTok)...), http.StatusBadRequest, wire.ErrInvalid)
	failure(t, c.do("POST", "/api/v1/logins", `{"harness":"pi","group":"  "}`, bearer(devTok)...), http.StatusBadRequest, wire.ErrInvalid)

	var created wire.Login
	read(t, c.do("POST", "/api/v1/logins", `{"harness":"pi","group":"claude-max"}`, bearer(devTok)...), http.StatusCreated, &created)
	if !strings.HasPrefix(created.ID, wire.LoginIDPrefix) || created.Harness != "pi" || created.Group != "claude-max" || created.State.Type != wire.LoginNeedsHuman {
		t.Fatalf("created login = %+v", created)
	}

	failure(t, c.do("POST", "/api/v1/logins", `{"harness":"pi","group":"claude"}`, bearer(podTok)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("GET", "/api/v1/logins", "", bearer(podTok)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("GET", "/api/v1/logins/"+created.ID, "", bearer(podTok)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("DELETE", "/api/v1/logins/"+created.ID, "", bearer(podTok)...), http.StatusForbidden, wire.ErrForbidden)
	failure(t, c.do("POST", "/api/v1/logins/"+created.ID+"/credential", `{"credential":{"t":"x"},"valid_until":"2099-01-01T00:00:00Z"}`, bearer(podTok)...), http.StatusForbidden, wire.ErrForbidden)

	var list wire.LoginList
	read(t, c.do("GET", "/api/v1/logins", "", bearer(devTok)...), http.StatusOK, &list)
	if len(list.Logins) != 1 || list.Logins[0].ID != created.ID {
		t.Fatalf("list = %+v", list)
	}

	var got wire.Login
	read(t, c.do("GET", "/api/v1/logins/"+created.ID, "", bearer(devTok)...), http.StatusOK, &got)
	if got.ID != created.ID {
		t.Fatalf("get = %+v", got)
	}

	past := f.clk.now().Add(-time.Minute).Format(time.RFC3339)
	failure(t, c.do("POST", "/api/v1/logins/"+created.ID+"/credential", `{"credential":{"secret":"topsecret_tok"},"valid_until":"`+past+`"}`, bearer(devTok)...), http.StatusBadRequest, wire.ErrInvalid)
	failure(t, c.do("POST", "/api/v1/logins/"+created.ID+"/credential", `{"credential":"not-obj","valid_until":"2099-01-01T00:00:00Z"}`, bearer(devTok)...), http.StatusBadRequest, wire.ErrInvalid)

	vu := f.clk.now().Add(time.Hour).Format(time.RFC3339)
	resp := c.do("POST", "/api/v1/logins/"+created.ID+"/credential", `{"credential":{"secret":"topsecret_tok"},"valid_until":"`+vu+`"}`, bearer(devTok)...)
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", resp.Header.Get("Cache-Control"))
	}
	var updated wire.Login
	read(t, resp, http.StatusOK, &updated)
	if updated.State.Type != wire.LoginReady {
		t.Fatalf("updated state = %+v", updated.State)
	}

	recsResp := c.do("GET", "/api/v1/records", "", bearer(devTok)...)
	rawRecs, _ := io.ReadAll(recsResp.Body)
	if strings.Contains(string(rawRecs), "topsecret_tok") {
		t.Fatalf("credential leaked into /api/v1/records: %s", rawRecs)
	}

	kt, err := f.svc.NewKeeperToken(ctx, domain.LoginID(created.ID))
	if err != nil {
		t.Fatal(err)
	}
	kl, err := f.svc.LoginOfKeeper(ctx, kt)
	if err != nil || string(kl.ID) != created.ID {
		t.Fatalf("LoginOfKeeper = (%+v, %v)", kl, err)
	}
	if _, err := f.svc.LoginOfKeeper(ctx, podTok); err == nil {
		t.Fatal("pod token accepted by LoginOfKeeper")
	}
	if _, err := f.svc.Authenticate(ctx, kt); err == nil {
		t.Fatal("keeper token accepted by API Authenticate")
	}

	delResp := c.do("DELETE", "/api/v1/logins/"+created.ID, "", bearer(devTok)...)
	read(t, delResp, http.StatusNoContent, nil)
	failure(t, c.do("GET", "/api/v1/logins/"+created.ID, "", bearer(devTok)...), http.StatusNotFound, wire.ErrNotFound)
	if _, err := f.svc.LoginOfKeeper(ctx, kt); err == nil {
		t.Fatal("deleted login's keeper token still valid")
	}
}
