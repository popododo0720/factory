package compute

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"

	"github.com/popododo0720/factory/internal/domain"
)

// Kube makes the cluster follow the database: the control loop's Cluster
// (cmd/factoryd wires it). It holds no state of its own and decides nothing:
// which runs are live is the caller's, what an object looks like is
// BuildPod's, BuildToken's and BuildClaim's, and what to delete is judge's.
//
// It asks the API server for what the chart's Role gives the server's
// account, in cfg.Namespace only (charts/factory/templates/server-rbac.yaml):
// pods and secrets create, list, delete (Kube.pods, Kube.secrets); persistentvolumeclaims
// create (createClaim, the one place that names them; internal/archtest
// holds it to that). Nothing deletes a claim here: a workspace goes only
// with an agent the database knows is deleted (a later stage), never
// because a listing lacks it.
//
// The client is client-go's REST client for core/v1, not the generated
// clientset: every generated client links the YAML parser (through
// applyconfigurations and kube-openapi), which stays out of the server's
// binary (internal/archtest, Shared agent-update-cli rationale 4-9).
type Kube struct {
	core rest.Interface // core/v1, cfg.Namespace's objects only
	cfg  Config
}

// callWithin bounds each request to the API server, its answer read in
// full. The control loop is one goroutine and calls Start and Sync in its
// pass: a request that never ends would stop every pass after it, the
// turns' dispatch and deadlines too (review #120 r1). One that runs out is
// an error like any other, and the next pass tries again:
//   - Start: its run ends.
//   - Sync, a listing: nothing is judged or deleted, gone is nil.
//   - Sync, a delete: the other deletes still go, and gone (judged from the
//     complete listing) is returned with the error.
const callWithin = 10 * time.Second

// ServiceAccountDir is where Kubernetes mounts a pod's service account: its
// token and the API server's CA (the chart mounts the server's).
const ServiceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// New is the Kube of the server's own pod: the service account in dir
// (ServiceAccountDir; a test's elsewhere) and the API server at
// KUBERNETES_SERVICE_HOST:KUBERNETES_SERVICE_PORT, what rest.InClusterConfig
// reads. cfg is checked first, as factoryd's config reading did. Unlike
// InClusterConfig, a CA that is missing or holds no certificate is an error,
// and so is an empty token: InClusterConfig logs a CA it cannot read and
// goes on with the system's trust store, which may or may not trust the API
// server. The token is read again as it rotates (BearerTokenFile).
// No call is made here.
func New(cfg Config, dir string) (*Kube, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("compute: not in a pod: KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are not set")
	}
	tokenFile, caFile := filepath.Join(dir, "token"), filepath.Join(dir, "ca.crt")
	token, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("compute: the pod's service account: %w", err)
	}
	if len(bytes.TrimSpace(token)) == 0 {
		return nil, fmt.Errorf("compute: the pod's service account: %s is empty", tokenFile)
	}
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("compute: the pod's service account: %w", err)
	}
	if !x509.NewCertPool().AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("compute: the pod's service account: %s holds no PEM certificate", caFile)
	}
	return newKube(&rest.Config{
		Host:            "https://" + net.JoinHostPort(host, port),
		BearerToken:     string(token),
		BearerTokenFile: tokenFile,
		TLSClientConfig: rest.TLSClientConfig{CAFile: caFile},
	}, cfg)
}

// newKube: the Kube of a REST config, a test server's in the tests.
func newKube(rc *rest.Config, cfg Config) (*Kube, error) {
	c := rest.CopyConfig(rc)
	c.GroupVersion = &corev1.SchemeGroupVersion
	c.APIPath = "/api"
	c.NegotiatedSerializer = scheme.Codecs.WithoutConversion()
	c.Timeout = callWithin
	if c.UserAgent == "" {
		c.UserAgent = "factoryd"
	}
	core, err := rest.RESTClientFor(c)
	if err != nil {
		return nil, fmt.Errorf("compute: a Kubernetes client: %w", err)
	}
	return &Kube{core: core, cfg: cfg}, nil
}

// Image is the image of a registered harness, for the pod_started record.
func (k *Kube) Image(h domain.HarnessName) (string, bool) {
	hs, ok := k.cfg.Harnesses[h]
	return hs.Image, ok
}

func (k *Kube) HasKeeper(h domain.HarnessName) bool {
	return len(k.cfg.Harnesses[h].Keeper) > 0
}

func (k *Kube) StartKeeper(ctx context.Context, l domain.Login, token string) error {
	claim, err := BuildLoginClaim(l.ID, k.cfg)
	if err != nil {
		return err
	}
	pod, err := BuildKeeperPod(l, k.cfg)
	if err != nil {
		return err
	}
	if err := k.createClaim(ctx, claim); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("compute: the login claim: %w", err)
	}
	if err := k.secrets(k.core.Post).Body(BuildKeeperToken(l.ID, token, k.cfg)).Do(ctx).Error(); err != nil {
		return fmt.Errorf("compute: the keeper token secret: %w", err)
	}
	if err := k.pods(k.core.Post).Body(pod).Do(ctx).Error(); err != nil {
		return fmt.Errorf("compute: the keeper pod: %w", err)
	}
	return nil
}

func (k *Kube) SyncKeepers(ctx context.Context, keep map[domain.LoginID]bool) (map[domain.LoginID]bool, error) {
	var ps corev1.PodList
	if err := k.listLabel(ctx, k.pods(k.core.Get), KeeperManagedBy, &ps); err != nil {
		return nil, fmt.Errorf("compute: listing keeper pods: %w", err)
	}
	var ss corev1.SecretList
	if err := k.listLabel(ctx, k.secrets(k.core.Get), KeeperManagedBy, &ss); err != nil {
		return nil, fmt.Errorf("compute: listing keeper secrets: %w", err)
	}
	wantNames := make(map[string]domain.LoginID, len(keep))
	for id, ok := range keep {
		if ok {
			wantNames[KeeperName(id)] = id
		}
	}
	running := map[domain.LoginID]bool{}
	var delPods []string
	podUID := make(map[string]types.UID, len(ps.Items))
	for _, p := range ps.Items {
		podUID[p.Name] = p.UID
		id, wanted := wantNames[p.Name]
		terminal := p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
		if !wanted || terminal {
			if p.DeletionTimestamp == nil {
				delPods = append(delPods, p.Name)
			}
			continue
		}
		if p.DeletionTimestamp == nil {
			running[id] = true
		}
	}
	var delSecrets []string
	secretUID := make(map[string]types.UID, len(ss.Items))
	for _, s := range ss.Items {
		secretUID[s.Name] = s.UID
		id, wanted := wantNames[s.Name]
		if (!wanted || !running[id]) && s.DeletionTimestamp == nil {
			delSecrets = append(delSecrets, s.Name)
		}
	}
	var errs []error
	for _, d := range []struct {
		what  string
		on    func(func() *rest.Request) *rest.Request
		names []string
		uid   map[string]types.UID
	}{{"pods", k.pods, delPods, podUID}, {"secrets", k.secrets, delSecrets, secretUID}} {
		for _, name := range d.names {
			if err := k.delete(ctx, d.on(k.core.Delete), name, d.uid[name]); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("compute: deleting keeper %s %s: %w", d.what, name, err))
			}
		}
	}
	return running, errors.Join(errs...)
}

// Start makes what a new run needs, in this order: the agent's claim (one
// that is already there is success: it outlives pod runs), the run's token
// secret, the pod. All three are built before the first call, so a run whose
// harness has no pod (not in cfg) makes nothing. Any error is returned as it
// is and the loop ends the run; what a failed Start left behind (a secret
// without a pod) belongs to a run that is then not live, and the next Sync
// deletes it.
func (k *Kube) Start(ctx context.Context, a domain.Agent, run domain.PodRunID, token string) error {
	var claim *corev1.PersistentVolumeClaim
	if !isOneTask(a.Lifetime) {
		var err error
		claim, err = BuildClaim(a.ID, k.cfg)
		if err != nil {
			return err
		}
	}
	pod, err := BuildPod(a, run, k.cfg)
	if err != nil {
		return err
	}
	if claim != nil {
		if err := k.createClaim(ctx, claim); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("compute: the workspace claim: %w", err)
		}
	}
	if err := k.secrets(k.core.Post).Body(BuildToken(run, token, k.cfg)).Do(ctx).Error(); err != nil {
		return fmt.Errorf("compute: the token secret: %w", err)
	}
	if err := k.pods(k.core.Post).Body(pod).Do(ctx).Error(); err != nil {
		return fmt.Errorf("compute: the pod: %w", err)
	}
	return nil
}

// Sync makes the cluster follow keep, the live runs:
//
//  1. List the pods and the secrets labelled ManagedBy, both before
//     anything is deleted, with no resourceVersion: the API server answers
//     with its most recent state (a consistent read), not an older one. If
//     either fails, return the error before anything is judged or deleted:
//     not known is not gone.
//  2. judge.
//  3. Delete what judge says, each on the condition that it is still the
//     object listed (its UID): a pod or secret made since under the same
//     name is not what judge saw, and stays. NotFound is success (it is
//     gone). Any other error, a Conflict too (a failed UID condition and a
//     refusal by admission look alike, and a refused delete leaves the
//     object there), is joined into err; the next Sync lists again. gone is
//     still returned: it was judged from a complete listing.
//
// keep must hold every run the caller minted before this call, the ones of
// this pass too: a run left out has its new pod deleted (Shared
// stage3-pods proof/model_main.go, variant forget-new-runs).
func (k *Kube) Sync(ctx context.Context, keep map[domain.PodRunID]domain.AgentID) (gone map[domain.PodRunID]string, err error) {
	var ps corev1.PodList
	if err := k.list(ctx, k.pods(k.core.Get), &ps); err != nil {
		return nil, fmt.Errorf("compute: listing the pods: %w", err)
	}
	var ss corev1.SecretList
	if err := k.list(ctx, k.secrets(k.core.Get), &ss); err != nil {
		return nil, fmt.Errorf("compute: listing the secrets: %w", err)
	}
	delPods, delSecrets, gone := judge(keep, ps.Items, ss.Items)
	podUID := make(map[string]types.UID, len(ps.Items))
	for _, p := range ps.Items {
		podUID[p.Name] = p.UID
	}
	secretUID := make(map[string]types.UID, len(ss.Items))
	for _, s := range ss.Items {
		secretUID[s.Name] = s.UID
	}
	var errs []error
	for _, d := range []struct {
		what  string
		on    func(func() *rest.Request) *rest.Request
		names []string
		uid   map[string]types.UID
	}{{"pods", k.pods, delPods, podUID}, {"secrets", k.secrets, delSecrets, secretUID}} {
		for _, name := range d.names {
			if err := k.delete(ctx, d.on(k.core.Delete), name, d.uid[name]); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("compute: deleting %s %s: %w", d.what, name, err))
			}
		}
	}
	return gone, errors.Join(errs...)
}

// createClaim is the one call on claims: create. Nothing here lists, reads,
// changes or deletes one (internal/archtest: the resource is named only in
// this function, which makes no other request).
func (k *Kube) createClaim(ctx context.Context, c *corev1.PersistentVolumeClaim) error {
	return k.core.Post().Namespace(k.cfg.Namespace).Resource("persistentvolumeclaims").Body(c).Do(ctx).Error()
}

// pods and secrets are a request (verb: k.core.Post, Get or Delete) on the
// two resources Kube creates, lists and deletes, in cfg.Namespace. Each
// resource is named once, as a constant (internal/archtest).
func (k *Kube) pods(verb func() *rest.Request) *rest.Request {
	return verb().Namespace(k.cfg.Namespace).Resource("pods")
}

func (k *Kube) secrets(verb func() *rest.Request) *rest.Request {
	return verb().Namespace(k.cfg.Namespace).Resource("secrets")
}

func (k *Kube) list(ctx context.Context, r *rest.Request, into runtime.Object) error {
	return k.listLabel(ctx, r, ManagedBy, into)
}

func (k *Kube) listLabel(ctx context.Context, r *rest.Request, managedBy string, into runtime.Object) error {
	opts := metav1.ListOptions{LabelSelector: LabelManagedBy + "=" + managedBy}
	return r.VersionedParams(&opts, scheme.ParameterCodec).Do(ctx).Into(into)
}

// delete deletes name if it is still the object of uid.
func (k *Kube) delete(ctx context.Context, r *rest.Request, name string, uid types.UID) error {
	opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
	return r.Name(name).Body(&opts).Do(ctx).Error()
}

func (k *Kube) nodes(verb func() *rest.Request) *rest.Request {
	return verb().Resource("nodes")
}

func nodeReady(n corev1.Node) bool {
	if n.Spec.Unschedulable {
		return false
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func clusterCapacity(nodes []corev1.Node, res PodResources) (domain.ClusterCapacity, error) {
	if res.Zero() {
		return domain.ClusterCapacity{Known: false}, nil
	}
	cost, reserve, headroom, err := res.podCost()
	if err != nil {
		return domain.ClusterCapacity{}, err
	}
	var total domain.Resources
	for _, n := range nodes {
		if !nodeReady(n) {
			continue
		}
		cpu := max(int64(0), n.Status.Allocatable.Cpu().MilliValue()-reserve.CPUMilli)
		mem := max(int64(0), n.Status.Allocatable.Memory().Value()-reserve.MemoryBytes)
		total = total.Add(domain.Resources{CPUMilli: cpu, MemoryBytes: mem})
	}
	return domain.ClusterCapacity{
		Known:            true,
		Allocatable:      total,
		PodCost:          cost,
		AlwaysOnHeadroom: headroom,
	}, nil
}

func (k *Kube) Capacity(ctx context.Context) (domain.ClusterCapacity, error) {
	if k.cfg.Resources.Zero() {
		return domain.ClusterCapacity{Known: false}, nil
	}
	var nl corev1.NodeList
	opts := metav1.ListOptions{}
	if err := k.nodes(k.core.Get).VersionedParams(&opts, scheme.ParameterCodec).Do(ctx).Into(&nl); err != nil {
		return domain.ClusterCapacity{}, fmt.Errorf("compute: listing nodes: %w", err)
	}
	return clusterCapacity(nl.Items, k.cfg.Resources)
}
