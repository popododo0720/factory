package main

import (
	"bytes"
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

// maxRecordsAnswer is the most of one GET /records that audit reads: one
// record of the largest the API sends (api.MaxRecordBytes), and the page
// around it.
const maxRecordsAnswer = api.MaxRecordBytes + 1<<20

// audit [<agent>] [--subtree] [--types a,b] [--after N] [--json]
//
// Every record the caller may see (the agent's, with --subtree those below
// it too), oldest first, from the first (or after N) to the end the server
// gives (RecordPage.End). Each page's end is the newest record when that
// page was read: on a live server audit ends once it has caught up with
// what is written, which it does unless records come faster than it reads
// them. An agent is an id (a deleted agent's too) or the name of one live
// agent (resolveAgent: GET /agents?name=). One line a record: recordLine, or with --json the Record as the API
// sends it. It only reads: when a page gets no answer (4), what was printed
// stands, and stderr gives the command that goes on, with the agent's id.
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
	again := []string{"factory", "audit"} // the command that goes on, for stderr
	var f recordFilter
	if len(pos) == 1 {
		a, err := resolveAgent(ctx, cl, pos[0])
		if err != nil {
			return err
		}
		f.agent, f.subtree = a.ID, *subtree
		q.Set("agent", a.ID)
		again = append(again, a.ID)
		if *subtree {
			q.Set("subtree", "true")
			again = append(again, "--subtree")
		}
	}
	// An empty --types is sent, and the server refuses it: not read as "all".
	fs.Visit(func(fl *flag.Flag) {
		if fl.Name == "types" {
			q.Set("types", *types)
			again = append(again, "--types", *types)
			f.types = map[string]bool{}
			for _, t := range strings.Split(*types, ",") {
				f.types[t] = true
			}
		}
	})
	if *asJSON {
		again = append(again, "--json")
	}
	cur := *after
	for {
		q.Set("after", strconv.FormatInt(cur, 10))
		var p recordPage
		if err := cl.callUpTo(ctx, maxRecordsAnswer, "GET", "/api/v1/records?"+q.Encode(), nil, http.StatusOK, &p,
			func() bool { return validPage(p, cur, f) }); err != nil {
			if exitCode(err) == exitNoAnswer && cur > *after {
				fmt.Fprint(e.stderr, goOn(cl.c, cur, fmt.Sprintf("%s --after %d", shellWords(again), cur)))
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
		cur = *p.Next
		if *p.End {
			return nil
		}
	}
}

// recordPage is api.RecordPage as audit reads it: next and end may be 0 and
// false, so a missing one is told apart from those.
type recordPage struct {
	Records []api.Record `json:"records"`
	Next    *int64       `json:"next"`
	End     *bool        `json:"end"`
}

// recordFilter is what audit asked GET /records for: the zero value is
// every record.
type recordFilter struct {
	agent   string          // "": any
	subtree bool            // with agent: the agent or one below it
	types   map[string]bool // nil: any
}

// has says whether r may be in the answer to f. Which agents are below an
// agent is the server's to say (GET /records reads the tree when the page
// is read): audit checks only that a record of a subtree has an agent.
func (f recordFilter) has(r api.Record) bool {
	switch {
	case f.types != nil && !f.types[r.Type]:
		return false
	case f.agent != "" && f.subtree:
		return r.Agent != ""
	case f.agent != "":
		return r.Agent == f.agent
	}
	return true
}

// validPage: every field there; each record whole (validRecord) and one
// that f asked for, in id order, above after and up to next; a page that
// is not the end moves on; and, read without a filter, next is the last
// record's id, or after for none (every record up to next is in the page).
// Anything else is not the API's answer: nothing of it is printed and the
// cursor does not move.
func validPage(p recordPage, after int64, f recordFilter) bool {
	if p.Records == nil || p.Next == nil || p.End == nil || *p.Next < after || (!*p.End && *p.Next == after) {
		return false
	}
	last := after
	for _, r := range p.Records {
		if !validRecord(r) || !f.has(r) || r.ID <= last || r.ID > *p.Next {
			return false
		}
		last = r.ID
	}
	return f.agent != "" || f.types != nil || *p.Next == last
}

// validRecord: every field openapi.yaml requires of a Record, with a value
// it allows (TestAuditTakesOnlyWholeRecords reads the list there).
func validRecord(r api.Record) bool {
	switch r.Source {
	case "server", "adapter", "derived":
	default:
		return false
	}
	if r.Source == "adapter" && (r.PodRun == "" || r.Seq < 1) {
		return false
	}
	p := bytes.TrimLeft(r.Payload, " \t\r\n")
	return r.ID >= 1 && !r.At.IsZero() && r.Type != "" && len(p) > 0 && p[0] == '{'
}

// goOn is what stderr says when audit read up to record cur and lost the
// next page: cmd, on a line of its own that a POSIX shell runs as it is, on
// the connection this process used (c, as loadConn chose it). By the pair,
// the line above says to keep the same pair set (the token is never
// printed). Read from a file, the line names that file (c.from) and empties
// FACTORY_SERVER_URL and FACTORY_TOKEN, which would come first, and the
// line above names the server: the file must still hold the connection to
// it (connect again writes another). When no such line can be given (the
// file's path is not known, or a word holds a line break or another
// control character), it says so and gives the cursor only.
func goOn(c conn, cur int64, cmd string) string {
	line := cmd
	if !c.byPair {
		line = "FACTORY_SERVER_URL= FACTORY_TOKEN= FACTORY_CONFIG=" + shellWords([]string{c.from}) + " " + cmd
	}
	if (!c.byPair && c.from == "") || strings.ContainsFunc(line, unicode.IsControl) {
		return fmt.Sprintf("factory: read up to record %d; no line to copy is given here: go on with --after %d, on the same connection (%s)\n", cur, cur, serverShown(c.Server))
	}
	if c.byPair {
		return fmt.Sprintf("factory: read up to record %d; go on, with the same FACTORY_SERVER_URL and FACTORY_TOKEN set, with:\n  %s\n", cur, line)
	}
	return fmt.Sprintf("factory: read up to record %d; go on with (the file must still connect to %s):\n  %s\n", cur, serverShown(c.Server), line)
}

// shellWords joins args into one line a POSIX shell splits back into args:
// a word with anything but [A-Za-z0-9_./,:=@%+-] is put in single quotes.
func shellWords(args []string) string {
	ws := make([]string, len(args))
	for i, a := range args {
		ws[i] = a
		if a == "" || strings.Trim(a, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_./,:=@%+-") != "" {
			ws[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(ws, " ")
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
		switch {
		case p.ModelOmitted:
			parts = append(parts, "model changed (names not shown)")
		case p.ModelFrom != "" || p.ModelTo != "":
			parts = append(parts, fmt.Sprintf("model %s → %s", p.ModelFrom, p.ModelTo))
		}
		if p.SystemPromptChanged {
			parts = append(parts, "system prompt changed")
		}
		// Names the server left out of the summary are counted: the two
		// context records (context_from, context_to) have them.
		var t []string
		for _, n := range p.ToolsAdded {
			t = append(t, "+"+n)
		}
		if p.ToolsAddedOmitted > 0 {
			t = append(t, fmt.Sprintf("(+%d more)", p.ToolsAddedOmitted))
		}
		for _, n := range p.ToolsRemoved {
			t = append(t, "−"+n)
		}
		if p.ToolsRemovedOmitted > 0 {
			t = append(t, fmt.Sprintf("(−%d more)", p.ToolsRemovedOmitted))
		}
		if len(t) > 0 {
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
