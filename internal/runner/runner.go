//go:build unix

// Package runner is the process in an agent pod: it runs the adapter
// (proto/adapter/SPEC.md) as its child and keeps one connection to the
// server's runner port (internal/runnerwire). Agent role only; the keeper
// role and credential delivery come with logins. It never interprets a
// harness.
//
// Three loops, and who owns what:
//
//	adapter reader   one per adapter process. Reads stdout lines, stamps the
//	                 time, hands them to the turn loop. Owns nothing.
//	turn loop        the only writer of the spool and of adapter stdin. Owns
//	                 "which turn is running". Applies the rules below.
//	link             the connection. Reads the spool, never writes records.
//	                 Owns the cursor (last seq sent on this connection).
//
// The spool is the queue between the turn loop and the link (spool.go).
//
// The server states what should be the case and may say it again. The turn
// loop ("end T as X": spool.End with a turn_end the runner writes itself):
//
//	from the server
//	  turn T   T is in the spool's turn log         ignore                                   (R1)
//	           another turn is running              Received(T); end T as failed (a server bug)
//	           else                                 Received(T); make sure an adapter runs (start,
//	                                                ready); write the turn command; T is running.
//	                                                No adapter: end T as failed
//	  stop T   T has ended                          ignore
//	           T is running                         Stop(T); write abort; start the StopGrace timer   (R2)
//	           T is not running                     Received(T); Stop(T); end T as aborted            (R2)
//
//	from the adapter (one line, already stamped)
//	  not valid (adapter.CheckLine), or its turn_id is not the running turn's,
//	  or a second ready, or longer than adapter.MaxLineBytes
//	           a turn is running                    do not spool it; kill the adapter; end the turn as
//	                                                failed "adapter broke <rule>: <detail>"          (R4)
//	           no turn is running                   log it, nothing else
//	  delta                                         hand to the link; never spooled
//	  turn_end                                      spool.End(T, at, line); no turn is running
//	  tool_start, tool_end with blob references     keep each file in the spool, rewrite the
//	                                                references (rewriteBlobs), spool.Append the
//	                                                new line. A reference that breaks blob.file,
//	                                                or a new line longer than MaxLineBytes: as
//	                                                not valid above (R4)
//	  any other                                     spool.Append(at, line)
//
//	adapter exited or closed stdout
//	           a turn is running                    end it: aborted if Stop(T) was noted, else failed (R3)
//	StopGrace passed and the turn still runs        kill the adapter; end the turn as aborted
//	ctx ended                                       close stdin; after ExitGrace kill the adapter; end the
//	                                                running turn (aborted if told to stop, else failed
//	                                                "runner stopped"); give the link ExitGrace to send
//	                                                what is left; return nil
//
// And at the first hello of a process, before any turn: every turn of
// spool.Unended() is ended, aborted if it was told to stop, else failed
// "runner restarted". So every received turn gets exactly one turn_end (R3),
// and a turn starts at most once per pod run: Received is on disk before the
// turn command is written.
//
// An adapter that exited or was killed is started again for the next turn
// (SPEC.md session.resume is what makes that safe). Killing means the
// process group.
//
// The link uploads the blobs in the spool before it sends any record, so a
// record reaches the server after the blobs it names (link.go).
//
// Not here yet: credentials and the keeper role.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/proto/adapter"
)

// Config is everything a runner is told. cmd/factory-runner fills it from
// the environment and from the arguments after "--". The adapter gets the
// runner's whole environment and working directory.
type Config struct {
	RunnerURL string // ws:// or wss:// address of the runner port
	Token     string // the pod token (the one the factory CLI in the pod uses)
	PodRun    string // the pod run the token belongs to
	// SpoolDir is the runner's own directory: it refuses one that holds
	// other files, and uses SpoolDir/<PodRun>/. Spools of other pod runs are
	// never deleted, so it belongs where it ends with the pod (emptyDir).
	SpoolDir string
	// BlobDir is FACTORY_BLOB_DIR, where the adapter writes the files it
	// refers to (SPEC.md section 5). The adapter is given this value.
	BlobDir        string
	CredentialFile string
	Workspace      string
	SessionDir     string
	ContextScope   string
	Adapter        []string  // the adapter command
	Log            io.Writer // the runner's own lines and the adapter's stderr; nil = os.Stderr

	// Zero means the default. Tests shorten them.
	StopGrace    time.Duration // 30s: from abort on stdin to killing the adapter. Well under the server's AbortGrace (2m)
	ReadyTimeout time.Duration // 30s: adapter start to its ready line
	ExitGrace    time.Duration // 10s: stdin closed to killing the adapter, and the last flush on shutdown
}

// Fatal results of RunAgent; cmd/factory-runner maps them to exit codes. The
// server ends the pod run by its own deadline.
var (
	// ErrRunEnded: the runner port answered 401. A pod run that ended does
	// not come back, so dialling again is pointless.
	ErrRunEnded = errors.New("runner: the server does not know this pod run any more")
	// ErrSpoolMismatch: the server named a stored seq this spool cannot
	// continue from: the spool is not the one this pod run has been writing.
	ErrSpoolMismatch = errors.New("runner: the spool is not the one this pod run has been writing")
	// ErrWrongPodRun: the hello names another pod run than PodRun, so the
	// token and the pod run do not belong together. Nothing was acked or
	// deleted.
	ErrWrongPodRun = errors.New("runner: the token belongs to another pod run")
)

type agent struct {
	cfg  Config
	log  *log.Logger
	sp   *spool
	link *link

	ch      *child // nil while no adapter runs
	run     *running
	graceC  <-chan time.Time
	started bool // the first hello came, the last process's turns are ended
}

type running struct {
	id   string
	stop bool
}

// RunAgent runs until ctx ends (nil), or until a fatal state: one of the
// errors above, a spool it cannot open, lock or write.
func RunAgent(ctx context.Context, cfg Config) error {
	if !adapter.ValidID(cfg.PodRun) {
		return fmt.Errorf("runner: pod run %q is not an id", cfg.PodRun)
	}
	if !filepath.IsAbs(cfg.BlobDir) {
		return fmt.Errorf("runner: the blob directory %q is not an absolute path", cfg.BlobDir)
	}
	if cfg.Log == nil {
		cfg.Log = os.Stderr
	}
	cfg.StopGrace = orDefault(cfg.StopGrace, 30*time.Second)
	cfg.ReadyTimeout = orDefault(cfg.ReadyTimeout, 30*time.Second)
	cfg.ExitGrace = orDefault(cfg.ExitGrace, 10*time.Second)
	a := &agent{cfg: cfg, log: log.New(cfg.Log, "factory-runner: ", log.LstdFlags)}
	sp, err := openSpool(cfg.SpoolDir, cfg.PodRun, a.log)
	if err != nil {
		return fmt.Errorf("runner: %w", err)
	}
	defer sp.close()
	a.sp = sp

	linkCtx, stopLink := context.WithCancel(context.Background())
	defer stopLink()
	a.link = newLink(cfg, sp, a.log)
	go a.link.run(linkCtx)

	if err := a.ensureAdapter(ctx); err != nil {
		a.log.Printf("%v; the next turn tries again", err)
	}
	err = a.loop(ctx)
	if err == nil {
		err = a.shutdown()
	}
	a.stopAdapter(a.cfg.ExitGrace) // on every way out, fatal ones too
	stopLink()
	<-a.link.done
	return err
}

func orDefault(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

func (a *agent) loop(ctx context.Context) error {
	for {
		var lines chan line
		if a.ch != nil {
			lines = a.ch.lines
		}
		var err error
		select {
		case <-ctx.Done():
			return nil
		case <-a.link.failed:
			err = a.link.err
		case m := <-a.link.in:
			err = a.fromServer(ctx, m)
		case l, ok := <-lines:
			if ok {
				err = a.fromAdapter(l)
			} else {
				err = a.adapterGone()
			}
		case <-a.graceC:
			a.graceC = nil
			a.log.Printf("turn %s did not stop within %s; killing the adapter", a.run.id, a.cfg.StopGrace)
			a.discardAdapter()
			err = a.endRunning()
		}
		if err != nil {
			return err
		}
	}
}

func (a *agent) fromServer(ctx context.Context, m runnerwire.ToRunner) error {
	if m.Type == helloType {
		if a.started {
			return nil
		}
		a.started = true
		for _, t := range a.sp.Unended() {
			if err := a.end(t.Turn, t.Stop, "runner restarted"); err != nil {
				return err
			}
		}
		return nil
	}
	if m.Type == runnerwire.TypeCredential {
		if a.cfg.CredentialFile == "" || len(m.Credential) == 0 {
			a.log.Printf("ignoring credential message (credential_file=%q len=%d)", a.cfg.CredentialFile, len(m.Credential))
			return nil
		}
		return writeCredentialFile(a.cfg.CredentialFile, m.Credential)
	}
	if !adapter.ValidID(m.TurnID) {
		a.log.Printf("ignoring a %q without a valid turn id", m.Type)
		return nil // no turn_end could carry it
	}
	t := m.TurnID
	mark, known := a.sp.Turn(t)
	switch m.Type {
	case runnerwire.TypeTurn:
		if known {
			return nil // R1
		}
		if err := a.sp.Received(t); err != nil {
			return err
		}
		switch {
		case a.run != nil:
			return a.end(t, false, fmt.Sprintf("the server sent turn %s while turn %s runs (a server bug)", t, a.run.id))
		case !adapter.ValidID(m.SessionID):
			return a.end(t, false, "the turn's session_id is not an id")
		case m.Model == "":
			return a.end(t, false, "the turn has no model")
		}
		if err := a.ensureAdapter(ctx); err != nil {
			return a.end(t, false, err.Error())
		}
		a.run = &running{id: t}
		instr := buildContextInstructions(a.cfg.Workspace, a.cfg.ContextScope, m.Instructions)
		a.ch.send(adapter.Command{Type: adapter.CmdTurn, TurnID: t, SessionID: m.SessionID, Input: m.Input, Model: m.Model, Instructions: instr})
	case runnerwire.TypeStop: // R2
		switch {
		case known && mark.End != 0:
		case a.run != nil && a.run.id == t:
			if a.run.stop {
				return nil
			}
			if err := a.sp.Stop(t); err != nil {
				return err
			}
			a.run.stop = true
			a.ch.send(adapter.Command{Type: adapter.CmdAbort, TurnID: t})
			a.graceC = time.After(a.cfg.StopGrace)
		default:
			if err := a.sp.Stop(t); err != nil { // received and stopped, in one mark
				return err
			}
			return a.end(t, true, "")
		}
	default:
		a.log.Printf("ignoring server message %q", m.Type)
	}
	return nil
}

func (a *agent) fromAdapter(l line) error {
	if l.err != nil {
		return a.broke(adapter.RuleLineJSON, l.err.Error())
	}
	ev, vs := adapter.CheckLine(l.raw)
	switch {
	case len(vs) > 0:
		return a.broke(vs[0].Rule, vs[0].Detail)
	case ev.Type == adapter.EvReady:
		return a.broke(adapter.RuleReadyOnce, "a second ready")
	case a.run == nil:
		a.log.Printf("adapter printed a %q line between turns; dropped", ev.Type)
		return nil
	case ev.TurnID != a.run.id: // R4
		return a.broke(adapter.RuleTurnID, fmt.Sprintf("a %s line for turn %q", ev.Type, ev.TurnID))
	case ev.Type == adapter.EvDelta:
		a.link.live(l.at, l.raw)
		return nil
	case ev.Type == adapter.EvTurnEnd:
		a.run, a.graceC = nil, nil
		return a.sp.End(ev.TurnID, l.at, l.raw)
	}
	var kept []keptBlob
	defer func() { a.sp.Discard(kept) }() // a no-op for the ones Append moved
	out, err := rewriteBlobs(l.raw, ev.Type, func(name, mediaType string) (domain.BlobRef, error) {
		k, err := keepBlob(a.sp, a.cfg.BlobDir, name)
		if err != nil {
			return domain.BlobRef{}, err
		}
		kept = append(kept, k)
		return domain.BlobRef{Blob: k.name, MediaType: mediaType, Bytes: k.n}, nil
	})
	switch {
	case errors.Is(err, errBlob):
		return a.broke(adapter.RuleBlobFile, err.Error())
	case err != nil:
		return err
	case len(out) > adapter.MaxLineBytes: // the gateway would refuse it and end the run
		return a.broke(adapter.RuleBlobFile, fmt.Sprintf("with its blob references rewritten the line is %d bytes, more than %d", len(out), adapter.MaxLineBytes))
	}
	_, err = a.sp.Append(l.at, out, kept...)
	return err
}

// broke: the adapter broke the protocol. With a turn running, the line is
// not spooled, the adapter is killed and the turn ends failed (R4).
func (a *agent) broke(rule, detail string) error {
	if a.run == nil {
		a.log.Printf("adapter broke %s between turns: %s", rule, detail)
		return nil
	}
	a.discardAdapter()
	r := a.run
	a.run, a.graceC = nil, nil
	return a.end(r.id, false, fmt.Sprintf("adapter broke %s: %s", rule, detail))
}

// adapterGone: stdout ended. The running turn ends (R3).
func (a *agent) adapterGone() error {
	ch := a.ch
	a.ch = nil
	ch.reap(a.cfg.ExitGrace)
	a.log.Printf("adapter exited: %v", exitText(ch.exit))
	if a.run == nil {
		return nil
	}
	return a.endRunning()
}

// endRunning ends the running turn: aborted if it was told to stop, else
// failed.
func (a *agent) endRunning() error {
	r := a.run
	a.run, a.graceC = nil, nil
	return a.end(r.id, r.stop, "adapter exited")
}

func exitText(err error) string {
	if err == nil {
		return "status 0"
	}
	return err.Error()
}

// end spools the runner's own turn_end for turn: aborted when told to stop,
// else failed with why.
func (a *agent) end(turn string, stop bool, why string) error {
	ev := adapter.Event{Type: adapter.EvTurnEnd, TurnID: turn, Outcome: adapter.OutcomeAborted}
	if !stop {
		ev.Outcome, ev.Error = adapter.OutcomeFailed, "runner: "+why
	}
	b, _ := json.Marshal(ev)
	return a.sp.End(turn, time.Now().UTC(), b)
}

// ensureAdapter starts the adapter if none runs and waits for its ready.
func (a *agent) ensureAdapter(ctx context.Context) error {
	if a.ch != nil {
		return nil
	}
	for _, dir := range []string{a.cfg.Workspace, a.cfg.SessionDir} {
		if dir != "" {
			if err := os.MkdirAll(dir, 0o775); err != nil {
				return fmt.Errorf("the adapter did not start: %w", err)
			}
		}
	}
	ch, err := startChild(a.cfg.Adapter, a.cfg.Workspace, a.cfg.BlobDir, a.cfg.CredentialFile, a.cfg.Log)
	if err != nil {
		return fmt.Errorf("the adapter did not start: %w", err)
	}
	timeout := time.NewTimer(a.cfg.ReadyTimeout)
	defer timeout.Stop()
	select {
	case l, ok := <-ch.lines:
		var why string
		switch ev, vs := adapter.CheckLine(l.raw); {
		case !ok:
			ch.discard()
			return fmt.Errorf("the adapter did not start: its stdout closed before ready (%s)", exitText(ch.exit))
		case l.err != nil:
			why = l.err.Error()
		case len(vs) > 0:
			why = vs[0].String()
		case ev.Type != adapter.EvReady || ev.Protocol != adapter.ProtocolVersion:
			why = fmt.Sprintf("its first line is not ready for protocol %d", adapter.ProtocolVersion)
		default:
			a.ch = ch
			return nil
		}
		ch.discard()
		return fmt.Errorf("the adapter did not start: %s", why)
	case <-timeout.C:
		ch.discard()
		return fmt.Errorf("the adapter did not start: no ready within %s", a.cfg.ReadyTimeout)
	case <-ctx.Done():
		ch.discard()
		return errors.New("the adapter did not start: the runner is stopping")
	case <-a.link.failed:
		ch.discard()
		return errors.New("the adapter did not start: the runner is stopping")
	}
}

func (a *agent) discardAdapter() {
	if a.ch != nil {
		a.ch.discard()
		a.ch = nil
	}
}

// stopAdapter closes stdin, gives the adapter d to exit, kills it after
// that, and returns once it is reaped.
func (a *agent) stopAdapter(d time.Duration) {
	if a.ch != nil {
		a.ch.reap(d)
		a.ch = nil
	}
}

// shutdown: close the adapter's stdin and let it finish for ExitGrace, still
// spooling what it prints; then kill it, end the running turn, and give the
// link ExitGrace to send what is left.
func (a *agent) shutdown() error {
	if a.ch != nil {
		a.ch.closeStdin()
		end := time.Now().Add(a.cfg.ExitGrace)
		deadline := time.NewTimer(a.cfg.ExitGrace)
		defer deadline.Stop()
	wait:
		for a.ch != nil {
			select {
			case l, ok := <-a.ch.lines:
				if !ok {
					break wait // stdout closed; the process may still run
				}
				if err := a.fromAdapter(l); err != nil {
					return err
				}
			case <-deadline.C:
				break wait
			}
		}
		a.stopAdapter(time.Until(end))
	}
	if a.run != nil {
		r := a.run
		a.run = nil
		if err := a.end(r.id, r.stop, "runner stopped"); err != nil {
			return err
		}
	}
	a.link.flush(a.cfg.ExitGrace)
	return nil
}
