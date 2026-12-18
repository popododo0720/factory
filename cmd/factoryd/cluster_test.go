package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/popododo0720/factory/internal/api"
	"github.com/popododo0720/factory/internal/compute"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	wire "github.com/popododo0720/factory/proto/api"
)

// kubeAPI is the Kubernetes API as factoryd's pod reaches it: over TLS, on
// the CA and with the token of the service account it mounts, core/v1 in the
// agents' namespace. It keeps objects by resource and name: create (409 if
// the name is there), list by the managed-by label, delete by name on its
// UID. It holds no Kubernetes types: only internal/compute imports them, in
// tests too (internal/archtest). internal/compute's kube_test holds each
// call to the letter; this one is for factoryd's wiring.
type kubeAPI struct {
	t     *testing.T
	ns    string
	token string
	srv   *httptest.Server

	mu      sync.Mutex
	calls   int                                  // every request, answered or not
	objs    map[string]map[string]map[string]any // resource, name: the object
	nodes   []map[string]any
	creates []string // "resource name", in order
	uids    int
	hold    func(r *http.Request) bool // a request it never answers (till the test ends)
	held    chan struct{}              // closed at the end: lets the held go
}

func newKubeAPI(t *testing.T, ns, token string) *kubeAPI {
	k := &kubeAPI{t: t, ns: ns, token: token, objs: map[string]map[string]map[string]any{}, held: make(chan struct{})}
	k.srv = httptest.NewTLSServer(http.HandlerFunc(k.serve))
	t.Cleanup(k.srv.Close)
	t.Cleanup(func() { close(k.held) }) // before Close, which waits for the handlers
	return k
}

// account writes k's service account as Kubernetes mounts it, points serve
// at it and sets the API server's address as the kubelet does.
func (k *kubeAPI) account(t *testing.T) {
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: k.srv.Certificate().Raw})
	if os.WriteFile(filepath.Join(dir, "token"), []byte(k.token), 0o600) != nil || os.WriteFile(filepath.Join(dir, "ca.crt"), ca, 0o600) != nil {
		t.Fatal("writing the service account")
	}
	useAccount(t, dir)
	host, port, _ := net.SplitHostPort(k.srv.Listener.Addr().String())
	t.Setenv("KUBERNETES_SERVICE_HOST", host)
	t.Setenv("KUBERNETES_SERVICE_PORT", port)
}

func useAccount(t *testing.T, dir string) {
	old := serviceAccountDir
	serviceAccountDir = dir
	t.Cleanup(func() { serviceAccountDir = old })
}

func (k *kubeAPI) serve(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	k.calls++
	if k.hold != nil && k.hold(r) {
		k.mu.Unlock()
		<-k.held
		return
	}
	defer k.mu.Unlock()
	status := func(code int, reason string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{"kind": "Status", "apiVersion": "v1", "metadata": map[string]any{}, "status": "Failure", "reason": reason, "code": code})
	}
	if r.Header.Get("Authorization") != "Bearer "+k.token {
		k.t.Errorf("%s %s without the account's token", r.Method, r.URL.Path)
		status(http.StatusUnauthorized, "Unauthorized")
		return
	}
	if r.URL.Path == "/api/v1/nodes" && r.Method == http.MethodGet {
		items := k.nodes
		if items == nil {
			items = []map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"kind": "NodeList", "apiVersion": "v1", "metadata": map[string]any{}, "items": items})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/"+k.ns+"/"), "/")
	if !strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/"+k.ns+"/") || len(parts) > 2 {
		k.t.Errorf("%s %s: not core/v1 in %s", r.Method, r.URL.Path, k.ns)
		status(http.StatusNotFound, "NotFound")
		return
	}
	res := parts[0]
	if k.objs[res] == nil {
		k.objs[res] = map[string]map[string]any{}
	}
	body, _ := io.ReadAll(r.Body)
	switch {
	case r.Method == http.MethodPost && len(parts) == 1:
		var o map[string]any
		json.Unmarshal(body, &o)
		meta, _ := o["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		if _, ok := k.objs[res][name]; ok || name == "" {
			status(http.StatusConflict, "AlreadyExists")
			return
		}
		k.uids++
		meta["uid"] = fmt.Sprintf("uid-%d", k.uids)
		k.objs[res][name] = o
		k.creates = append(k.creates, res+" "+name)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(o)
	case r.Method == http.MethodGet && len(parts) == 1 && (res == "pods" || res == "secrets"):
		wantLabel := compute.ManagedBy
		if r.URL.Query().Get("labelSelector") == compute.LabelManagedBy+"="+compute.KeeperManagedBy {
			wantLabel = compute.KeeperManagedBy
		}
		items := []any{}
		for _, name := range slices.Sorted(func(yield func(string) bool) {
			for n := range k.objs[res] {
				if !yield(n) {
					return
				}
			}
		}) {
			o := k.objs[res][name]
			labels, _ := o["metadata"].(map[string]any)["labels"].(map[string]any)
			if labels[compute.LabelManagedBy] == wantLabel {
				items = append(items, o)
			}
		}
		kind := map[string]string{"pods": "PodList", "secrets": "SecretList"}[res]
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"kind": kind, "apiVersion": "v1", "metadata": map[string]any{}, "items": items})
	case r.Method == http.MethodDelete && len(parts) == 2 && (res == "pods" || res == "secrets"):
		var opts struct {
			Preconditions struct{ UID string }
		}
		json.Unmarshal(body, &opts)
		o, ok := k.objs[res][parts[1]]
		switch {
		case !ok:
			status(http.StatusNotFound, "NotFound")
		case opts.Preconditions.UID != o["metadata"].(map[string]any)["uid"]:
			status(http.StatusConflict, "Conflict")
		default:
			delete(k.objs[res], parts[1])
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"kind": "Status", "apiVersion": "v1", "metadata": map[string]any{}, "status": "Success"})
		}
	default:
		k.t.Errorf("%s %s: not a call the chart's Role gives the server", r.Method, r.URL.Path)
		status(http.StatusForbidden, "Forbidden")
	}
}

// requests is how many requests reached k.
func (k *kubeAPI) requests() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.calls
}

// made is every object k was asked to create, as "resource name", in order.
func (k *kubeAPI) made() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.creates)
}

func (k *kubeAPI) has(res, name string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.objs[res][name]
	return ok
}

// deletePod is someone deleting the pod (kubectl delete pod).
func (k *kubeAPI) deletePod(name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.objs["pods"], name)
}

// waitFor waits for ok; the bound only judges a failure.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// clusterConfig is a config with "cluster", for kubeAPI's namespace.
const clusterConfig = `{"namespace":"agents-x","runtimeClass":"rc-x","runnerImage":"registry.example/runner:1","runnerURL":"ws://h:1","workspace":` + goodWorkspace + `}`

// serveCluster runs factoryd serve on db with clusterConfig until end, which
// wants exit 0 and, when the test failed, logs what serve printed.
func serveCluster(t *testing.T, db string) (logs func() string, end func()) {
	sctx, stop := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan int, 1)
	cfg := config(t, withCluster(goodHarnesses, clusterConfig))
	go func() {
		done <- run(sctx, []string{"serve", "--db", db, "--api-addr", "127.0.0.1:0", "--runner-addr", "127.0.0.1:0", "--blob-dir", t.TempDir(), "--config", cfg}, io.Discard, pw)
		pw.Close()
	}()
	var b bytes.Buffer
	var mu sync.Mutex
	go func() {
		s := bufio.NewScanner(pr)
		for s.Scan() {
			mu.Lock()
			b.WriteString(s.Text() + "\n")
			mu.Unlock()
		}
	}()
	logs = func() string {
		mu.Lock()
		defer mu.Unlock()
		return b.String()
	}
	var once sync.Once
	end = func() {
		once.Do(func() {
			stop()
			if code := <-done; code != 0 {
				t.Errorf("serve: exit %d", code)
			}
			if t.Failed() {
				t.Logf("factoryd:\n%s", logs())
			}
		})
	}
	return logs, end
}

// spawnAlways makes an always agent "lead" in db.
func spawnAlways(t *testing.T, db string) domain.AgentID {
	ctx := context.Background()
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := api.New(st, api.Rules{Harnesses: map[domain.HarnessName]bool{"pi": true}, Limits: domain.Limits{MaxRunningPods: 2, MaxAlwaysOnPods: 1}}, nil, nil)
	lead, err := svc.Spawn(ctx, domain.UserPrincipal("dv_1"), domain.SpawnRequest{Name: "lead", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.AlwaysOn}})
	if err != nil {
		t.Fatal(err)
	}
	return lead.ID
}

// pods is the name of every pod k was asked to create, in order.
func (k *kubeAPI) pods() []string {
	var out []string
	for _, m := range k.made() {
		if name, ok := strings.CutPrefix(m, "pods "); ok {
			out = append(out, name)
		}
	}
	return out
}

// Without "cluster" there is no Cluster: an interface that is nil, not a nil
// *Kube in it, which the loop would take for a cluster.
func TestNoClusterIsNil(t *testing.T) {
	useAccount(t, t.TempDir()) // empty: a Kube could not be made of it anyway
	if c, err := clusterOf(nil, serviceAccountDir); c != nil || err != nil {
		t.Errorf("clusterOf(nil) = %#v, %v; want nil, nil", c, err)
	}
}

// With "cluster", serve stops before it opens the database when the pod's
// service account cannot be used, with exit 1 and what is wrong.
func TestServeNeedsTheServiceAccount(t *testing.T) {
	k := newKubeAPI(t, "agents-x", "sa-token")
	for _, c := range []struct {
		name, want string
		breakIt    func(t *testing.T, dir string)
	}{
		{"not in a pod", "not in a pod", func(t *testing.T, _ string) { t.Setenv("KUBERNETES_SERVICE_HOST", "") }},
		{"no token", "token", func(_ *testing.T, d string) { os.Remove(filepath.Join(d, "token")) }},
		{"an empty token", "is empty", func(_ *testing.T, d string) { os.WriteFile(filepath.Join(d, "token"), nil, 0o600) }},
		{"no CA", "ca.crt", func(_ *testing.T, d string) { os.Remove(filepath.Join(d, "ca.crt")) }},
		{"a CA that is no certificate", "holds no PEM certificate", func(_ *testing.T, d string) { os.WriteFile(filepath.Join(d, "ca.crt"), []byte("x"), 0o600) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			k.account(t)
			c.breakIt(t, serviceAccountDir)
			db := filepath.Join(t.TempDir(), "factory.db")
			var errb bytes.Buffer
			code := run(context.Background(), []string{"serve", "--db", db, "--api-addr", "127.0.0.1:0", "--runner-addr", "127.0.0.1:0", "--blob-dir", t.TempDir(),
				"--config", config(t, withCluster(goodHarnesses, clusterConfig))}, io.Discard, &errb)
			if code != 1 || !strings.HasPrefix(errb.String(), "factoryd: cluster: compute: ") || !strings.Contains(errb.String(), c.want) || strings.Contains(errb.String(), "sa-token") {
				t.Errorf("exit %d, %q; want 1 and an error naming %q", code, errb.String(), c.want)
			}
			if _, err := os.Stat(db); !os.IsNotExist(err) {
				t.Errorf("the database was opened: %v", err)
			}
		})
	}
	if n := k.requests(); n != 0 {
		t.Errorf("%d requests reached the API", n)
	}
}

// With "cluster", serve's loop starts the pods itself, through the pod's
// service account: an always agent gets its claim, token secret and pod; a
// pod someone deletes ends its run (pod_gone), the next pass starts a new
// one, and the old run's secret is deleted.
func TestServeStartsPodsInTheCluster(t *testing.T) {
	k := newKubeAPI(t, "agents-x", "sa-token")
	k.account(t)
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "factory.db")
	lead := spawnAlways(t, db)
	_, end := serveCluster(t, db)
	defer end()

	waitFor(t, "the first pod", func() bool { return len(k.pods()) == 1 })
	first := k.pods()[0]
	claim := compute.ClaimName(lead)
	if got, want := k.made(), []string{"persistentvolumeclaims " + claim, "secrets " + first, "pods " + first}; !slices.Equal(got, want) {
		t.Errorf("made %q, want the claim, the token secret and the pod, in that order", got)
	}
	k.deletePod(first)
	waitFor(t, "a new pod after the first was deleted", func() bool { return len(k.pods()) == 2 })
	if second := k.pods()[1]; second == first {
		t.Errorf("the new pod has the deleted one's name %s: want a new run", second)
	}
	waitFor(t, "the old run's secret deleted", func() bool { return !k.has("secrets", first) })
	if !k.has("persistentvolumeclaims", claim) || k.has("pods", first) {
		t.Error("want the claim kept and the old pod gone")
	}

	// What the store holds: two runs of the agent, the first ended pod_gone.
	end()
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	evs, _, err := st.EventsAfter(ctx, 0, store.EventFilter{Types: []string{"pod_started", "pod_stopped"}}, 100)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range evs {
		var p struct{ Reason string }
		json.Unmarshal(e.Payload, &p)
		got = append(got, strings.TrimSpace(e.Type+" "+p.Reason))
	}
	if len(got) < 3 || !slices.Equal(got[:3], []string{"pod_started", "pod_stopped " + compute.GonePod, "pod_started"}) {
		t.Errorf("records %q, want pod_started, pod_stopped %s, pod_started", got, compute.GonePod)
	}
}

// A request the API server never answers ends at compute's bound, and the
// loop goes on (review #120 r1). The first pod listing (the first pass's
// Sync) is held and never answered; an always agent made meanwhile still
// gets its pod, and the pass that waited says why it failed.
func TestAHungClusterCallEnds(t *testing.T) {
	k := newKubeAPI(t, "agents-x", "sa-token")
	heldOne := false
	k.hold = func(r *http.Request) bool { // under k.mu
		if !heldOne && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods") {
			heldOne = true
			return true
		}
		return false
	}
	k.account(t)
	db := filepath.Join(t.TempDir(), "factory.db")
	logs, end := serveCluster(t, db)
	defer end()
	waitFor(t, "the first pod listing", func() bool {
		k.mu.Lock()
		defer k.mu.Unlock()
		return heldOne
	})
	spawnAlways(t, db) // another connection: the server's timed pass reads it
	waitFor(t, "the agent's pod, the first listing still unanswered", func() bool { return len(k.pods()) == 1 })
	if !strings.Contains(logs(), "compute: listing the pods: ") {
		t.Errorf("the failed pass is not in the log:\n%s", logs())
	}
}

func TestServeRespectsNodeCapacityAndSetsResourcesAndPriority(t *testing.T) {
	k := newKubeAPI(t, "agents-x", "sa-token")
	k.nodes = []map[string]any{{
		"metadata": map[string]any{"name": "n1"},
		"status": map[string]any{
			"allocatable": map[string]any{"cpu": "600m", "memory": "4Gi"},
			"conditions":  []map[string]any{{"type": "Ready", "status": "True"}},
		},
	}}
	k.account(t)
	db := filepath.Join(t.TempDir(), "factory.db")
	ctx := context.Background()
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.New(st, api.Rules{Harnesses: map[domain.HarnessName]bool{"pi": true}, Limits: domain.Limits{MaxRunningPods: 6, MaxAlwaysOnPods: 2}}, nil, nil)
	if _, err := svc.Spawn(ctx, domain.UserPrincipal("dv_1"), domain.SpawnRequest{Name: "lead", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.AlwaysOn}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Spawn(ctx, domain.UserPrincipal("dv_1"), domain.SpawnRequest{Name: "lead-2", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.AlwaysOn}}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Allocatable = 600m - 250m reserve = 350m => fits 1 pod costing 350m, NOT 2!
	sctx, stop := context.WithCancel(ctx)
	done := make(chan int, 1)
	cfg := config(t, withCluster(goodHarnesses, fullCluster))
	blobDir := t.TempDir()
	pr, pw := io.Pipe()
	var errb bytes.Buffer
	var errMu sync.Mutex
	go func() {
		s := bufio.NewScanner(pr)
		for s.Scan() {
			errMu.Lock()
			errb.WriteString(s.Text() + "\n")
			errMu.Unlock()
		}
	}()
	go func() {
		done <- run(sctx, []string{"serve", "--db", db, "--api-addr", "127.0.0.1:0", "--runner-addr", "127.0.0.1:0", "--blob-dir", blobDir, "--config", cfg}, io.Discard, pw)
		pw.Close()
	}()
	defer func() {
		stop()
		if code := <-done; code != 0 {
			t.Errorf("serve: exit %d", code)
		}
		if t.Failed() {
			errMu.Lock()
			t.Logf("factoryd:\n%s", errb.String())
			errMu.Unlock()
		}
	}()

	waitFor(t, "one pod fitting node capacity", func() bool { return len(k.pods()) == 1 })
	time.Sleep(150 * time.Millisecond)
	if got := len(k.pods()); got != 1 {
		t.Fatalf("expected 1 pod under 350m capacity, got %d", got)
	}
	pods := k.pods()
	k.mu.Lock()
	podObj := k.objs["pods"][pods[0]]
	k.mu.Unlock()
	spec, _ := podObj["spec"].(map[string]any)
	if pc, _ := spec["priorityClassName"].(string); pc != "factory-always-on" {
		t.Errorf("priorityClassName = %q, want factory-always-on", pc)
	}
	cs, _ := spec["containers"].([]any)
	c0, _ := cs[0].(map[string]any)
	res, _ := c0["resources"].(map[string]any)
	req, _ := res["requests"].(map[string]any)
	if req["cpu"] != "250m" || req["memory"] != "256Mi" {
		t.Errorf("container requests = %v", req)
	}

	k.mu.Lock()
	k.nodes[0]["status"].(map[string]any)["allocatable"].(map[string]any)["cpu"] = "1000m"
	k.mu.Unlock()
	waitFor(t, "second pod once node expands", func() bool { return len(k.pods()) == 2 })
}

func TestServeSpawnsEphemeralEvalPodAndDeletesDone(t *testing.T) {
	k := newKubeAPI(t, "agents-x", "sa-token")
	k.account(t)
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "factory.db")

	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.New(st, api.Rules{Harnesses: map[domain.HarnessName]bool{"pi": true}, Limits: domain.Limits{MaxRunningPods: 4, MaxAlwaysOnPods: 1, MaxDepth: 3, MaxChildren: 4}}, nil, nil)
	l3, err := svc.Spawn(ctx, domain.UserPrincipal("dv_1"), domain.SpawnRequest{Name: "l3", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.AlwaysOn}})
	if err != nil {
		t.Fatal(err)
	}
	l4, err := svc.Spawn(ctx, domain.UserPrincipal("dv_1"), domain.SpawnRequest{Parent: &l3.ID, Name: "l4", Harness: "pi", Model: "m", Lifetime: domain.Standing{Pod: domain.OnDemand}})
	if err != nil {
		t.Fatal(err)
	}
	w, err := svc.CreateWatch(ctx, domain.UserPrincipal("dv_1"), wire.CreateWatchRequest{
		Agent:           string(l4.ID),
		CheckPrompt:     "run check",
		EvalCommand:     "go test ./...",
		IntervalS:       1,
		MaxRepeatErrors: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Dispatch l4 check turn and complete it so serve()'s watch ticker immediately launches Sealed Eval.
	if err := svc.TickWatches(ctx); err != nil {
		t.Fatal(err)
	}
	wCur, err := svc.GetWatch(ctx, domain.UserPrincipal("dv_1"), w.ID)
	if err != nil || wCur.ActiveTurn == nil {
		t.Fatalf("watch check turn missing: %+v err=%v", wCur, err)
	}
	rL4, _, err := svc.NewPodRun(ctx, l4.ID, "pi:1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Schedule(ctx, time.Now(), func(domain.Snapshot) domain.Plan {
		return domain.Plan{Dispatch: []domain.TurnID{*wCur.ActiveTurn}}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendAdapterEvents(ctx, l4.ID, rL4, []domain.Event{{
		Agent: l4.ID, Turn: *wCur.ActiveTurn, Source: domain.SourceAdapter, PodRun: rL4, Seq: 1, At: time.Now(), Type: "turn_end",
		Payload: json.RawMessage(`{"type":"turn_end","turn_id":"` + string(*wCur.ActiveTurn) + `","outcome":"completed","final_text":"done"}`),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.EndPodRun(ctx, rL4, "", "idle"); err != nil {
		t.Fatal(err)
	}
	st.Close()

	_, end := serveCluster(t, db)
	defer end()

	// serve() runs svc.TickWatches -> spawns root OneTask eval agent + Control Loop starts its pod WITHOUT a PVC!
	l3Pod := ""
	waitFor(t, "l3 and eval pods created", func() bool { return len(k.pods()) >= 2 })
	for _, m := range k.made() {
		if strings.HasPrefix(m, "persistentvolumeclaims agent-") {
			if strings.Contains(m, compute.ClaimName(l4.ID)) {
				t.Fatalf("unexpected l4 pvc in %v", k.made())
			}
		}
	}
	pvcCount := 0
	for _, m := range k.made() {
		if strings.HasPrefix(m, "persistentvolumeclaims ") {
			pvcCount++
		}
	}
	if pvcCount != 1 {
		t.Fatalf("expected only 1 PVC (for standing l3, none for OneTask eval), got %d in %v", pvcCount, k.made())
	}
	for _, p := range k.pods() {
		k.mu.Lock()
		po := k.objs["pods"][p]
		k.mu.Unlock()
		ann, _ := po["metadata"].(map[string]any)["annotations"].(map[string]any)
		if ann["factory/agent-id"] == string(l3.ID) {
			l3Pod = p
		}
	}
	if l3Pod == "" {
		t.Fatalf("l3 pod not found among %v", k.pods())
	}
	end()

	st2, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	svc2 := api.New(st2, api.Rules{Harnesses: map[domain.HarnessName]bool{"pi": true}, Limits: domain.Limits{MaxRunningPods: 4, MaxAlwaysOnPods: 1}}, nil, nil)
	gotW, err := svc2.GetWatch(ctx, domain.UserPrincipal("dv_1"), w.ID)
	if err != nil || gotW.State != domain.WatchEvaluating || gotW.EvalAgent == nil {
		t.Fatalf("expected WatchEvaluating after serve ticker, got %+v err=%v", gotW, err)
	}
}

func TestServeStartsKeeperPodAndDeletesWhenLoginRemoved(t *testing.T) {
	k := newKubeAPI(t, "agents-x", "sa-token")
	k.account(t)
	db := filepath.Join(t.TempDir(), "factory.db")
	ctx := context.Background()
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.New(st, api.Rules{Harnesses: map[domain.HarnessName]bool{"h": true}, Limits: domain.Limits{MaxRunningPods: 4, MaxAlwaysOnPods: 1}}, nil, nil)
	login, err := svc.CreateLogin(ctx, domain.UserPrincipal("dv_1"), wire.CreateLoginRequest{Harness: "h", Group: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	sctx, stop := context.WithCancel(ctx)
	done := make(chan int, 1)
	keeperHarnesses := `{"h":{"image":"registry.example/h:1","adapter":["/a"],"keeper":["/k"]}}`
	cfg := config(t, withCluster(keeperHarnesses, clusterConfig))
	blobDir := t.TempDir()
	pr, pw := io.Pipe()
	var errb bytes.Buffer
	var errMu sync.Mutex
	go func() {
		s := bufio.NewScanner(pr)
		for s.Scan() {
			errMu.Lock()
			errb.WriteString(s.Text() + "\n")
			errMu.Unlock()
		}
	}()
	go func() {
		done <- run(sctx, []string{"serve", "--db", db, "--api-addr", "127.0.0.1:0", "--runner-addr", "127.0.0.1:0", "--blob-dir", blobDir, "--config", cfg}, io.Discard, pw)
		pw.Close()
	}()
	defer func() {
		stop()
		if code := <-done; code != 0 {
			t.Errorf("serve: exit %d", code)
		}
		if t.Failed() {
			errMu.Lock()
			t.Logf("factoryd:\n%s", errb.String())
			errMu.Unlock()
		}
	}()

	kname := compute.KeeperName(domain.LoginID(login.ID))
	lname := compute.LoginClaimName(domain.LoginID(login.ID))
	waitFor(t, "keeper pod, secret, and login claim created", func() bool {
		return k.has("pods", kname) && k.has("secrets", kname) && k.has("persistentvolumeclaims", lname)
	})
}
