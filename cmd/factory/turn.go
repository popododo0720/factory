package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/popododo0720/factory/proto/adapter"
	"github.com/popododo0720/factory/proto/api"
)

// abort <turn id> [--json]: asks the turn to stop (POST
// /turns/{id}/abort) and says what the turn is now. A queued turn ends
// aborted at once; a running one is only marked and ends when its runner
// stops it; a done one stays as it is. Run again (after a 4 too), it ends
// the same: asking twice changes nothing (store.AbortTurn).
func abort(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("abort")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err == nil && pos[0] == "" {
		err = fmt.Errorf("%w: an empty turn id", errUsage)
	}
	if err != nil {
		return err
	}
	id := pos[0]
	var raw json.RawMessage
	var t api.Turn
	if err := cl.callUpTo(ctx, api.MaxTurnBytes, "POST", "/api/v1/turns/"+url.PathEscape(id)+"/abort", nil, http.StatusOK, &raw,
		func() bool { return readTurn(raw, &t) && aborted(t, id) }); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, t)
	}
	var out string
	switch {
	case t.State.Type == api.TurnRunning:
		out = "asked to stop, still running"
	case t.State.Outcome == api.OutcomeAborted:
		out = "aborted"
	default:
		out = "already done (" + t.State.Outcome + ")"
	}
	_, err = fmt.Fprintf(e.stdout, "%s %s\n", t.ID, out)
	return err
}

// aborted: t is turn id, whole, as an abort leaves it: running (marked) or
// done, never queued (openapi.yaml, abortTurn).
func aborted(t api.Turn, id string) bool {
	return validTurn(t) && t.ID == id && t.State.Type != api.TurnQueued
}

// readTurn reads a Turn answer into t: readAnswer, validTurn, and its
// state has the keys of its type and none of another type's (validState
// cannot tell a key left out from an empty value, and "reason":null from no
// reason; review #73 r1). A key the CLI does not know is taken: /api/v1 may
// add fields (openapi.yaml; review #73 r2).
func readTurn(raw []byte, t *api.Turn) bool {
	var keys struct{ State map[string]json.RawMessage }
	return readAnswer(raw, t) && validTurn(*t) && json.Unmarshal(raw, &keys) == nil && stateKeys(t.State.Type, keys.State)
}

// stateKeys: keys has every key of a state of type typ and no key of the
// other two (proto/api TurnState, openapi.yaml TurnState).
func stateKeys(typ string, keys map[string]json.RawMessage) bool {
	own := map[string][]string{
		api.TurnQueued:  {"type", "reason"},
		api.TurnRunning: {"type", "started_at"},
		api.TurnDone:    {"type", "outcome", "final_text", "error", "ended_at"},
	}
	mine := own[typ]
	if mine == nil {
		return false
	}
	for _, k := range mine {
		if _, there := keys[k]; !there {
			return false
		}
	}
	for _, ks := range own {
		for _, k := range ks {
			if _, there := keys[k]; there && !slices.Contains(mine, k) {
				return false
			}
		}
	}
	return true
}

// validTurn: t has what the API always sends, its state whole (validState),
// its sender one of the three principals.
func validTurn(t api.Turn) bool {
	var from bool
	switch f := t.From; f.Type {
	case api.PrincipalUser:
		from = f.Device != "" && f.Agent == ""
	case api.PrincipalAgent:
		from = isID(f.Agent) && f.Device == ""
	case api.PrincipalSystem:
		from = f.Device == "" && f.Agent == ""
	}
	return validState(t.State) && from && t.ID != "" && t.Session != "" && isID(t.Agent) && !t.CreatedAt.IsZero() &&
		(t.ParentTurn == nil || *t.ParentTurn != "")
}

// validState: one of the three states, with exactly its own fields.
func validState(s api.TurnState) bool {
	switch s.Type {
	case api.TurnQueued:
		return s.Reason != nil && s.StartedAt == nil && s.Outcome == "" && s.FinalText == nil && s.Error == nil && s.EndedAt == nil
	case api.TurnRunning:
		return s.StartedAt != nil && !s.StartedAt.IsZero() && s.Reason == nil && s.Outcome == "" && s.FinalText == nil && s.Error == nil && s.EndedAt == nil
	case api.TurnDone:
		return (s.Outcome == api.OutcomeCompleted || s.Outcome == api.OutcomeAborted || s.Outcome == api.OutcomeFailed) &&
			s.FinalText != nil && s.Error != nil && s.EndedAt != nil && !s.EndedAt.IsZero() && s.Reason == nil && s.StartedAt == nil
	}
	return false
}

// sendTries: ask sends its POST this many times while it gets no answer,
// with the same key: the server makes one turn for one key.
const sendTries = 3

// ask <agent> <message|-> [--new] [--key K] [--no-wait] [--json]
// [--server S --token-hash H]
//
//  1. the agent (resolveAgent); the message, the argument or all of stdin
//     for "-". --server and --token-hash: the connection must be that one,
//     its server (as loadConn reads it: no user, query or fragment) and its
//     token's tokenHash (3 if not, before any call): the command stderr gives to send a turn again
//     has them. The token, not the device: a device token in
//     FACTORY_TOKEN has no device in the connection (review #75 r2);
//  2. POST /agents/{id}/turns with a key (K, or 16 random bytes): sent again
//     while it gets no answer, sendTries in all. When it ends without the
//     turn and any try may have made it (not only the last, review #75
//     r1): stderr names the key and the command that sends it again
//     (again): run again without the key, a new one may make a second turn
//     (cli.md 3절);
//  3. --no-wait: the turn's id (--json: the Turn), done;
//  4. the turn's stream, a line a record on stderr (printer), to its
//     turn_state done; a server that goes away is waited for;
//  5. stdout: final_text and a line break (--json: the done Turn, GET
//     /turns/{id}). A turn that did not complete is errTurnNotOK (1), its
//     outcome and error on stderr.
//
// Interrupted while it waits: 130, and the turn goes on. stderr names it
// and the two commands from there (log, abort).
func ask(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("ask")
	newSession := fs.Bool("new", false, "")
	key := fs.String("key", "", "")
	noWait := fs.Bool("no-wait", false, "")
	asyncFlag := fs.Bool("async", false, "")
	server := fs.String("server", "", "")
	tokHash := fs.String("token-hash", "", "")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 2)
	}
	if err != nil {
		return err
	}
	ref := pos[0]
	if ref == "" {
		return fmt.Errorf("%w: an empty agent", errUsage)
	}
	input, finalKey, err := prepareSend(e, cl, isSet(fs), pos[1], *key, *server, *tokHash)
	if err != nil {
		return err
	}
	target, err := resolveAgent(ctx, cl, ref)
	if err != nil {
		return err
	}
	req := api.SendRequest{Input: input, Key: finalKey, Async: *asyncFlag}
	if *newSession {
		req.Session = &api.SessionRef{Type: api.SessionNew}
	}
	t, maybe, err := sendTurnLoop(ctx, e, cl, "/api/v1/agents/"+url.PathEscape(target.ID)+"/turns", req,
		func(t api.Turn) bool { return sent(t, target.ID, input, cl.c.Device, *asyncFlag) })
	if err != nil && maybe {
		cmd := again(e.getenv("FACTORY_CONFIG"), cl.c, finalKey, target.ID, pos[1], *newSession, *noWait, *asyncFlag, *asJSON)
		return retryError(err, pos[1] == "-", cmd)
	}
	if err != nil {
		return err
	}
	if *noWait {
		if *asJSON {
			return printJSON(e.stdout, t)
		}
		_, err := fmt.Fprintln(e.stdout, t.ID)
		return err
	}
	p := &printer{w: e.stderr, agent: target.Name + " (" + target.ID + ")"}
	st, err := cl.stream(ctx, t.ID, t.Agent, e.stderr, func(r api.Record) error { p.record(r); return nil })
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintf(e.stderr, "factory: %s goes on: factory log %s follows it, factory abort %s stops it\n", t.ID, t.ID, t.ID)
		}
		return err
	}
	if *asJSON {
		var raw json.RawMessage
		var done api.Turn
		if err := cl.callUpTo(ctx, api.MaxTurnBytes, "GET", "/api/v1/turns/"+url.PathEscape(t.ID), nil, http.StatusOK, &raw,
			func() bool { return readTurn(raw, &done) && sameTurn(done, t) && sameState(done.State, st) }); err != nil {
			return err
		}
		if err := printJSON(e.stdout, done); err != nil {
			return err
		}
		st = done.State
	} else if st.Outcome == api.OutcomeCompleted {
		_, err := fmt.Fprintln(e.stdout, *st.FinalText)
		return err
	}
	if st.Outcome != api.OutcomeCompleted {
		return turnNotOK(t.ID, st)
	}
	return nil
}

func report(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("report")
	newSession := fs.Bool("new", false, "")
	key := fs.String("key", "", "")
	server := fs.String("server", "", "")
	tokHash := fs.String("token-hash", "", "")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err != nil {
		return err
	}
	input, finalKey, err := prepareSend(e, cl, isSet(fs), pos[0], *key, *server, *tokHash)
	if err != nil {
		return err
	}
	req := api.ReportRequest{Input: input, Key: finalKey}
	if *newSession {
		req.Session = &api.SessionRef{Type: api.SessionNew}
	}
	t, maybe, err := sendTurnLoop(ctx, e, cl, "/api/v1/report", req, func(t api.Turn) bool { return reported(t, input) })
	if err != nil && maybe {
		cmd := againReport(e.getenv("FACTORY_CONFIG"), cl.c, finalKey, pos[0], *newSession, *asJSON)
		return retryError(err, pos[0] == "-", cmd)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, t)
	}
	_, err = fmt.Fprintln(e.stdout, t.ID)
	return err
}

func prepareSend(e env, cl *client, set map[string]bool, rawInput, key, server, tokHash string) (string, string, error) {
	if set["key"] && !adapter.ValidID(key) {
		return "", "", fmt.Errorf("%w: --key: want letters, digits, . _ - (up to 128, a letter or digit first)", errUsage)
	}
	input := rawInput
	if input == "-" {
		b, err := io.ReadAll(e.stdin)
		if err != nil {
			return "", "", fmt.Errorf("%w: reading the message from stdin: %v", errUsage, err)
		}
		input = string(b)
	}
	if input == "" {
		return "", "", fmt.Errorf("%w: an empty message", errUsage)
	}
	if err := texts("the message", input); err != nil {
		return "", "", err
	}
	if key == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return "", "", err
		}
		key = hex.EncodeToString(b)
	}
	if set["token-hash"] && !isTokenHash(tokHash) {
		return "", "", fmt.Errorf("%w: --token-hash: want the 16 hex digits factory printed", errUsage)
	}
	if err := cl.loaded(); err != nil {
		return "", "", err
	}
	if (set["server"] && server != cl.c.Server) || (set["token-hash"] && tokHash != tokenHash(cl.c.Token)) {
		return "", "", fmt.Errorf("%w: this connection (%s, token %s) is not the one the turn was sent with. "+
			"Run this with that connection: the same FACTORY_CONFIG file, or FACTORY_SERVER_URL and FACTORY_TOKEN. "+
			"factory connect makes a new token, which is not that one", errNotConnected, cl.c.Server, tokenHash(cl.c.Token))
	}
	return input, key, nil
}

func sendTurnLoop(ctx context.Context, e env, cl *client, path string, req any, check func(api.Turn) bool) (api.Turn, bool, error) {
	var raw json.RawMessage
	var t api.Turn
	var maybe bool
	var err error
	for try := 1; ; try++ {
		err = cl.callFor(ctx, api.MaxTurnBytes, "POST", path, req,
			[]int{http.StatusCreated, http.StatusOK}, &raw, func() bool { return readTurn(raw, &t) && check(t) })
		maybe = maybe || mayHaveHappened(err)
		if err == nil || exitCode(err) != exitNoAnswer || ctx.Err() != nil || try == sendTries {
			break
		}
		fmt.Fprintf(e.stderr, "factory: no answer (%v); sending again with the same key\n", err)
	}
	return t, maybe, err
}

func retryError(err error, fromStdin bool, cmd string) error {
	stdin := ""
	if fromStdin {
		stdin = " Give it the same message on stdin."
	}
	return fmt.Errorf("%w\nfactory: the turn may have been made. Run this with the connection that sent it (the same server address and token): it sends it again with the same key, which makes no second turn there.%s\nfactory:   %s", err, stdin, cmd)
}

// turnNotOK is errTurnNotOK for a turn that ended in st.
func turnNotOK(id string, st api.TurnState) error {
	if *st.Error != "" {
		return fmt.Errorf("%w: %s %s: %s", errTurnNotOK, id, st.Outcome, cell(*st.Error))
	}
	return fmt.Errorf("%w: %s %s", errTurnNotOK, id, st.Outcome)
}

// sent: t is a turn made from the message: to agent, with input, from this
// device (a pod's token has no device to compare).
func sent(t api.Turn, agent, input, device string, async bool) bool {
	return validTurn(t) && t.Agent == agent && t.Input == input && t.Async == async &&
		(device == "" || (t.From.Type == api.PrincipalUser && t.From.Device == device))
}

func reported(t api.Turn, input string) bool {
	return validTurn(t) && t.Input == input && t.Async && t.From.Type == api.PrincipalAgent && t.Agent != t.From.Agent
}

// again is the command that sends the turn of ask again: the same key and
// flags (their values, review #75 r2), to the agent by its id (a name may
// be another agent's by then), on this connection only (--server,
// --token-hash), the agent and the message after "--" (a message may
// start with "-"; review #75 r1).
func again(config string, c conn, key, agent, message string, newSession, noWait, async, asJSON bool) string {
	return againCmd(config, c, "ask", key, map[string]bool{"--new": newSession, "--no-wait": noWait, "--async": async, "--json": asJSON}, agent, message)
}

func againReport(config string, c conn, key, message string, newSession, asJSON bool) string {
	return againCmd(config, c, "report", key, map[string]bool{"--new": newSession, "--json": asJSON}, message)
}

func againCmd(config string, c conn, subcmd, key string, flagsMap map[string]bool, tail ...string) string {
	w := []string{"factory", subcmd, "--key", key}
	for f, on := range flagsMap {
		if on {
			w = append(w, f)
		}
	}
	slices.Sort(w[4:])
	w = append(w, "--server", c.Server, "--token-hash", tokenHash(c.Token), "--")
	w = append(w, tail...)
	for i := range w {
		w[i] = shellQuote(w[i])
	}
	if config != "" {
		w = append([]string{"FACTORY_CONFIG=" + shellQuote(config)}, w...)
	}
	return strings.Join(w, " ")
}

// tokenHash names a token without showing it: the first 16 hex digits of
// its SHA-256. A device's or a pod's token is 32 random bytes from the
// server (internal/api randomText): the hash gives nothing to call with.
func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:8])
}

// isTokenHash: s has tokenHash's shape.
func isTokenHash(s string) bool {
	return len(s) == 16 && strings.Trim(s, "0123456789abcdef") == ""
}

// sameTurn: a and b are one turn as it was sent: the GET of the done turn
// against the POST's answer (review #75 r1).
func sameTurn(a, b api.Turn) bool {
	return a.ID == b.ID && a.Session == b.Session && a.Agent == b.Agent && a.From == b.From && a.Input == b.Input && a.Async == b.Async &&
		a.CreatedAt.Equal(b.CreatedAt) && (a.ParentTurn == nil) == (b.ParentTurn == nil) && (a.ParentTurn == nil || *a.ParentTurn == *b.ParentTurn)
}

// sameState: a and b are one done state: the GET's and the stream's.
func sameState(a, b api.TurnState) bool {
	return a.Type == api.TurnDone && b.Type == api.TurnDone && a.Outcome == b.Outcome && *a.FinalText == *b.FinalText &&
		*a.Error == *b.Error && a.EndedAt.Equal(*b.EndedAt)
}

// shellQuote is s as one word for a POSIX shell.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-.,/:@%+=") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// log <turn id> [--json]: the turn's records, a line each (printer), in id
// order, then the totals line, a blank line and the answer (or error: …).
// --json: a Record a line, as the API sends it. A turn that is not done is
// followed until it is.
func logTurn(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("log")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err == nil && pos[0] == "" {
		err = fmt.Errorf("%w: an empty turn id", errUsage)
	}
	if err != nil {
		return err
	}
	p := &printer{w: e.stdout}
	st, err := cl.stream(ctx, pos[0], "", e.stderr, func(r api.Record) error {
		if *asJSON {
			return printJSON(e.stdout, r)
		}
		return p.record(r)
	})
	if err != nil || *asJSON {
		return err
	}
	p.summary()
	if *st.Error != "" {
		p.printf("\nerror: %s\n", cell(*st.Error))
	} else {
		p.printf("\n%s\n", *st.FinalText)
	}
	return p.err
}
