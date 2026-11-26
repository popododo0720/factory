// Command factoryd is the factory server.
//
//	factoryd serve   --db PATH --api-addr ADDR --runner-addr ADDR --config FILE [--public-url URL]
//	factoryd pair    --db PATH [--public-url URL]
//	factoryd pod-run --db PATH --agent ID
//
// serve runs the api port, the runner port and the control loop. pair is run
// inside the server pod (kubectl exec) and prints the code for the first
// device: whoever can run it already has the database. pod-run starts an
// agent's pod run by hand (step 2: no pods are started for you yet) and
// prints the runner's settings; the agent's live run, if any, is ended
// first. Both are other processes on the same database: the serve process
// sees what they did at its next timed pass.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/popododo0720/factory/internal/api"
	"github.com/popododo0720/factory/internal/control"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/gateway"
	"github.com/popododo0720/factory/internal/store"
)

const usage = `usage: factoryd <command> [flags]

commands:
  serve --db PATH --api-addr ADDR --runner-addr ADDR --config FILE [--public-url URL]
      run the server: the HTTP API on --api-addr, the runner port (agent
      pods only, cluster-internal) on --runner-addr, and the control loop;
      FILE holds the harnesses and limits (JSON, rendered by the chart)
  pair --db PATH [--public-url URL]
      print a one-time code (ten minutes) to pair a device
  pod-run --db PATH --agent ID
      start a pod run of the agent by hand, ending its live one, and print
      FACTORY_POD_RUN and FACTORY_TOKEN for factory-runner
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("factoryd "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	db := fs.String("db", "", "SQLite database file")
	publicURL := fs.String("public-url", "", "the address clients type in, for pairing links (api.CheckPublicURL says which)")
	var addr, runnerAddr, config, agent *string
	switch args[0] {
	case "serve":
		addr = fs.String("api-addr", "", "address of the api port, e.g. :8080")
		runnerAddr = fs.String("runner-addr", "", "address of the runner port, e.g. :8081")
		config = fs.String("config", "", "JSON file with the harnesses and limits")
	case "pair":
	case "pod-run":
		agent = fs.String("agent", "", "the agent's id")
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "factoryd: unknown command %q\n%s", args[0], usage)
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *db == "" || fs.NArg() > 0 || addr != nil && (*addr == "" || *runnerAddr == "" || *config == "") || agent != nil && *agent == "" {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err := api.CheckPublicURL(*publicURL); err != nil {
		fmt.Fprintf(stderr, "factoryd: --public-url: %v\n", err) // not the value: it may hold a password
		return 2
	}
	var rules api.Rules
	if config != nil {
		var err error
		if rules, err = loadRules(*config); err != nil {
			fmt.Fprintf(stderr, "factoryd: --config: %v\n", err)
			return 2
		}
	}
	st, err := store.Open(ctx, *db)
	if err != nil {
		fmt.Fprintf(stderr, "factoryd: %v\n", err)
		return 1
	}
	defer st.Close()
	svc := api.New(st, rules, nil, nil)
	switch {
	case addr != nil:
		err = serve(ctx, st, svc, rules.Limits, *addr, *runnerAddr, *publicURL, stderr)
	case agent != nil:
		err = podRun(ctx, st, svc, domain.AgentID(*agent), stdout)
	default:
		err = pair(ctx, svc, *publicURL, stdout)
	}
	if err != nil {
		fmt.Fprintf(stderr, "factoryd: %v\n", err)
		return 1
	}
	return 0
}

func pair(ctx context.Context, svc *api.Service, publicURL string, stdout io.Writer) error {
	p, err := svc.NewLocalPairing(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "code:    %s\nexpires: %s\n", p.Code, p.ExpiresAt.Format(time.RFC3339))
	if link := api.PairingLink(publicURL, p.Code); link != "" {
		fmt.Fprintf(stdout, "link:    %s\n", link)
	}
	return nil
}

// podRun ends the agent's live pod run ("replaced"), starts a new one and
// prints the runner's settings, one NAME=value per line.
func podRun(ctx context.Context, st *store.Store, svc *api.Service, agent domain.AgentID, stdout io.Writer) error {
	if old, err := st.LivePodRun(ctx, agent); err == nil {
		if err := svc.EndPodRun(ctx, old, "", "replaced"); err != nil {
			return err
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	run, token, err := svc.NewPodRun(ctx, agent, "")
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "FACTORY_POD_RUN=%s\nFACTORY_TOKEN=%s\n", run, token)
	return nil
}

// serve runs until ctx ends, then lets running calls finish for a few seconds.
// Every commit of this process wakes the streams and the loop; a runner that
// connects or goes wakes the loop.
func serve(ctx context.Context, st *store.Store, svc *api.Service, limits domain.Limits, addr, runnerAddr, publicURL string, stderr io.Writer) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	rln, err := net.Listen("tcp", runnerAddr)
	if err != nil {
		ln.Close()
		return err
	}
	var loop *control.Loop
	gw := gateway.New(st, podAuth(svc), func() { loop.Wake() })
	loop = control.New(st, gw, svc, control.Config{Limits: limits, Log: func(err error) { fmt.Fprintf(stderr, "factoryd: %v\n", err) }})
	st.AfterCommit(func() { svc.Wake(); loop.Wake() })
	// The runner port's connections are hijacked, so Shutdown does not wait
	// for them; their requests' context ends with rctx instead.
	rctx, rcancel := context.WithCancel(context.Background())
	defer rcancel()
	rsrv := &http.Server{Handler: gw, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return rctx }}
	lctx, lcancel := context.WithCancel(ctx)
	defer lcancel()
	loopDone := make(chan struct{})
	go func() { loop.Run(lctx); close(loopDone) }()
	defer func() { lcancel(); <-loopDone }()
	go rsrv.Serve(rln)
	defer rsrv.Close()
	srv := &http.Server{
		Handler:           api.NewHandler(svc, publicURL),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	// Shutdown waits for running calls but not for streams, which end only
	// when told.
	srv.RegisterOnShutdown(svc.CloseStreams)
	fmt.Fprintf(stderr, "factoryd: api on %s\n", ln.Addr())
	fmt.Fprintf(stderr, "factoryd: runner port on %s\n", rln.Addr())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return err
	}
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// podAuth is how the runner port reads a pod token: api.Service.PodOf, in the
// gateway's type, so that internal/api and internal/gateway do not import
// each other.
func podAuth(svc *api.Service) gateway.PodAuth {
	return func(ctx context.Context, bearer string) (gateway.Pod, error) {
		agent, run, err := svc.PodOf(ctx, bearer)
		return gateway.Pod{Agent: agent, Run: run}, err
	}
}
