// Command factoryd is the factory server.
//
//	factoryd serve --db PATH --api-addr ADDR --config FILE [--public-url URL]
//	factoryd pair  --db PATH [--public-url URL]
//
// serve listens on the api port only; the runner port comes with the agents.
// pair is run inside the server pod (kubectl exec) and prints the code for
// the first device: whoever can run it already has the database.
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
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/gateway"
	"github.com/popododo0720/factory/internal/store"
)

const usage = `usage: factoryd <command> [flags]

commands:
  serve --db PATH --api-addr ADDR --config FILE [--public-url URL]
      run the server: the HTTP API on ADDR; FILE holds the harnesses and
      limits (JSON, rendered by the chart)
  pair --db PATH [--public-url URL]
      print a one-time code (ten minutes) to pair a device
  pod-run --db PATH --agent ID
      start a pod run of the agent by hand, ending its live one, and print
      FACTORY_POD_RUN and FACTORY_TOKEN for factory-runner
`

func main() {
	// A stdout whose reader has gone must be a write error, not death by
	// SIGPIPE: pod-run ends the run it could not hand over (not_delivered),
	// and pair fails: both return their output errors.
	signal.Ignore(syscall.SIGPIPE)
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
	var addr, config, agent *string
	switch args[0] {
	case "serve":
		addr = fs.String("api-addr", "", "address of the api port, e.g. :8080")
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
	if *db == "" || fs.NArg() > 0 || addr != nil && (*addr == "" || *config == "") || agent != nil && *agent == "" {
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
	st.AfterCommit(svc.Wake) // L2 adds the loop: func() { svc.Wake(); loop.Wake() }
	switch {
	case addr != nil:
		err = serve(ctx, svc, *addr, *publicURL, stderr)
	case agent != nil:
		err = podRun(ctx, svc, domain.AgentID(*agent), stdout)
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
	// SIGPIPE is ignored (main), so a stdout nobody reads is an error here,
	// and the code that was not handed over must not look handed over.
	if _, err := fmt.Fprintf(stdout, "code:    %s\nexpires: %s\n", p.Code, p.ExpiresAt.Format(time.RFC3339)); err != nil {
		return fmt.Errorf("the pairing code could not be written: %w", err)
	}
	if link := api.PairingLink(publicURL, p.Code); link != "" {
		if _, err := fmt.Fprintf(stdout, "link:    %s\n", link); err != nil {
			return fmt.Errorf("the pairing link could not be written: %w", err)
		}
	}
	return nil
}

// podRun starts a new pod run of the agent, ending its live one
// ("replaced") in the same transaction, and prints the runner's settings,
// one NAME=value per line. When they cannot be written, nobody has the
// token: the new run is ended again ("not_delivered") so that nothing waits
// on it.
func podRun(ctx context.Context, svc *api.Service, agent domain.AgentID, stdout io.Writer) error {
	run, token, err := svc.ReplacePodRun(ctx, agent, "", "replaced")
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "FACTORY_POD_RUN=%s\nFACTORY_TOKEN=%s\n", run, token); err != nil {
		if e := svc.EndPodRun(context.WithoutCancel(ctx), run, "", "not_delivered"); e != nil {
			return errors.Join(fmt.Errorf("the settings of pod run %s could not be written: %w", run, err), e)
		}
		return fmt.Errorf("the settings of pod run %s could not be written, so it was ended: %w", run, err)
	}
	return nil
}

// serve runs until ctx ends, then lets running calls finish for a few seconds.
func serve(ctx context.Context, svc *api.Service, addr, publicURL string, stderr io.Writer) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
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
// each other. The runner port is opened with the runner (plan C).
func podAuth(svc *api.Service) gateway.PodAuth {
	return func(ctx context.Context, bearer string) (gateway.Pod, error) {
		agent, run, err := svc.PodOf(ctx, bearer)
		return gateway.Pod{Agent: agent, Run: run}, err
	}
}
