package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/popododo0720/factory/internal/jsonin"
	"github.com/popododo0720/factory/proto/api"
)

func loginAdd(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("login add")
	harness := fs.String("harness", "", "")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err != nil {
		return err
	}
	if pos[0] == "" {
		return fmt.Errorf("%w: an empty login group", errUsage)
	}
	if *harness == "" {
		return fmt.Errorf("%w: --harness is required", errUsage)
	}
	if err := texts("group", pos[0], "--harness", *harness); err != nil {
		return err
	}
	req := api.CreateLoginRequest{Harness: *harness, Group: pos[0]}
	var l api.Login
	if err := cl.call(ctx, "POST", "/api/v1/logins", req, http.StatusCreated, &l, func() bool {
		return validLogin(l) && strings.HasPrefix(l.ID, api.LoginIDPrefix) &&
			l.Harness == req.Harness && l.Group == req.Group && l.State.Type == api.LoginNeedsHuman
	}); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, l)
	}
	_, err = fmt.Fprintf(e.stdout, "%s  %s/%s  state %s\n", l.ID, cell(l.Harness), cell(l.Group), l.State.Type)
	return err
}

func loginList(ctx context.Context, e env, cl *client, args []string) error {
	asJSON, err := noArgs("login ls", args)
	if err != nil {
		return err
	}
	var out api.LoginList
	if err := cl.call(ctx, "GET", "/api/v1/logins", nil, http.StatusOK, &out, func() bool {
		if out.Logins == nil {
			return false
		}
		for _, l := range out.Logins {
			if !validLogin(l) {
				return false
			}
		}
		return true
	}); err != nil {
		return err
	}
	if asJSON {
		return printJSON(e.stdout, out)
	}
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tHARNESS\tGROUP\tSTATE\tDETAIL")
	for _, l := range out.Logins {
		detail := ""
		switch l.State.Type {
		case api.LoginReady:
			if l.State.ValidUntil != nil {
				detail = "until " + stamp(*l.State.ValidUntil)
			}
		case api.LoginCooling:
			if l.State.Until != nil {
				detail = "until " + stamp(*l.State.Until)
			}
		case api.LoginNeedsHuman:
			detail = cell(l.State.Why)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", l.ID, cell(l.Harness), cell(l.Group), l.State.Type, detail)
	}
	tw.Flush()
	_, err = io.WriteString(e.stdout, b.String())
	return err
}

func loginRemove(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("login rm")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err == nil && pos[0] == "" {
		err = fmt.Errorf("%w: an empty login id", errUsage)
	}
	if err != nil {
		return err
	}
	if err := texts("login id", pos[0]); err != nil {
		return err
	}
	if err := cl.call(ctx, "DELETE", "/api/v1/logins/"+url.PathEscape(pos[0]), nil, http.StatusNoContent, nil, nil); err != nil {
		return err
	}
	if *asJSON {
		return nil
	}
	_, err = fmt.Fprintf(e.stdout, "removed %s\n", pos[0])
	return err
}

func loginPush(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("login push")
	vuStr := fs.String("valid-until", "", "")
	filePath := fs.String("file", "", "")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err != nil {
		return err
	}
	if pos[0] == "" {
		return fmt.Errorf("%w: an empty login id", errUsage)
	}
	if *vuStr == "" {
		return fmt.Errorf("%w: --valid-until is required", errUsage)
	}
	vu, err := time.Parse(time.RFC3339, *vuStr)
	if err != nil {
		return fmt.Errorf("%w: --valid-until must be RFC3339", errUsage)
	}
	if err := texts("login id", pos[0]); err != nil {
		return err
	}

	var raw []byte
	if *filePath != "" {
		raw, err = os.ReadFile(*filePath)
	} else {
		raw, err = io.ReadAll(io.LimitReader(e.stdin, 1<<20))
	}
	if err != nil {
		return fmt.Errorf("%w: reading credential: %v", errUsage, err)
	}
	if _, err := jsonin.Object(raw); err != nil {
		return fmt.Errorf("%w: credential must be one JSON object: %v", errUsage, err)
	}

	req := api.SetCredentialRequest{Credential: raw, ValidUntil: vu.UTC()}
	var out api.Login
	path := "/api/v1/logins/" + url.PathEscape(pos[0]) + "/credential"
	if err := cl.call(ctx, "POST", path, req, http.StatusOK, &out, func() bool {
		return validLogin(out) && out.ID == pos[0] &&
			(out.State.Type == api.LoginReady || out.State.Type == api.LoginCooling)
	}); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, out)
	}
	_, err = fmt.Fprintf(e.stdout, "%s  state %s\n", out.ID, out.State.Type)
	return err
}

func validLogin(l api.Login) bool {
	if l.ID == "" || l.Harness == "" || l.Group == "" || l.CreatedAt.IsZero() {
		return false
	}
	switch l.State.Type {
	case api.LoginReady:
		return l.State.ValidUntil != nil
	case api.LoginCooling:
		return l.State.Until != nil
	case api.LoginNeedsHuman:
		return true
	}
	return false
}
