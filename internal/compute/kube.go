package compute

import (
	"context"
	"errors"
	"fmt"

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
// pods and secrets create, list, delete (kind); persistentvolumeclaims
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

// New is the Kube of the server's own pod: its service account
// (rest.InClusterConfig). cfg is checked first, as factoryd's config reading
// did.
func New(cfg Config) (*Kube, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	rc, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("compute: the pod's service account: %w", err)
	}
	return newKube(rc, cfg)
}

// newKube: the Kube of a REST config, a test server's in the tests.
func newKube(rc *rest.Config, cfg Config) (*Kube, error) {
	c := rest.CopyConfig(rc)
	c.GroupVersion = &corev1.SchemeGroupVersion
	c.APIPath = "/api"
	c.NegotiatedSerializer = scheme.Codecs.WithoutConversion()
	if c.UserAgent == "" {
		c.UserAgent = "factoryd"
	}
	core, err := rest.RESTClientFor(c)
	if err != nil {
		return nil, fmt.Errorf("compute: a Kubernetes client: %w", err)
	}
	return &Kube{core: core, cfg: cfg}, nil
}

// kind is what Kube creates, lists and deletes (claims are only
// created, by createClaim).
type kind string

const (
	pods    kind = "pods"
	secrets kind = "secrets"
)

// Image is the image of a registered harness, for the pod_started record.
func (k *Kube) Image(h domain.HarnessName) (string, bool) {
	hs, ok := k.cfg.Harnesses[h]
	return hs.Image, ok
}

// Start makes what a new run needs, in this order: the agent's claim (one
// that is already there is success: it outlives pod runs), the run's token
// secret, the pod. All three are built before the first call, so a run whose
// harness has no pod (not in cfg) makes nothing. Any error is returned as it
// is and the loop ends the run; what a failed Start left behind (a secret
// without a pod) belongs to a run that is then not live, and the next Sync
// deletes it.
func (k *Kube) Start(ctx context.Context, a domain.Agent, run domain.PodRunID, token string) error {
	claim, err := BuildClaim(a.ID, k.cfg)
	if err != nil {
		return err
	}
	pod, err := BuildPod(a, run, k.cfg)
	if err != nil {
		return err
	}
	if err := k.createClaim(ctx, claim); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("compute: the workspace claim: %w", err)
	}
	if err := k.create(ctx, secrets, BuildToken(run, token, k.cfg)); err != nil {
		return fmt.Errorf("compute: the token secret: %w", err)
	}
	if err := k.create(ctx, pods, pod); err != nil {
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
//     name is not what judge saw, and stays. NotFound and a failed
//     condition (Conflict) are success: what was listed is gone. Other
//     errors are joined into err, and gone is still returned: it was judged
//     from a complete listing.
//
// keep must hold every run the caller minted before this call, the ones of
// this pass too: a run left out has its new pod deleted (Shared
// stage3-pods proof/model_main.go, variant forget-new-runs).
func (k *Kube) Sync(ctx context.Context, keep map[domain.PodRunID]domain.AgentID) (gone map[domain.PodRunID]string, err error) {
	var ps corev1.PodList
	if err := k.list(ctx, pods, &ps); err != nil {
		return nil, fmt.Errorf("compute: listing the pods: %w", err)
	}
	var ss corev1.SecretList
	if err := k.list(ctx, secrets, &ss); err != nil {
		return nil, fmt.Errorf("compute: listing the secrets: %w", err)
	}
	delPods, delSecrets, gone := judge(keep, ps.Items, ss.Items)
	uid := map[kind]map[string]types.UID{pods: {}, secrets: {}}
	for _, p := range ps.Items {
		uid[pods][p.Name] = p.UID
	}
	for _, s := range ss.Items {
		uid[secrets][s.Name] = s.UID
	}
	var errs []error
	for _, d := range []struct {
		r     kind
		names []string
	}{{pods, delPods}, {secrets, delSecrets}} {
		for _, name := range d.names {
			err := k.delete(ctx, d.r, name, uid[d.r][name])
			if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				errs = append(errs, fmt.Errorf("compute: deleting %s %s: %w", d.r, name, err))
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

func (k *Kube) create(ctx context.Context, r kind, o runtime.Object) error {
	return k.core.Post().Namespace(k.cfg.Namespace).Resource(string(r)).Body(o).Do(ctx).Error()
}

func (k *Kube) list(ctx context.Context, r kind, into runtime.Object) error {
	opts := metav1.ListOptions{LabelSelector: LabelManagedBy + "=" + ManagedBy}
	return k.core.Get().Namespace(k.cfg.Namespace).Resource(string(r)).
		VersionedParams(&opts, scheme.ParameterCodec).Do(ctx).Into(into)
}

// delete deletes name if it is still the object of uid.
func (k *Kube) delete(ctx context.Context, r kind, name string, uid types.UID) error {
	opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
	return k.core.Delete().Namespace(k.cfg.Namespace).Resource(string(r)).Name(name).Body(&opts).Do(ctx).Error()
}
