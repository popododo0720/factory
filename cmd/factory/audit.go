package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/popododo0720/factory/proto/api"
)

// auditPage is how many records one GET /records asks for: the API's most.
const auditPage = 500

// audit [<agent>] [--subtree] [--types a,b] [--after N] [--json]
//
// Every record the caller may see (the agent's, with --subtree those below
// it too), oldest first, from the first (or after N) to the end the server
// gives (RecordPage.End): it ends on a live server. One line a record:
// recordLine, or with --json the Record as the API sends it. It only
// reads: when a page gets no answer (4), what was printed stands, and
// stderr says where to go on (--after).
func audit(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("audit")
	subtree := fs.Bool("subtree", false, "the agent and every agent below it")
	types := fs.String("types", "", "record types, comma separated")
	after := fs.Int64("after", 0, "read the records with an id above it")
	pos, err := parse(fs, args)
	switch {
	case err != nil:
		return err
	case len(pos) > 1:
		return fmt.Errorf("%w: %d arguments, want an agent or none", errUsage, len(pos))
	case len(pos) == 1 && pos[0] == "":
		return fmt.Errorf("%w: an empty agent", errUsage)
	case *subtree && len(pos) == 0:
		return fmt.Errorf("%w: --subtree needs an agent", errUsage)
	case *after < 0:
		return fmt.Errorf("%w: --after: a record id, 0 or more", errUsage)
	}
	q := url.Values{"limit": {strconv.Itoa(auditPage)}}
	if len(pos) == 1 {
		a, err := resolveAgent(ctx, cl, pos[0])
		if err != nil {
			return err
		}
		q.Set("agent", a.ID)
		if *subtree {
			q.Set("subtree", "true")
		}
	}
	// An empty --types is sent, and the server refuses it: not read as "all".
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "types" {
			q.Set("types", *types)
		}
	})
	cur := *after
	for {
		q.Set("after", strconv.FormatInt(cur, 10))
		var p api.RecordPage
		if err := cl.call(ctx, "GET", "/api/v1/records?"+q.Encode(), nil, http.StatusOK, &p,
			func() bool { return validPage(p, cur) }); err != nil {
			if exitCode(err) == exitNoAnswer && cur > *after {
				fmt.Fprintf(e.stderr, "factory: read up to record %d; go on with --after %d\n", cur, cur)
			}
			return err
		}
		for _, r := range p.Records {
			var err error
			if *asJSON {
				err = printJSON(e.stdout, r)
			} else {
				_, err = io.WriteString(e.stdout, recordLine(r)+"\n")
			}
			if err != nil {
				return err
			}
		}
		cur = p.Next
		if p.End {
			return nil
		}
	}
}

// validPage: records in id order, above after and up to next, and a page
// that is not the end moves on, so reading on always ends.
func validPage(p api.RecordPage, after int64) bool {
	if p.Records == nil || p.Next < after || (!p.End && p.Next == after) {
		return false
	}
	last := after
	for _, r := range p.Records {
		if r.ID <= last || r.ID > p.Next || r.Type == "" {
			return false
		}
		last = r.ID
	}
	return true
}

// recordLine is one record for audit, on one line:
//
//	<id>  <time>  <source>  <agent or ->  <turn or ->  <type>  <summary>
//
// The summary is a few words from the payload, of the types that have one
// (cli.md 2, "감사 줄"); the whole payload is in --json. Nothing from the
// payload can break the line or reach the terminal as a control character.
func recordLine(r api.Record) string {
	line := fmt.Sprintf("%d  %s  %s  %s  %s  %s", r.ID, stamp(r.At), oneLine(r.Source), orDash(r.Agent), orDash(r.Turn), oneLine(r.Type))
	if s := summary(r); s != "" {
		line += "  " + oneLine(s)
	}
	return line
}

func summary(r api.Record) string {
	switch r.Type {
	case api.RecordAgentChanged:
		var p api.AgentChangedPayload
		if json.Unmarshal(r.Payload, &p) != nil {
			return ""
		}
		var parts []string
		if p.Model != nil {
			parts = append(parts, fmt.Sprintf("model %s → %s", p.Model.From, p.Model.To))
		}
		if p.Instructions != nil {
			parts = append(parts, fmt.Sprintf("instructions changed (%d → %d chars)",
				utf8.RuneCountInString(p.Instructions.From), utf8.RuneCountInString(p.Instructions.To)))
		}
		return strings.Join(parts, ", ")
	case api.RecordContextChange:
		var p api.ContextChangePayload
		if json.Unmarshal(r.Payload, &p) != nil {
			return ""
		}
		var parts []string
		if p.ModelFrom != "" || p.ModelTo != "" {
			parts = append(parts, fmt.Sprintf("model %s → %s", p.ModelFrom, p.ModelTo))
		}
		if p.SystemPromptChanged {
			parts = append(parts, "system prompt changed")
		}
		if len(p.ToolsAdded) > 0 || len(p.ToolsRemoved) > 0 {
			var t []string
			for _, n := range p.ToolsAdded {
				t = append(t, "+"+n)
			}
			for _, n := range p.ToolsRemoved {
				t = append(t, "−"+n)
			}
			parts = append(parts, "tools "+strings.Join(t, " "))
		}
		return strings.Join(parts, ", ")
	case api.RecordPodStopped:
		var p api.PodStoppedPayload
		if json.Unmarshal(r.Payload, &p) != nil {
			return ""
		}
		return p.Reason
	case api.RecordTurnInput:
		var p api.TurnInputPayload
		if json.Unmarshal(r.Payload, &p) != nil {
			return ""
		}
		in := p.Input
		if utf8.RuneCountInString(in) > 60 {
			in = string([]rune(in)[:60]) + "…"
		}
		return principal(p.From) + "  " + strconv.Quote(in)
	}
	return ""
}

// principal is who did it: "user dv_01", "agent ag_…", "system".
func principal(p api.Principal) string {
	switch p.Type {
	case api.PrincipalUser:
		return "user " + p.Device
	case api.PrincipalAgent:
		return "agent " + p.Agent
	}
	return p.Type
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return oneLine(s)
}

// oneLine replaces each control character (a line break, an escape that a
// terminal would act on) with a space.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}
