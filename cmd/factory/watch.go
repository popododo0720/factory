package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/popododo0720/factory/proto/api"
)

func watchCreate(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("watch create")
	intervalStr := fs.String("interval", "", "")
	prompt := fs.String("prompt", "", "")
	evalCmd := fs.String("eval-command", "", "")
	evalHarness := fs.String("eval-harness", "", "")
	evalModel := fs.String("eval-model", "", "")
	maxErr := fs.Int("max-errors", 0, "")
	paused := fs.Bool("paused", false, "")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err != nil {
		return err
	}
	set := isSet(fs)
	if pos[0] == "" {
		return fmt.Errorf("%w: an empty agent", errUsage)
	}
	if !set["interval"] || *intervalStr == "" {
		return fmt.Errorf("%w: --interval is required", errUsage)
	}
	dur, err := time.ParseDuration(*intervalStr)
	if err != nil || dur < time.Second || dur > 24*time.Hour || dur%time.Second != 0 {
		return fmt.Errorf("%w: --interval must be whole seconds between 1s and 24h", errUsage)
	}
	if *prompt == "" {
		return fmt.Errorf("%w: --prompt is required", errUsage)
	}
	if *evalCmd == "" {
		return fmt.Errorf("%w: --eval-command is required", errUsage)
	}
	if set["max-errors"] && (*maxErr < 1 || *maxErr > 10) {
		return fmt.Errorf("%w: --max-errors must be 1 to 10", errUsage)
	}
	if set["eval-harness"] && *evalHarness == "" {
		return fmt.Errorf("%w: an empty --eval-harness (leave it out instead)", errUsage)
	}
	if set["eval-model"] && *evalModel == "" {
		return fmt.Errorf("%w: an empty --eval-model (leave it out instead)", errUsage)
	}
	if err := texts("agent", pos[0], "--prompt", *prompt, "--eval-command", *evalCmd, "--eval-harness", *evalHarness, "--eval-model", *evalModel); err != nil {
		return err
	}

	target, err := resolveAgent(ctx, cl, pos[0])
	if err != nil {
		return err
	}
	req := api.CreateWatchRequest{
		Agent:           target.ID,
		CheckPrompt:     *prompt,
		EvalCommand:     *evalCmd,
		EvalHarness:     *evalHarness,
		EvalModel:       *evalModel,
		IntervalS:       int64(dur / time.Second),
		MaxRepeatErrors: *maxErr,
		Paused:          *paused,
	}
	var w api.Watch
	if err := cl.call(ctx, "POST", "/api/v1/watches", req, http.StatusCreated, &w, func() bool {
		return createdWatch(w, req)
	}); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, w)
	}
	_, err = fmt.Fprintf(e.stdout, "%s  %s  state %s  interval %ds  eval %s/%s\n",
		w.ID, w.Agent, w.State, w.IntervalS, cell(w.EvalHarness), cell(w.EvalModel))
	return err
}

func watchList(ctx context.Context, e env, cl *client, args []string) error {
	asJSON, err := noArgs("watch ls", args)
	if err != nil {
		return err
	}
	var out api.WatchList
	if err := cl.call(ctx, "GET", "/api/v1/watches", nil, http.StatusOK, &out, func() bool {
		for _, w := range out.Watches {
			if !validWatch(w) {
				return false
			}
		}
		return out.Watches != nil
	}); err != nil {
		return err
	}
	if asJSON {
		for _, w := range out.Watches {
			if err := printJSON(e.stdout, w); err != nil {
				return err
			}
		}
		return nil
	}
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tAGENT\tSTATE\tINTERVAL\tERRORS\tTRIPS\tEVAL_COMMAND")
	for _, w := range out.Watches {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%ds\t%d/%d\t%d\t%s\n",
			w.ID, w.Agent, w.State, w.IntervalS, w.ConsecutiveErrors, w.MaxRepeatErrors, w.TripCount, cell(w.EvalCommand))
	}
	tw.Flush()
	_, err = io.WriteString(e.stdout, b.String())
	return err
}

func watchReset(ctx context.Context, e env, cl *client, args []string) error {
	return watchAction(ctx, e, cl, "watch reset", "reset", args)
}

func watchPause(ctx context.Context, e env, cl *client, args []string) error {
	return watchAction(ctx, e, cl, "watch pause", "pause", args)
}

func watchAction(ctx context.Context, e env, cl *client, cmdName, action string, args []string) error {
	fs, asJSON := flags(cmdName)
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err == nil && pos[0] == "" {
		err = fmt.Errorf("%w: an empty watch id", errUsage)
	}
	if err != nil {
		return err
	}
	if err := texts("watch id", pos[0]); err != nil {
		return err
	}
	wantState := api.WatchIdle
	if action == "pause" {
		wantState = api.WatchPaused
	}
	var w api.Watch
	path := "/api/v1/watches/" + url.PathEscape(pos[0]) + "/" + action
	if err := cl.call(ctx, "POST", path, nil, http.StatusOK, &w, func() bool {
		return validWatch(w) && w.ID == pos[0] && w.State == wantState
	}); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(e.stdout, w)
	}
	_, err = fmt.Fprintf(e.stdout, "%s  %s  errors %d/%d  trips %d\n",
		w.ID, w.State, w.ConsecutiveErrors, w.MaxRepeatErrors, w.TripCount)
	return err
}

func validWatch(w api.Watch) bool {
	if w.ID == "" || !strings.HasPrefix(w.ID, api.WatchIDPrefix) || w.Agent == "" ||
		w.CheckPrompt == "" || w.EvalCommand == "" || w.EvalHarness == "" || w.EvalModel == "" ||
		w.IntervalS < 1 || w.MaxRepeatErrors < 1 || w.ConsecutiveErrors < 0 || w.TripCount < 0 ||
		w.NextCheckAt.IsZero() || w.CreatedAt.IsZero() || w.UpdatedAt.IsZero() {
		return false
	}
	switch w.State {
	case api.WatchIdle, api.WatchChecking, api.WatchEvaluating, api.WatchTripped, api.WatchPaused:
		return true
	}
	return false
}

func createdWatch(w api.Watch, req api.CreateWatchRequest) bool {
	if !validWatch(w) {
		return false
	}
	wantMax := req.MaxRepeatErrors
	if wantMax == 0 {
		wantMax = 3
	}
	wantState := api.WatchIdle
	if req.Paused {
		wantState = api.WatchPaused
	}
	return w.Agent == req.Agent && w.CheckPrompt == req.CheckPrompt && w.EvalCommand == req.EvalCommand &&
		w.IntervalS == req.IntervalS && w.MaxRepeatErrors == wantMax && w.State == wantState &&
		(req.EvalHarness == "" || w.EvalHarness == req.EvalHarness) && (req.EvalModel == "" || w.EvalModel == req.EvalModel)
}
