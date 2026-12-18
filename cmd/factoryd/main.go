// Command factoryd is the factory server.
//
//	factoryd serve   --db PATH --api-addr ADDR --runner-addr ADDR --blob-dir DIR --config FILE [--public-url URL]
//	factoryd pair    --db PATH [--public-url URL]
//	factoryd pod-run --db PATH --agent ID
//
// serve runs the api port, the runner port and the control loop. pair is run
// inside the server pod (kubectl exec) and prints the code for the first
// device: whoever can run it already has the database. With "cluster" in
// its config, serve starts and deletes the agent pods itself, through the
// pod's service account (internal/compute). Without it, pod-run starts an
// agent's pod run by hand and prints the runner's settings; the agent's live
// run, if any, is ended first. Both are other processes on the same database: the serve process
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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/popododo0720/factory/internal/api"
	"github.com/popododo0720/factory/internal/blobfile"
	"github.com/popododo0720/factory/internal/compute"
	"github.com/popododo0720/factory/internal/control"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/gateway"
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/internal/store"
)

const usage = `usage: factoryd <command> [flags]

commands:
  serve --db PATH --api-addr ADDR --runner-addr ADDR --blob-dir DIR --config FILE [--public-url URL]
      run the server: the HTTP API on --api-addr, the runner port (agent
      pods only, cluster-internal: the runners' WebSocket and their blob
      uploads, kept in DIR) on --runner-addr, and the control loop; FILE
      holds the harnesses and limits, and the cluster to start agent pods
      in (JSON, rendered by the chart). An
      ADDR fd:N is a listening socket the server was started with, as file
      descriptor N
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
	var addr, runnerAddr, blobDir, config, agent *string
	switch args[0] {
	case "serve":
		addr = fs.String("api-addr", "", "address of the api port, e.g. :8080")
		runnerAddr = fs.String("runner-addr", "", "address of the runner port, e.g. :8081")
		blobDir = fs.String("blob-dir", "", "directory of the blobs runners upload (made if missing)")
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
	if *db == "" || fs.NArg() > 0 || addr != nil && (*addr == "" || *runnerAddr == "" || *blobDir == "" || *config == "") || agent != nil && *agent == "" {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err := api.CheckPublicURL(*publicURL); err != nil {
		fmt.Fprintf(stderr, "factoryd: --public-url: %v\n", err) // not the value: it may hold a password
		return 2
	}
	var rules api.Rules
	var cluster control.Cluster // nil: no "cluster" in the config
	if config != nil {
		var cl *compute.Config
		var err error
		if rules, cl, err = loadConfig(*config); err != nil {
			fmt.Fprintf(stderr, "factoryd: --config: %v\n", err)
			return 2
		}
		// Before the database: a pod with no usable service account does not
		// start at all.
		if cluster, err = clusterOf(cl, serviceAccountDir); err != nil {
			fmt.Fprintf(stderr, "factoryd: cluster: %v\n", err)
			return 1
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
		err = serve(ctx, st, svc, rules.Limits, cluster, *addr, *runnerAddr, *blobDir, *publicURL, stderr)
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

// serviceAccountDir is where serve reads its pod's service account; a test
// points it at its own.
var serviceAccountDir = compute.ServiceAccountDir

// clusterOf is the loop's Cluster: with the config's "cluster", a
// compute.Kube on the pod's service account in dir; without, nil, and the
// loop starts no pods (`factoryd pod-run` does). Never a nil *Kube in the
// interface: the loop would take that for a cluster.
func clusterOf(cl *compute.Config, dir string) (control.Cluster, error) {
	if cl == nil {
		return nil, nil
	}
	k, err := compute.New(*cl, dir)
	if err != nil {
		return nil, err
	}
	return k, nil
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
// Every commit of this process wakes the streams and the loop; a runner that
// connects or goes wakes the loop.
func serve(ctx context.Context, st *store.Store, svc *api.Service, limits domain.Limits, cluster control.Cluster, addr, runnerAddr, blobDir, publicURL string, stderr io.Writer) error {
	// Checked now, so that a wrong path stops the server instead of failing
	// every upload, and uploads go to the directory that was checked.
	blobDir, err := blobfile.Prepare(blobDir)
	if err != nil {
		return fmt.Errorf("--blob-dir: %w", err)
	}
	ln, err := listen(addr)
	if err != nil {
		return err
	}
	rln, err := listen(runnerAddr)
	if err != nil {
		ln.Close()
		return err
	}
	if ln.Addr().String() == rln.Addr().String() { // one socket given twice: the public API and the pods' port would share it
		ln.Close()
		rln.Close()
		return fmt.Errorf("--api-addr and --runner-addr are one socket, %s", ln.Addr())
	}
	var loop *control.Loop
	gw := gateway.New(st, podAuth(svc), func() { loop.Wake() })
	kgw := gateway.NewKeeperGateway(keeperStoreAdapter{st}, keeperAuth(svc), func() { loop.Wake() })
	var kube *compute.Kube
	if k, ok := cluster.(*compute.Kube); ok && k != nil {
		kube = k
	}
	km := &keeperManager{
		st:        st,
		svc:       svc,
		gw:        gw,
		kgw:       kgw,
		kube:      kube,
		syncEvery: control.DefaultSyncEvery,
		now:       time.Now,
		podAlive:  map[domain.LoginID]bool{},
	}
	loop = control.New(st, gw, svc, control.Config{Limits: limits, Cluster: cluster, Keepers: km, Log: func(err error) { fmt.Fprintf(stderr, "factoryd: %v\n", err) }})
	st.AfterCommit(func() { svc.Wake(); loop.Wake() })
	// The runner port: the runners' WebSocket and their blob uploads. Its
	// WebSocket connections are hijacked, and Close waits for no handler:
	// the requests' context is rctx, and rgate.close waits for the handlers,
	// which use the store.
	rgate := &gate{h: runnerPort(gw, gateway.NewBlobs(st, podAuth(svc), blobDir), kgw)}
	rctx, rcancel := context.WithCancel(context.Background())
	rsrv := &http.Server{Handler: rgate, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return rctx }}
	lctx, lcancel := context.WithCancel(ctx)
	loopDone := make(chan struct{})
	go func() { loop.Run(lctx); close(loopDone) }()
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			if err := svc.TickWatches(lctx); err != nil && lctx.Err() == nil {
				fmt.Fprintf(stderr, "factoryd: watches: %v\n", err)
			}
			select {
			case <-lctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	rdone := make(chan error, 1)
	go func() { rdone <- rsrv.Serve(rln) }()
	// On the way out, before the caller closes the store: no new runner
	// connection, the open ones end and their handlers return (uploads are
	// cut off; runners send them again), then the loop stops.
	defer func() {
		rsrv.Close()
		rcancel()
		rgate.close()
		gw.Wait() // what its handlers started
		kgw.Wait()
		lcancel()
		<-loopDone
		<-watchDone
	}()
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
	case err := <-rdone: // the runner port stopped by itself
		srv.Close()
		return fmt.Errorf("runner port: %w", err)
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

func keeperAuth(svc *api.Service) gateway.KeeperAuth {
	return func(ctx context.Context, bearer string) (domain.Login, error) {
		return svc.LoginOfKeeper(ctx, bearer)
	}
}

type keeperStoreAdapter struct {
	st *store.Store
}

func (a keeperStoreAdapter) SetLoginCredential(ctx context.Context, now time.Time, id domain.LoginID, cred []byte, validUntil time.Time) error {
	_, err := a.st.SetLoginCredential(ctx, now, id, cred, validUntil)
	return err
}

func (a keeperStoreAdapter) SetLoginNeedsHuman(ctx context.Context, now time.Time, id domain.LoginID, why string) error {
	_, err := a.st.SetLoginNeedsHuman(ctx, now, id, why)
	return err
}

type keeperManager struct {
	st        *store.Store
	svc       *api.Service
	gw        *gateway.Gateway
	kgw       *gateway.KeeperGateway
	kube      *compute.Kube
	syncEvery time.Duration
	now       func() time.Time

	mu         sync.Mutex
	podAlive   map[domain.LoginID]bool
	lastSync   time.Time
	forceSync  bool
	hadKeepers bool
}

func (m *keeperManager) Running(_ context.Context) map[domain.LoginID]bool {
	out := m.kgw.Connected()
	m.mu.Lock()
	for id, up := range m.podAlive {
		if up {
			out[id] = true
		}
	}
	m.mu.Unlock()
	return out
}

func (m *keeperManager) StartKeeper(ctx context.Context, lg domain.Login) error {
	if m.kube == nil || !m.kube.HasKeeper(lg.Harness) {
		return nil
	}
	m.mu.Lock()
	already := m.podAlive[lg.ID]
	m.mu.Unlock()
	if already {
		return nil
	}
	tok, err := m.svc.NewKeeperToken(ctx, lg.ID)
	if err != nil {
		return err
	}
	if err := m.kube.StartKeeper(ctx, lg, tok); err != nil {
		return err
	}
	m.mu.Lock()
	m.podAlive[lg.ID] = true
	m.hadKeepers = true
	m.forceSync = true
	m.mu.Unlock()
	return nil
}

func (m *keeperManager) SyncKeepers(ctx context.Context, live map[domain.LoginID]domain.Login) error {
	if m.kube == nil {
		return nil
	}
	keep := make(map[domain.LoginID]bool, len(live))
	for id, lg := range live {
		if m.kube.HasKeeper(lg.Harness) {
			keep[id] = true
		}
	}
	now := m.now()
	m.mu.Lock()
	if len(keep) == 0 && !m.hadKeepers {
		m.mu.Unlock()
		return nil
	}
	if !m.forceSync && !m.lastSync.IsZero() && now.Sub(m.lastSync) < m.syncEvery && len(keep) == len(m.podAlive) {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	running, err := m.kube.SyncKeepers(ctx, keep)
	if running != nil {
		m.mu.Lock()
		m.podAlive = running
		m.hadKeepers = len(running) > 0 || len(keep) > 0
		if err == nil {
			m.lastSync = now
			m.forceSync = false
		}
		m.mu.Unlock()
	}
	return err
}

func (m *keeperManager) Deliver(ctx context.Context, run domain.PodRunID, loginID domain.LoginID) error {
	cred, vu, err := m.st.LoginCredential(ctx, loginID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	m.gw.Deliver(run, runnerwire.ToRunner{
		Type:       runnerwire.TypeCredential,
		LoginID:    string(loginID),
		Credential: cred,
		ValidUntil: &vu,
	})
	return nil
}

// listen listens on addr, a TCP address, or takes over the listening socket
// it names, fd:N: the starter keeps the socket open across restarts, so the
// address is never free for another process to take.
func listen(addr string) (net.Listener, error) {
	fd, ok := strings.CutPrefix(addr, "fd:")
	if !ok {
		return net.Listen("tcp", addr)
	}
	n, err := strconv.Atoi(fd)
	if err != nil || n < 0 {
		return nil, fmt.Errorf("%q: want fd:N, N a file descriptor", addr)
	}
	f := os.NewFile(uintptr(n), addr)
	defer f.Close() // FileListener has its own copy
	ln, err := net.FileListener(f)
	if err == nil {
		err = accepting(ln)
	}
	if err != nil {
		if ln != nil {
			ln.Close()
		}
		return nil, fmt.Errorf("%s: %w", addr, err)
	}
	return ln, nil
}
