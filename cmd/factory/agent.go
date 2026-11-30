package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"unicode/utf8"

	"github.com/popododo0720/factory/proto/api"
)

// list is a flag that may come more than once (--secret a --secret b).
type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

// instructions reads --instructions: a value that starts with @ is a file
// path. A file that cannot be read is a wrong command line: nothing is sent.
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
// both or neither, the limits). Run again after a 4, it is refused
// name_taken if the first one happened: no second agent.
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
	if set["parent"] {
		p, err := resolveAgent(ctx, cl, *parent)
		if err != nil {
			return err
		}
		req.Parent = &p.ID
	}
	var a api.Agent
	if err := cl.call(ctx, "POST", "/api/v1/agents", req, http.StatusCreated, &a, func() bool { return validAgent(a) }); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, a)
	}
	out := fmt.Sprintf("%s %s\nharness %s, model %s, pod %s", a.ID, a.Name, a.Harness, a.Model, a.Lifetime.Pod)
	if a.Parent != nil {
		out += ", parent " + *a.Parent
	}
	_, err = io.WriteString(e.stdout, out+"\n")
	return err
}

// agent ls [--json]: the live agents as a tree, each child under its
// parent, siblings oldest first.
func agentList(ctx context.Context, e env, cl *client, args []string) error {
	asJSON, err := noArgs("agent ls", args)
	if err != nil {
		return err
	}
	l, err := listAgents(ctx, cl)
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(e.stdout, l)
	}
	live := map[string]bool{}
	for _, a := range l.Agents {
		live[a.ID] = true
	}
	children := map[string][]api.Agent{} // "" = the roots
	for _, a := range l.Agents {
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
			fmt.Fprintf(w, "%s\t%s%s\t%s\t%s\t%s\n", a.ID, strings.Repeat("  ", depth), a.Name, a.Harness, a.Model, a.Lifetime.Pod)
			walk(a.ID, depth+1)
		}
	}
	walk("", 0)
	w.Flush()
	_, err = io.WriteString(e.stdout, b.String())
	return err
}

// agent set <agent> [--model M] [--instructions T|@file] [--json]: one of
// the two at least. The change applies from the agent's next turn. Run
// again after a 4, it ends the same: the same values write nothing.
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
	if p.Model == nil && p.Instructions == nil {
		return fmt.Errorf("%w: nothing to change: --model, --instructions or both", errUsage)
	}
	if pos[0] == "" {
		return fmt.Errorf("%w: an empty agent", errUsage)
	}
	before, err := resolveAgent(ctx, cl, pos[0])
	if err != nil {
		return err
	}
	var a api.Agent
	if err := cl.call(ctx, "PATCH", "/api/v1/agents/"+url.PathEscape(before.ID), p, http.StatusOK, &a,
		func() bool { return validAgent(a) && a.ID == before.ID }); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, a)
	}
	out := a.ID + " " + a.Name + "\n"
	if a.Model != before.Model {
		out += fmt.Sprintf("model %s → %s\n", before.Model, a.Model)
	}
	if a.Instructions != before.Instructions {
		out += fmt.Sprintf("instructions changed (%d → %d chars)\n", utf8.RuneCountInString(before.Instructions), utf8.RuneCountInString(a.Instructions))
	}
	if a.Model == before.Model && a.Instructions == before.Instructions {
		out += "nothing changed\n"
	} else {
		out += "applies from the next turn\n"
	}
	_, err = io.WriteString(e.stdout, out)
	return err
}
