package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode"
	"unicode/utf8"

	"github.com/popododo0720/factory/proto/api"
)

// list is a flag that may come more than once (--secret a --secret b).
type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

// instructions reads --instructions: a value that starts with @ is a file
// path. A file that cannot be read is a wrong command line: nothing is
// sent.
func instructions(v string) (string, error) {
	path, ok := strings.CutPrefix(v, "@")
	if !ok {
		return v, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%w: --instructions: %v", errUsage, err)
	}
	return string(b), nil
}

// texts is errUsage unless every value (an argument, a file's text) is
// UTF-8: JSON would send another text in its place (U+FFFD for each bad
// byte). It takes pairs, what the value is and the value, and names only
// the first: a value may be a whole file.
func texts(pairs ...string) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		if !utf8.ValidString(pairs[i+1]) {
			return fmt.Errorf("%w: %s is not UTF-8 text", errUsage, pairs[i])
		}
	}
	return nil
}

// isSet says which of fs's flags the command line named.
func isSet(fs *flag.FlagSet) map[string]bool {
	m := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { m[f.Name] = true })
	return m
}

// agent create <name> --harness H --model M [--parent A] [--pod always|on-demand]
// [--instructions T|@file] [--secret S]... [--login-group G]
// [--spawn-disposable P --spawn-standing P] [--json]
//
// The server decides the rest (a root names its harness and model, a child
// both or neither, the limits). Run again after a 4, it never makes a
// second agent, but the refusal may be any (name_taken, children_limit,
// ...): whether the first one happened is the name under its parent in
// agent ls (openapi.yaml, POST /agents).
func agentCreate(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("agent create")
	harness := fs.String("harness", "", "")
	model := fs.String("model", "", "")
	parent := fs.String("parent", "", "")
	pod := fs.String("pod", "on-demand", "")
	instr := fs.String("instructions", "", "")
	var secrets list
	fs.Var(&secrets, "secret", "")
	loginGroup := fs.String("login-group", "", "")
	spawnDisposable := fs.String("spawn-disposable", "", "")
	spawnStanding := fs.String("spawn-standing", "", "")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err != nil {
		return err
	}
	set := isSet(fs)
	req := api.SpawnRequest{Name: pos[0], Harness: *harness, Model: *model, Lifetime: api.Lifetime{Type: api.LifetimeStanding}}
	switch *pod {
	case "always":
		req.Lifetime.Pod = api.PodAlways
	case "on-demand":
		req.Lifetime.Pod = api.PodOnDemand
	default:
		return fmt.Errorf("%w: --pod %q: want always or on-demand", errUsage, *pod)
	}
	if req.Instructions, err = instructions(*instr); err != nil {
		return err
	}
	if set["secret"] || set["login-group"] {
		req.Grants = &api.Grants{SecretRefs: append([]string{}, secrets...), LoginGroup: *loginGroup}
	}
	switch {
	case set["spawn-disposable"] && set["spawn-standing"]:
		req.Spawn = &api.SpawnPolicy{Disposable: *spawnDisposable, Standing: *spawnStanding}
	case set["spawn-disposable"] || set["spawn-standing"]:
		return fmt.Errorf("%w: --spawn-disposable and --spawn-standing go together", errUsage)
	}
	for _, f := range []string{"parent", "harness", "model"} {
		if set[f] && fs.Lookup(f).Value.String() == "" {
			return fmt.Errorf("%w: an empty --%s (leave it out instead)", errUsage, f)
		}
	}
	what := []string{"the name", req.Name, "--harness", req.Harness, "--model", req.Model, "--instructions", req.Instructions,
		"--login-group", *loginGroup, "--spawn-disposable", *spawnDisposable, "--spawn-standing", *spawnStanding}
	for _, s := range secrets {
		what = append(what, "--secret", s)
	}
	if err := texts(what...); err != nil {
		return err
	}
	var from *api.Agent // the parent
	if set["parent"] {
		p, err := resolveAgent(ctx, cl, *parent)
		if err != nil {
			return err
		}
		req.Parent, from = &p.ID, &p
	}
	var a api.Agent
	err = cl.call(ctx, "POST", "/api/v1/agents", req, http.StatusCreated, &a, func() bool { return created(a, req, from) })
	if exitCode(err) == exitNoAnswer && !errors.Is(err, errUnreached) {
		where := "among the roots"
		if req.Parent != nil {
			where = "under " + *req.Parent
		}
		return fmt.Errorf("%w\nfactory: the agent may have been made: look for %q %s in factory agent ls before you run this again", err, req.Name, where)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, a)
	}
	out := fmt.Sprintf("%s %s\nharness %s, model %s, pod %s", a.ID, a.Name, cell(a.Harness), cell(a.Model), a.Lifetime.Pod)
	if a.Parent != nil {
		out += ", parent " + *a.Parent
	}
	_, err = io.WriteString(e.stdout, out+"\n")
	return err
}

// created: a is a live agent made from req, with what the server fills in
// for what req leaves out (proto/api SpawnRequest): a root gets no grants
// and spawn no/no; a child its parent's grants, spawn and harness, which
// no call changes. A child's model left out is its parent's at that moment,
// which a PATCH may change meanwhile: not compared.
func created(a api.Agent, req api.SpawnRequest, parent *api.Agent) bool {
	grants, spawn, harness := api.Grants{SecretRefs: []string{}}, api.SpawnPolicy{Disposable: "no", Standing: "no"}, req.Harness
	if parent != nil {
		grants, spawn = parent.Grants, parent.Spawn
		if harness == "" {
			harness = parent.Harness
		}
	}
	if req.Grants != nil {
		grants = *req.Grants
	}
	if req.Spawn != nil {
		spawn = *req.Spawn
	}
	return validAgent(a) && a.DeletedAt == nil && a.Name == req.Name &&
		(a.Parent == nil) == (req.Parent == nil) && (a.Parent == nil || *a.Parent == *req.Parent) &&
		a.Harness == harness && (req.Model == "" || a.Model == req.Model) &&
		a.Instructions == req.Instructions && a.Lifetime == req.Lifetime &&
		slices.Equal(a.Grants.SecretRefs, grants.SecretRefs) && a.Grants.LoginGroup == grants.LoginGroup && a.Spawn == spawn
}

// agent ls [--json]: the live agents as a tree, each child under its
// parent, siblings oldest first.
func agentList(ctx context.Context, e env, cl *client, args []string) error {
	asJSON, err := noArgs("agent ls", args)
	if err != nil {
		return err
	}
	if asJSON { // one Agent a line, as the pages come
		return agentPages(ctx, cl, "", func(a api.Agent) error { return printJSON(e.stdout, a) })
	}
	as, err := listAgents(ctx, cl, "")
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, a := range as {
		live[a.ID] = true
	}
	children := map[string][]api.Agent{} // "" = the roots
	for _, a := range as {
		p := ""
		if a.Parent != nil && live[*a.Parent] {
			p = *a.Parent
		}
		children[p] = append(children[p], a)
	}
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tHARNESS\tMODEL\tPOD")
	var walk func(parent string, depth int)
	walk = func(parent string, depth int) {
		for _, a := range children[parent] {
			fmt.Fprintf(w, "%s\t%s%s\t%s\t%s\t%s\n", a.ID, strings.Repeat("  ", depth), a.Name, cell(a.Harness), cell(a.Model), a.Lifetime.Pod)
			walk(a.ID, depth+1)
		}
	}
	walk("", 0)
	w.Flush()
	_, err = io.WriteString(e.stdout, b.String())
	return err
}

// agent set <agent> [--model M] [--instructions T|@file] [--json]: one of
// the two at least. It prints what the server stored, not what changed: the
// API does not say, and another change may come between a read and the
// PATCH. The change applies from the agent's next turn. Run again after a
// 4, it ends the same: the same values write nothing.
func agentSet(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("agent set")
	model := fs.String("model", "", "")
	instr := fs.String("instructions", "", "")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err != nil {
		return err
	}
	set := isSet(fs)
	var p api.AgentPatch
	if set["model"] {
		p.Model = model
	}
	if set["instructions"] {
		s, err := instructions(*instr)
		if err != nil {
			return err
		}
		p.Instructions = &s
	}
	switch {
	case p.Model == nil && p.Instructions == nil:
		return fmt.Errorf("%w: nothing to change: --model, --instructions or both", errUsage)
	case pos[0] == "":
		return fmt.Errorf("%w: an empty agent", errUsage)
	}
	what := []string{"--model", *model}
	if p.Instructions != nil {
		what = append(what, "--instructions", *p.Instructions)
	}
	if err := texts(what...); err != nil {
		return err
	}
	target, err := resolveAgent(ctx, cl, pos[0])
	if err != nil {
		return err
	}
	var a api.Agent
	if err := cl.call(ctx, "PATCH", "/api/v1/agents/"+url.PathEscape(target.ID), p, http.StatusOK, &a,
		func() bool { return patched(a, target.ID, p) }); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, a)
	}
	out := a.ID + " " + a.Name + "\n"
	if p.Model != nil {
		out += "model " + cell(a.Model) + "\n"
	}
	if p.Instructions != nil {
		out += fmt.Sprintf("instructions %d chars\n", utf8.RuneCountInString(a.Instructions))
	}
	_, err = io.WriteString(e.stdout, out+"applies from the next turn\n")
	return err
}

// patched: a is agent id, live, with what p named.
func patched(a api.Agent, id string, p api.AgentPatch) bool {
	return validAgent(a) && a.ID == id && a.DeletedAt == nil &&
		(p.Model == nil || a.Model == *p.Model) && (p.Instructions == nil || a.Instructions == *p.Instructions)
}

// cell is a value for the human output on one line: one with a control
// character (a newline, a tab: a model name may have them) is quoted. --json
// has the value as stored.
func cell(v string) string {
	if strings.ContainsFunc(v, unicode.IsControl) {
		return strconv.Quote(v)
	}
	return v
}
