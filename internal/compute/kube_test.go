package compute

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"

	"github.com/popododo0720/factory/internal/domain"
)

// granted is what the chart's Role gives the server's account in the
// agents' namespace (charts/factory/templates/server-rbac.yaml, the table
// internal/deploycheck holds the chart to). Every call Kube makes must be
// one of these: a get, a watch or a claim delete would be refused by the
// real API server, and a claim delete is what this stage must never do.
var granted = map[string][]string{
	"pods":                   {"create", "list", "delete"},
	"secrets":                {"create", "list", "delete"},
	"persistentvolumeclaims": {"create"},
	"nodes":                  {"list"},
}

type api struct {
	t     *testing.T
	ns    string
	srv   *httptest.Server
	mu    sync.Mutex
	objs  map[string]map[string]json.RawMessage // resource, name: the object
	nodes []corev1.Node
	sent  []json.RawMessage                 // the body of each create
	seen  []string                          // "verb resource [name]"
	errs  map[string]*apierrors.StatusError // "verb resource": the answer
	then  map[string]func()                 // "verb resource": run after answering it
}

func newAPI(t *testing.T, ns string, objs ...runtime.Object) *api {
	a := &api{t: t, ns: ns, objs: map[string]map[string]json.RawMessage{}, errs: map[string]*apierrors.StatusError{}, then: map[string]func(){}}
	for _, o := range objs {
		r := map[string]string{"*v1.Pod": "pods", "*v1.Secret": "secrets", "*v1.PersistentVolumeClaim": "persistentvolumeclaims"}[reflect.TypeOf(o).String()]
		b, err := json.Marshal(o)
		if err != nil || r == "" {
			t.Fatalf("object %T: %v", o, err)
		}
		a.put(r, o.(metav1.Object).GetName(), b)
	}
	a.srv = httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *api) put(r, name string, b json.RawMessage) {
	if a.objs[r] == nil {
		a.objs[r] = map[string]json.RawMessage{}
	}
	a.objs[r][name] = b
}

// kube is a Kube of cfg that talks to a.
func (a *api) kube(cfg Config) *Kube {
	k, err := newKube(&rest.Config{Host: a.srv.URL, QPS: -1}, cfg)
	if err != nil {
		a.t.Fatal(err)
	}
	return k
}

// fail makes a answer verb on resource with err.
func (a *api) fail(verb, resource string, err *apierrors.StatusError) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.errs[verb+" "+resource] = err
}

// calls is every request a saw, as "verb resource [name]" (the name of a
// create or delete; a list has none).
func (a *api) calls() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.seen)
}

// uid is the UID of the object a keeps under resource and name.
func (a *api) uid(resource, name string) types.UID {
	var o metav1.PartialObjectMetadata
	_ = json.Unmarshal(a.objs[resource][name], &o)
	return o.UID
}

func (a *api) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.t
	if r.URL.Path == "/api/v1/nodes" {
		if r.Method != http.MethodGet {
			t.Errorf("%s %s: nodes is list only", r.Method, r.URL.Path)
			answer(w, http.StatusMethodNotAllowed, metav1.Status{Status: metav1.StatusFailure})
			return
		}
		want := map[string][]string{"timeout": {callWithin.String()}}
		if q := r.URL.Query(); !reflect.DeepEqual(map[string][]string(q), want) {
			t.Errorf("list nodes with %v: want only %v", q, want)
		}
		a.seen = append(a.seen, "list nodes")
		if err := a.errs["list nodes"]; err != nil {
			answer(w, int(err.ErrStatus.Code), err.ErrStatus)
			return
		}
		answer(w, http.StatusOK, corev1.NodeList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NodeList"},
			Items:    a.nodes,
		})
		return
	}
	// /api/v1/namespaces/NS/RESOURCE[/NAME]
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/"), "/")
	if !strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/") || len(parts) < 2 || len(parts) > 3 {
		t.Errorf("%s %s: not a namespaced core/v1 path", r.Method, r.URL.Path)
		http.Error(w, "not here", http.StatusNotFound)
		return
	}
	ns, res, name := parts[0], parts[1], ""
	if len(parts) == 3 {
		name = parts[2]
	}
	verb := map[string]string{http.MethodPost: "create", http.MethodPut: "update", http.MethodPatch: "patch", http.MethodDelete: "delete", http.MethodGet: "get"}[r.Method]
	if verb == "get" && name == "" {
		verb = "list"
	}
	if verb == "delete" && name == "" {
		verb = "deletecollection"
	}
	if !slices.Contains(granted[res], verb) {
		t.Errorf("%s %s: not a right the chart gives the server", verb, res)
	}
	if ns != a.ns {
		t.Errorf("%s %s in %q: want the agents' namespace %q", verb, res, ns, a.ns)
	}
	body, _ := io.ReadAll(r.Body)
	if verb == "create" {
		// What the API server reads a create by: the media type, then the
		// object's apiVersion and kind.
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("create %s sent as %q, want application/json", res, ct)
		}
		var o metav1.PartialObjectMetadata
		if err := json.Unmarshal(body, &o); err != nil {
			t.Errorf("create %s: %v", res, err)
		}
		if want := map[string]string{"pods": "Pod", "secrets": "Secret", "persistentvolumeclaims": "PersistentVolumeClaim"}[res]; o.APIVersion != "v1" || o.Kind != want {
			t.Errorf("create %s sent apiVersion %q kind %q, want v1 %s", res, o.APIVersion, o.Kind, want)
		}
		name = o.Name
		a.sent = append(a.sent, body)
	}
	var del metav1.DeleteOptions
	if verb == "delete" {
		// Every delete is of the object listed: its UID as the condition.
		if err := json.Unmarshal(body, &del); err != nil || del.Preconditions == nil || del.Preconditions.UID == nil || *del.Preconditions.UID == "" {
			t.Errorf("delete %s %s with %q: want the listed UID as a precondition", res, name, body)
		}
	}
	wantLabel := ManagedBy
	if verb == "list" {
		// The label and the request's bound (client-go sends its Timeout as
		// the server's ?timeout=), and no resourceVersion: the most recent
		// state, a consistent read (as Sync's comment says).
		q := r.URL.Query()
		if sel := q.Get("labelSelector"); sel == LabelManagedBy+"="+KeeperManagedBy {
			wantLabel = KeeperManagedBy
		}
		want := map[string][]string{"labelSelector": {LabelManagedBy + "=" + wantLabel}, "timeout": {callWithin.String()}}
		if !reflect.DeepEqual(map[string][]string(q), want) {
			t.Errorf("list %s with %v: want only %v", res, q, want)
		}
	}
	a.seen = append(a.seen, strings.TrimSpace(verb+" "+res+" "+name))
	defer func() {
		if f := a.then[verb+" "+res]; f != nil {
			f()
		}
	}()
	if err := a.errs[verb+" "+res]; err != nil {
		answer(w, int(err.ErrStatus.Code), err.ErrStatus)
		return
	}
	gr := schema.GroupResource{Resource: res}
	switch verb {
	case "create":
		if _, ok := a.objs[res][name]; ok {
			answer(w, http.StatusConflict, apierrors.NewAlreadyExists(gr, name).ErrStatus)
			return
		}
		a.put(res, name, body)
		answer(w, http.StatusCreated, json.RawMessage(body))
	case "list":
		kind := map[string]string{"pods": "PodList", "secrets": "SecretList"}[res]
		// By name: the fake's choice (the API server promises no order; the
		// tests that read the order of deletes rely on this one).
		items := []json.RawMessage{}
		for _, n := range slices.Sorted(maps.Keys(a.objs[res])) {
			var o metav1.PartialObjectMetadata
			_ = json.Unmarshal(a.objs[res][n], &o)
			if o.Labels[LabelManagedBy] == wantLabel {
				items = append(items, a.objs[res][n])
			}
		}
		answer(w, http.StatusOK, map[string]any{"kind": kind, "apiVersion": "v1", "metadata": map[string]any{}, "items": items})
	case "delete":
		if _, ok := a.objs[res][name]; !ok {
			answer(w, http.StatusNotFound, apierrors.NewNotFound(gr, name).ErrStatus)
			return
		}
		if p := del.Preconditions; p != nil && p.UID != nil && *p.UID != a.uid(res, name) {
			answer(w, http.StatusConflict, apierrors.NewConflict(gr, name, fmt.Errorf("the UID in the precondition %s does not match %s", *p.UID, a.uid(res, name))).ErrStatus)
			return
		}
		delete(a.objs[res], name)
		answer(w, http.StatusOK, metav1.Status{Status: metav1.StatusSuccess})
	default:
		answer(w, http.StatusMethodNotAllowed, apierrors.NewMethodNotSupported(gr, verb).ErrStatus)
	}
}

func answer(w http.ResponseWriter, code int, v any) {
	if s, ok := v.(metav1.Status); ok {
		s.Kind, s.APIVersion = "Status", "v1"
		v = s
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

var errDown = apierrors.NewServiceUnavailable("the API server is away (under test)")

func TestStartMakesClaimSecretPodInOrder(t *testing.T) {
	cfg := goodConfig()
	a := newAPI(t, cfg.Namespace)
	if err := a.kube(cfg).Start(context.Background(), agent, run, token); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"create persistentvolumeclaims " + ClaimName(agent.ID),
		"create secrets " + Name(run),
		"create pods " + Name(run),
	}
	if got := a.calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls %q, want %q", got, want)
	}
	// What was sent is what the Build functions say, nothing added.
	wantPod, _ := BuildPod(agent, run, cfg)
	wantClaim, _ := BuildClaim(agent.ID, cfg)
	for i, want := range []runtime.Object{wantClaim, BuildToken(run, token, cfg), wantPod} {
		got := reflect.New(reflect.TypeOf(want).Elem()).Interface().(runtime.Object)
		if err := json.Unmarshal(a.sent[i], got); err != nil {
			t.Fatal(err)
		}
		// The codec writes the type (apiVersion, kind) the Build functions leave out.
		got.GetObjectKind().SetGroupVersionKind(want.GetObjectKind().GroupVersionKind())
		if g, w := mustJSON(t, got), mustJSON(t, want); g != w {
			t.Errorf("create %d sent\n%s\nwant\n%s", i, g, w)
		}
	}
}

func TestStartTakesAClaimThatIsThere(t *testing.T) {
	cfg := goodConfig()
	old, _ := BuildClaim(agent.ID, cfg)
	old.Annotations["kept"] = "the agent's folder from an earlier run"
	a := newAPI(t, cfg.Namespace, old)
	if err := a.kube(cfg).Start(context.Background(), agent, run, token); err != nil {
		t.Fatalf("Start with the claim already there: %v, want success", err)
	}
	if got := a.calls(); len(got) != 3 || got[1] != "create secrets "+Name(run) || got[2] != "create pods "+Name(run) {
		t.Errorf("calls %q: want the claim tried, then the secret and the pod", got)
	}
	if string(a.objs["persistentvolumeclaims"][ClaimName(agent.ID)]) != mustJSON(t, old) {
		t.Error("the claim that was there was replaced")
	}
}

func TestStartStopsAtTheFirstFailure(t *testing.T) {
	cfg := goodConfig()
	for _, c := range []struct {
		resource string
		want     []string // the calls made
	}{
		{"persistentvolumeclaims", []string{"create persistentvolumeclaims"}},
		{"secrets", []string{"create persistentvolumeclaims", "create secrets"}},
		{"pods", []string{"create persistentvolumeclaims", "create secrets", "create pods"}},
	} {
		a := newAPI(t, cfg.Namespace)
		a.fail("create", c.resource, errDown)
		err := a.kube(cfg).Start(context.Background(), agent, run, token)
		if !apierrors.IsServiceUnavailable(err) {
			t.Errorf("%s refused: Start returned %v, want that error", c.resource, err)
		}
		var got []string
		for _, s := range a.calls() {
			got = append(got, strings.Join(strings.Fields(s)[:2], " "))
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s refused: calls %q, want %q", c.resource, got, c.want)
		}
	}
	// A claim the API server refuses for another reason than "it is there"
	// is an error too.
	a := newAPI(t, cfg.Namespace)
	a.fail("create", "persistentvolumeclaims", apierrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumeclaims"}, "x", errors.New("under test")))
	if err := a.kube(cfg).Start(context.Background(), agent, run, token); !apierrors.IsForbidden(err) {
		t.Errorf("claim forbidden: %v, want the error", err)
	}
	if got := a.calls(); len(got) != 1 {
		t.Errorf("claim forbidden: calls %q, want only the claim", got)
	}
}

func TestStartOfAHarnessWithoutAPodMakesNothing(t *testing.T) {
	cfg := goodConfig()
	api := newAPI(t, cfg.Namespace)
	a := agent
	a.Harness = "not-registered"
	if err := api.kube(cfg).Start(context.Background(), a, run, token); err == nil {
		t.Error("Start of a harness not in the config succeeded")
	}
	cfg.Workspace.Size = "0"
	if err := api.kube(cfg).Start(context.Background(), agent, run, token); err == nil {
		t.Error("Start with a size BuildClaim refuses succeeded")
	}
	if got := api.calls(); len(got) != 0 {
		t.Errorf("calls %q: want none", got)
	}
}

// objects of a pod run, as Start makes them, with the pod in phase.
func objects(t *testing.T, cfg Config, r domain.PodRunID, phase corev1.PodPhase, deleting bool) (*corev1.Pod, *corev1.Secret) {
	t.Helper()
	p, err := BuildPod(agent, r, cfg)
	if err != nil {
		t.Fatal(err)
	}
	p.Status.Phase = phase
	p.UID = types.UID("uid-pod-" + r)
	if deleting {
		now := metav1.Now()
		p.DeletionTimestamp = &now
	}
	s := BuildToken(r, "pt_"+string(r), cfg)
	s.UID = types.UID("uid-secret-" + r)
	return p, s
}

func TestSyncDeletesWhatNoRunKeepsAndSaysWhatIsGone(t *testing.T) {
	cfg := goodConfig()
	const (
		live    = domain.PodRunID("pr_live")
		exited  = domain.PodRunID("pr_exited")
		nopod   = domain.PodRunID("pr_nopod")
		going   = domain.PodRunID("pr_going")
		stray   = domain.PodRunID("pr_stray")
		strayGo = domain.PodRunID("pr_stray_going")
	)
	var objs []runtime.Object
	add := func(r domain.PodRunID, phase corev1.PodPhase, deleting, pod bool) {
		p, s := objects(t, cfg, r, phase, deleting)
		if pod {
			objs = append(objs, p)
		}
		objs = append(objs, s)
	}
	add(live, corev1.PodRunning, false, true)
	add(exited, corev1.PodFailed, false, true)
	add(nopod, "", false, false)
	add(going, corev1.PodRunning, true, true)
	add(stray, corev1.PodRunning, false, true)
	add(strayGo, corev1.PodRunning, true, true)
	claim, _ := BuildClaim("ag_gone", cfg) // an agent no run keeps: its folder stays
	other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "not-ours", Namespace: cfg.Namespace}}
	objs = append(objs, claim, other)
	a := newAPI(t, cfg.Namespace, objs...)
	keep := map[domain.PodRunID]domain.AgentID{live: agent.ID, exited: agent.ID, nopod: agent.ID, going: agent.ID}
	gone, err := a.kube(cfg).Sync(context.Background(), keep)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[domain.PodRunID]string{exited: ExitedPod, nopod: GonePod, going: GonePod}; !reflect.DeepEqual(gone, want) {
		t.Errorf("gone %v, want %v", gone, want)
	}
	got := a.calls()
	want := []string{"list pods", "list secrets", "delete pods " + Name(stray), "delete secrets " + Name(stray), "delete secrets " + Name(strayGo)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("calls %q, want %q", got, want)
	}
	if _, ok := a.objs["persistentvolumeclaims"][claim.Name]; !ok {
		t.Error("the claim of an agent no run keeps is gone")
	}
}

// A pod made under a listed name after the listing (another object, another
// UID, not ours) is not what judge saw: the delete's UID condition keeps it.
// The refusal (409) is an error, as any refused delete: Sync cannot tell it
// from an admission refusal, and the next Sync lists again (review #108 r1,
// r2). The rest is still deleted.
func TestSyncLeavesWhatWasMadeSinceUnderTheSameName(t *testing.T) {
	cfg := goodConfig()
	stray, strayS := objects(t, cfg, "pr_stray", corev1.PodRunning, false)
	a := newAPI(t, cfg.Namespace, stray, strayS)
	later := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: stray.Name, Namespace: cfg.Namespace, UID: "uid-made-since"}}
	a.then["list secrets"] = func() { a.put("pods", later.Name, json.RawMessage(mustJSON(t, later))) }
	if _, err := a.kube(cfg).Sync(context.Background(), map[domain.PodRunID]domain.AgentID{}); !apierrors.IsConflict(err) {
		t.Fatalf("Sync: %v, want the refused delete's Conflict", err)
	}
	if got, want := a.calls(), []string{"list pods", "list secrets", "delete pods " + stray.Name, "delete secrets " + strayS.Name}; !reflect.DeepEqual(got, want) {
		t.Errorf("calls %q, want %q", got, want)
	}
	if a.uid("pods", stray.Name) != later.UID {
		t.Error("the pod made since the listing was deleted")
	}
	if _, ok := a.objs["secrets"][strayS.Name]; ok {
		t.Error("the stray secret is still there")
	}
}

// A delete refused with 409 while the object is still the one listed (an
// admission webhook's answer) is an error, not success (review #108 r2).
func TestSyncReportsARefusedDelete(t *testing.T) {
	cfg := goodConfig()
	stray, strayS := objects(t, cfg, "pr_stray", corev1.PodRunning, false)
	a := newAPI(t, cfg.Namespace, stray, strayS)
	a.fail("delete", "pods", apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, stray.Name, errors.New("refused by a webhook (under test)")))
	if _, err := a.kube(cfg).Sync(context.Background(), map[domain.PodRunID]domain.AgentID{}); !apierrors.IsConflict(err) {
		t.Errorf("Sync: %v, want the refused delete's error", err)
	}
	if a.uid("pods", stray.Name) != stray.UID {
		t.Error("the pod is gone")
	}
}

// Either listing failing: the error, nothing judged, nothing deleted (not
// known is not gone).
func TestSyncReadsBothListingsBeforeAnything(t *testing.T) {
	cfg := goodConfig()
	stray, strayS := objects(t, cfg, "pr_stray", corev1.PodRunning, false)
	for _, resource := range []string{"pods", "secrets"} {
		a := newAPI(t, cfg.Namespace, stray, strayS)
		a.fail("list", resource, errDown)
		gone, err := a.kube(cfg).Sync(context.Background(), map[domain.PodRunID]domain.AgentID{"pr_kept": agent.ID})
		if !apierrors.IsServiceUnavailable(err) || gone != nil {
			t.Errorf("list %s failing: gone %v, err %v; want no gone and the error", resource, gone, err)
		}
		for _, s := range a.calls() {
			if strings.HasPrefix(s, "delete ") {
				t.Errorf("list %s failing: %s", resource, s)
			}
		}
	}
}

// A delete that finds nothing is success; any other failed delete is
// returned, the rest still deleted and gone still reported.
func TestSyncDeleteErrors(t *testing.T) {
	cfg := goodConfig()
	a, aS := objects(t, cfg, "pr_a", corev1.PodRunning, false)
	b, bS := objects(t, cfg, "pr_b", corev1.PodRunning, false)
	keep := map[domain.PodRunID]domain.AgentID{"pr_kept": agent.ID}

	c := newAPI(t, cfg.Namespace, a, aS, b, bS)
	c.fail("delete", "pods", apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "x"))
	c.fail("delete", "secrets", apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, "x"))
	gone, err := c.kube(cfg).Sync(context.Background(), keep)
	if err != nil || gone["pr_kept"] != GonePod {
		t.Errorf("deletes finding nothing: gone %v, err %v; want success", gone, err)
	}

	c = newAPI(t, cfg.Namespace, a, aS, b, bS)
	c.fail("delete", "pods", errDown)
	gone, err = c.kube(cfg).Sync(context.Background(), keep)
	if !apierrors.IsServiceUnavailable(err) || gone["pr_kept"] != GonePod {
		t.Errorf("pod deletes failing: gone %v, err %v; want the error and gone", gone, err)
	}
	if n := strings.Count(err.Error(), "deleting pod"); n != 2 {
		t.Errorf("err %q: want both failed pod deletes", err)
	}
	var del []string
	for _, s := range c.calls() {
		if strings.HasPrefix(s, "delete ") {
			del = append(del, s)
		}
	}
	if len(del) != 4 {
		t.Errorf("deletes %q: want all four tried", del)
	}
}

func TestImage(t *testing.T) {
	k := newAPI(t, goodConfig().Namespace).kube(goodConfig())
	if im, ok := k.Image("h1"); !ok || im != "registry.example/h1:1" {
		t.Errorf("Image(h1) = %q, %v", im, ok)
	}
	if im, ok := k.Image("h2"); ok || im != "" {
		t.Errorf("Image(h2) = %q, %v; want none", im, ok)
	}
}

func TestNewChecksTheConfigFirst(t *testing.T) {
	cfg := goodConfig()
	cfg.RuntimeClass = ""
	if _, err := New(cfg, t.TempDir()); err == nil || !strings.Contains(err.Error(), "runtimeClass") {
		t.Errorf("New with a config Validate refuses: %v", err)
	}
}

// account is a service account directory as Kubernetes mounts one: token,
// and ca.crt holding the CA of srv (a TLS test server).
func account(t *testing.T, srv *httptest.Server, token string) string {
	t.Helper()
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if os.WriteFile(filepath.Join(dir, "token"), []byte(token), 0o600) != nil || os.WriteFile(filepath.Join(dir, "ca.crt"), ca, 0o600) != nil {
		t.Fatal("writing the service account")
	}
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	t.Setenv("KUBERNETES_SERVICE_HOST", host)
	t.Setenv("KUBERNETES_SERVICE_PORT", port)
	return dir
}

// New reads the pod's service account: the API server from the environment,
// over TLS on the mounted CA, with the mounted token. Each part that is
// missing or unusable stops New, before any call: outside a pod there is no
// service account, and New is not a client of some other cluster (the
// kubeconfig of whoever runs the server).
func TestNewReadsTheServiceAccount(t *testing.T) {
	var auth []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		kind := map[string]string{"pods": "PodList", "secrets": "SecretList"}[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]]
		answer(w, http.StatusOK, map[string]any{"kind": kind, "apiVersion": "v1", "metadata": map[string]any{}, "items": []any{}})
	}))
	defer srv.Close()
	dir := account(t, srv, "sa-token\n")
	k, err := New(goodConfig(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if gone, err := k.Sync(context.Background(), nil); err != nil || len(gone) != 0 {
		t.Fatalf("Sync over TLS: %v, %v", gone, err)
	}
	if !slices.Equal(auth, []string{"Bearer sa-token", "Bearer sa-token"}) {
		t.Errorf("the calls carried %q, want the account's token", auth)
	}
	for _, c := range []struct {
		name, want string
		breakIt    func(t *testing.T, dir string)
	}{
		{"no host", "not in a pod", func(t *testing.T, _ string) { t.Setenv("KUBERNETES_SERVICE_HOST", "") }},
		{"no port", "not in a pod", func(t *testing.T, _ string) { t.Setenv("KUBERNETES_SERVICE_PORT", "") }},
		{"no token", "token", func(_ *testing.T, d string) { os.Remove(filepath.Join(d, "token")) }},
		{"an empty token", "is empty", func(_ *testing.T, d string) { os.WriteFile(filepath.Join(d, "token"), []byte(" \n"), 0o600) }},
		{"no CA", "ca.crt", func(_ *testing.T, d string) { os.Remove(filepath.Join(d, "ca.crt")) }},
		{"a CA with no certificate", "holds no PEM certificate", func(_ *testing.T, d string) {
			os.WriteFile(filepath.Join(d, "ca.crt"), []byte("not a certificate"), 0o600)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := account(t, srv, "sa-token")
			c.breakIt(t, dir)
			n := len(auth)
			if _, err := New(goodConfig(), dir); err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "sa-token") {
				t.Errorf("New: %v, want an error naming %q (and no token)", err, c.want)
			}
			if len(auth) != n {
				t.Error("New made a call")
			}
		})
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCapacityListsNodesAndComputesHeadroom(t *testing.T) {
	cfg := goodConfig()
	a := newAPI(t, cfg.Namespace)
	a.nodes = []corev1.Node{makeNode("n1", "2000m", "2Gi", true, false)}

	// Without configured Resources, Capacity does not query the API server.
	capZero, err := a.kube(cfg).Capacity(context.Background())
	if err != nil || capZero.Known || len(a.calls()) != 0 {
		t.Fatalf("empty resources: cap=%+v err=%v calls=%v", capZero, err, a.calls())
	}

	cfg.Resources = fullResources()
	capVal, err := a.kube(cfg).Capacity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a.calls(), []string{"list nodes"}) {
		t.Errorf("calls = %v, want [list nodes]", a.calls())
	}
	wantCPU := int64(2000 - 250)
	wantMem := qtyBytes("2Gi") - qtyBytes("512Mi")
	if !capVal.Known || capVal.Allocatable.CPUMilli != wantCPU || capVal.Allocatable.MemoryBytes != wantMem || capVal.PodCost.CPUMilli != 350 {
		t.Fatalf("cap = %+v", capVal)
	}

	a.fail("list", "nodes", errDown)
	if _, err := a.kube(cfg).Capacity(context.Background()); !apierrors.IsServiceUnavailable(err) {
		t.Fatalf("list nodes failure: %v, want ServiceUnavailable", err)
	}
}

func TestStartAndSyncKeepers(t *testing.T) {
	cfg := goodConfig()
	h1 := cfg.Harnesses["h1"]
	h1.Keeper = []string{"node", "/app/keeper.js"}
	cfg.Harnesses["h1"] = h1
	a := newAPI(t, cfg.Namespace)
	k := a.kube(cfg)
	if !k.HasKeeper("h1") || k.HasKeeper("missing") {
		t.Fatalf("HasKeeper unexpected: h1=%v missing=%v", k.HasKeeper("h1"), k.HasKeeper("missing"))
	}

	l1 := domain.Login{ID: "lg_1", Harness: "h1", Group: "claude"}
	if err := k.StartKeeper(context.Background(), l1, "kt_1"); err != nil {
		t.Fatal(err)
	}
	wantCalls := []string{
		"create persistentvolumeclaims " + LoginClaimName(l1.ID),
		"create secrets " + KeeperName(l1.ID),
		"create pods " + KeeperName(l1.ID),
	}
	if got := a.calls(); !reflect.DeepEqual(got, wantCalls) {
		t.Fatalf("calls = %v, want %v", got, wantCalls)
	}

	var (
		p corev1.Pod
		s corev1.Secret
	)
	_ = json.Unmarshal(a.objs["pods"][KeeperName("lg_1")], &p)
	p.UID = "uid-keeper-pod"
	a.put("pods", p.Name, []byte(mustJSON(t, &p)))
	_ = json.Unmarshal(a.objs["secrets"][KeeperName("lg_1")], &s)
	s.UID = "uid-keeper-secret"
	a.put("secrets", s.Name, []byte(mustJSON(t, &s)))

	agentPod, _ := BuildPod(agent, run, cfg)
	a.put("pods", agentPod.Name, []byte(mustJSON(t, agentPod)))

	running, err := k.SyncKeepers(context.Background(), map[domain.LoginID]bool{"lg_1": true})
	if err != nil {
		t.Fatal(err)
	}
	if !running["lg_1"] {
		t.Fatalf("lg_1 not marked running: %+v", running)
	}
	if _, ok := a.objs["pods"][agentPod.Name]; !ok {
		t.Fatal("SyncKeepers touched agent pod")
	}

	_ = json.Unmarshal(a.objs["pods"][KeeperName("lg_1")], &p)
	p.Status.Phase = corev1.PodFailed
	a.put("pods", p.Name, []byte(mustJSON(t, &p)))

	running, err = k.SyncKeepers(context.Background(), map[domain.LoginID]bool{"lg_1": true})
	if err != nil {
		t.Fatal(err)
	}
	if running["lg_1"] {
		t.Fatalf("failed keeper pod marked running: %+v", running)
	}
	if _, ok := a.objs["pods"][KeeperName("lg_1")]; ok {
		t.Fatal("failed keeper pod not deleted")
	}
	if _, ok := a.objs["secrets"][KeeperName("lg_1")]; ok {
		t.Fatal("stale keeper secret not deleted")
	}
}

func TestStartOneTaskSkipsClaimAndCreatesSecretAndPod(t *testing.T) {
	cfg := goodConfig()
	a := newAPI(t, cfg.Namespace)
	ephemeral := agent
	ephemeral.ID = "ag_eval1"
	ephemeral.Lifetime = domain.OneTask{Task: "sealed eval"}
	if err := a.kube(cfg).Start(context.Background(), ephemeral, run, token); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"create secrets " + Name(run),
		"create pods " + Name(run),
	}
	if got := a.calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls %q, want %q", got, want)
	}
}
