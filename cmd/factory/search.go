package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/popododo0720/factory/proto/api"
)

func searchRecordsCLI(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("search")
	agentRef := fs.String("agent", "", "filter to agent")
	subtree := fs.Bool("subtree", false, "include subtree below --agent")
	types := fs.String("types", "", "record types, comma separated")
	limit := fs.Int("limit", 0, "maximum hits (1..200)")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err != nil {
		return err
	}
	queryStr := strings.TrimSpace(pos[0])
	if queryStr == "" {
		return fmt.Errorf("%w: query cannot be empty", errUsage)
	}
	var agentSet, typesSet, limitSet bool
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "agent":
			agentSet = true
		case "types":
			typesSet = true
		case "limit":
			limitSet = true
		}
	})
	if agentSet && strings.TrimSpace(*agentRef) == "" {
		return fmt.Errorf("%w: --agent cannot be empty", errUsage)
	}
	if *subtree && *agentRef == "" {
		return fmt.Errorf("%w: --subtree requires --agent", errUsage)
	}
	if limitSet && (*limit < 1 || *limit > 200) {
		return fmt.Errorf("%w: --limit must be 1..200", errUsage)
	}

	q := url.Values{"q": {pos[0]}}
	if *agentRef != "" {
		ag, err := resolveAgent(ctx, cl, *agentRef)
		if err != nil {
			return err
		}
		q.Set("agent", ag.ID)
		if *subtree {
			q.Set("subtree", "true")
		}
	}
	if typesSet {
		q.Set("types", *types)
	}
	if limitSet {
		q.Set("limit", strconv.Itoa(*limit))
	}

	var res api.RecordSearchPage
	if err := cl.call(ctx, "GET", "/api/v1/records/search?"+q.Encode(), nil, http.StatusOK, &res, func() bool {
		return res.Hits != nil
	}); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, res)
	}
	if len(res.Hits) == 0 {
		_, err := fmt.Fprintln(e.stdout, "no matches")
		return err
	}
	for _, hit := range res.Hits {
		line := strings.Join(strings.Fields(hit.Snippet), " ")
		if _, err := fmt.Fprintf(e.stdout, "#%d\t%s\t%s\t%s\t%s\n",
			hit.Record.ID, hit.Record.At.UTC().Format(time.RFC3339), cell(hit.Record.Agent), cell(hit.Record.Type), line); err != nil {
			return err
		}
	}
	return nil
}

func handoffCLI(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("handoff")
	session := fs.String("session", "", "specific session id")
	maxBytes := fs.Int("max-bytes", 0, "summary max bytes (256..32768)")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err != nil {
		return err
	}
	if pos[0] == "" {
		return fmt.Errorf("%w: agent cannot be empty", errUsage)
	}
	var sessionSet, maxSet bool
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "session":
			sessionSet = true
		case "max-bytes":
			maxSet = true
		}
	})
	if sessionSet && strings.TrimSpace(*session) == "" {
		return fmt.Errorf("%w: --session cannot be empty", errUsage)
	}
	if maxSet && (*maxBytes < 256 || *maxBytes > 32768) {
		return fmt.Errorf("%w: --max-bytes must be 256..32768", errUsage)
	}

	ag, err := resolveAgent(ctx, cl, pos[0])
	if err != nil {
		return err
	}
	q := url.Values{}
	if sessionSet {
		q.Set("session", *session)
	}
	if maxSet {
		q.Set("max_bytes", strconv.Itoa(*maxBytes))
	}
	path := "/api/v1/agents/" + url.PathEscape(ag.ID) + "/handoff"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}

	var res api.SessionHandoff
	if err := cl.call(ctx, "GET", path, nil, http.StatusOK, &res, func() bool {
		return res.Agent == ag.ID && res.Items != nil
	}); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, res)
	}
	if res.Turns == 0 {
		_, err := fmt.Fprintln(e.stdout, "no prior session")
		return err
	}
	_, err = fmt.Fprintln(e.stdout, res.Summary)
	return err
}
