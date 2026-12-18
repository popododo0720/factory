package compute

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/popododo0720/factory/internal/domain"
)

// ManagedBy is the value of LabelManagedBy on everything this package makes,
// and the selector of its listings.
const (
	LabelManagedBy = "app.kubernetes.io/managed-by"
	ManagedBy      = "factoryd"
)

// Annotations for people reading the cluster; nothing reads them back. The
// name is the identity (Name, ClaimName), never these.
const (
	annotationAgent  = "factory/agent-id"
	annotationPodRun = "factory/pod-run"
)

// TokenKey is the key of the pod token in the secret Name(run).
const TokenKey = "token"

// Where things are in an agent pod. The environment names are the runner's
// (cmd/factory-runner) and the adapter protocol's (proto/adapter/SPEC.md);
// compute_test.go holds them to proto/adapter's constants.
const (
	runnerDir    = "/factory/runner" // emptyDir: the runner binary and its spool (the runner makes it)
	runnerBin    = runnerDir + "/factory-runner"
	spoolDir     = runnerDir + "/spool"
	blobDir      = "/factory/blobs"     // emptyDir of its own: the directory is there when the adapter starts (review #97 r1)
	workspaceDir = "/factory/workspace" // the agent's claim, subPath workspace
	sessionDir   = "/factory/sessions"  // the agent's claim, subPath sessions

	volRunner = "runner"
	volAgent  = "agent"
	volBlobs  = "blobs"
)

// folderGroup is every agent pod's fsGroup: the group the kubelet gives the
// pod's volumes and the pod's processes, so the pod's user can write its
// two folders on a storage whose root is root's (Shared stage3-pods
// rationale 4, "폴더에 쓰기"). A constant, not a setting; 65532 is our
// images' user and group.
const folderGroup int64 = 65532

// Name is the name of the pod AND of the token secret of a pod run: "run-"
// and the first 32 hex digits of SHA-256(run). A run id is base64url, so it
// is neither a name nor a label value. The name is the identity: a listing
// is matched to runs by name. A name is never used twice, because a run id
// is not.
func Name(run domain.PodRunID) string { return "run-" + hash32(string(run)) }

// ClaimName is the workspace claim of an agent: "agent-" and 32 hex digits
// of SHA-256(agent id). It lives as long as the agent, across pod runs.
func ClaimName(a domain.AgentID) string { return "agent-" + hash32(string(a)) }

// literal escapes s for a container's env value, command or args, which
// Kubernetes expands: "$(NAME)" becomes another variable's value and "$$"
// becomes "$". Every "$" doubled comes out as the text it was (review #94 r1:
// an agent named "display $(FACTORY_AGENT_ID)" got its id as its name).
func literal(s string) string { return strings.ReplaceAll(s, "$", "$$") }

func literals(l []string) []string {
	out := make([]string, len(l))
	for i, s := range l {
		out[i] = literal(s)
	}
	return out
}

func hash32(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:16])
}

// BuildPod is the one place that decides what an agent pod looks like:
//
//   - the RuntimeClass of the config, on every pod;
//   - restartPolicy Never: a pod is one run, and Kubernetes never starts a
//     container the server did not mint a run for;
//   - no service account token, no environment variables of the
//     namespace's services (enableServiceLinks: false; the kubelet still
//     sets KUBERNETES_SERVICE_* of the API server, review #97 r1), no host
//     namespace, no hostPath, not privileged, no privilege escalation, no
//     capabilities;
//   - an init container from the runner image copies the runner into an
//     emptyDir; the one container runs the harness image as
//     `runner -- adapter…` in the workspace;
//   - the agent's claim (ClaimName) mounted twice by subPath: workspace and
//     sessions. No other pod's volume, and no node name, node selector or
//     affinity: which node a volume is on is the volume's business, so
//     another storage is a StorageClass value and nothing here;
//   - FACTORY_TOKEN comes from the secret Name(run): the token is in no pod
//     spec. Every other value from outside (the agent's name, the adapter
//     command, the runner URL) is escaped (literal): Kubernetes expands
//     $(…) in them;
//   - pod securityContext: fsGroup folderGroup and fsGroupChangePolicy
//     OnRootMismatch, meant for a storage whose root is root's, where the
//     pod's user, whoever the image says it is, could not write the two
//     folders otherwise: the kubelet makes a missing subPath directory with
//     the mode of the volume's root and no chown, so the root decides. On a
//     volume whose ownership the kubelet changes, OnRootMismatch skips the
//     recursive change only when the root already has the group, group rwx
//     and setgid; a CSI driver that takes the change over decides it
//     itself, and hostPath gets none. Which applies is the volume type's
//     business, never decided here. No runAsUser: which user an image runs
//     as is the harness image contract's, decided with the pi image
//     (stages 4, 6-1).
//
// No resources yet: how much a pod gets is stage 6-1's measurement. Until
// then Limits.MaxRunningPods bounds the node.
//
// The harness is looked up in the config, never decided on by its name. A
// harness the config does not have is an error.
func BuildPod(a domain.Agent, run domain.PodRunID, cfg Config) (*corev1.Pod, error) {
	h, ok := cfg.Harnesses[a.Harness]
	if !ok {
		return nil, errors.New("the agent's harness is not in the config")
	}
	reqMap, limMap, err := cfg.Resources.podResourceSpecs()
	if err != nil {
		return nil, err
	}
	var resReq corev1.ResourceRequirements
	if len(reqMap) > 0 {
		resReq = corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    reqMap["cpu"],
				corev1.ResourceMemory: reqMap["memory"],
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    limMap["cpu"],
				corev1.ResourceMemory: limMap["memory"],
			},
		}
	}
	var isAlwaysOn bool
	switch l := a.Lifetime.(type) {
	case domain.Standing:
		isAlwaysOn = l.Pod == domain.AlwaysOn
	case *domain.Standing:
		isAlwaysOn = l != nil && l.Pod == domain.AlwaysOn
	}
	agentVol := corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: ClaimName(a.ID)}}
	if isOneTask(a.Lifetime) {
		agentVol = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	}
	priorityClass := cfg.PriorityClasses.OnDemand
	if isAlwaysOn && cfg.PriorityClasses.AlwaysOn != "" {
		priorityClass = cfg.PriorityClasses.AlwaysOn
	}
	no := false
	sc := &corev1.SecurityContext{
		Privileged:               &no,
		AllowPrivilegeEscalation: &no,
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	runtimeClass := cfg.RuntimeClass
	group, onRootMismatch := folderGroup, corev1.FSGroupChangeOnRootMismatch
	name := Name(run)
	env := []corev1.EnvVar{
		{Name: "FACTORY_RUNNER_URL", Value: literal(cfg.RunnerURL)},
		{Name: "FACTORY_POD_RUN", Value: literal(string(run))},
		{Name: "FACTORY_SPOOL_DIR", Value: spoolDir},
		{Name: "FACTORY_BLOB_DIR", Value: blobDir},
		{Name: "FACTORY_AGENT_ID", Value: literal(string(a.ID))},
		{Name: "FACTORY_AGENT_NAME", Value: literal(a.Name)},
		{Name: "FACTORY_WORKSPACE", Value: workspaceDir},
		{Name: "FACTORY_SESSION_DIR", Value: sessionDir},
		{Name: "FACTORY_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: name},
			Key:                  TokenKey,
			Optional:             &no,
		}}},
	}
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   cfg.Namespace,
			Labels:      map[string]string{LabelManagedBy: ManagedBy},
			Annotations: map[string]string{annotationAgent: string(a.ID), annotationPodRun: string(run)},
		},
		Spec: corev1.PodSpec{
			RuntimeClassName:             &runtimeClass,
			PriorityClassName:            priorityClass,
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: &no,
			EnableServiceLinks:           &no,
			InitContainers: []corev1.Container{{
				Name:            "runner",
				Image:           cfg.RunnerImage,
				Command:         []string{"cp", "/factory-runner", runnerBin},
				VolumeMounts:    []corev1.VolumeMount{{Name: volRunner, MountPath: runnerDir}},
				Resources:       resReq,
				SecurityContext: sc,
			}},
			Containers: []corev1.Container{{
				Name:       "agent",
				Image:      h.Image,
				Command:    append([]string{runnerBin, "--"}, literals(h.Adapter)...),
				WorkingDir: workspaceDir,
				Env:        env,
				VolumeMounts: []corev1.VolumeMount{
					{Name: volRunner, MountPath: runnerDir},
					{Name: volAgent, MountPath: workspaceDir, SubPath: "workspace"},
					{Name: volAgent, MountPath: sessionDir, SubPath: "sessions"},
					{Name: volBlobs, MountPath: blobDir},
				},
				Resources:       resReq,
				SecurityContext: sc,
			}},
			Volumes: []corev1.Volume{
				{Name: volRunner, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: volAgent, VolumeSource: agentVol},
				{Name: volBlobs, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			},
			SecurityContext: &corev1.PodSecurityContext{
				FSGroup:             &group,
				FSGroupChangePolicy: &onRootMismatch,
				SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
		},
	}, nil
}

// BuildToken is the secret Name(run) holding the pod token under TokenKey. A
// secret and not an environment value: a cluster can encrypt secrets at rest
// and does not encrypt pod specs, and an always-on pod's token lives as long
// as the pod. Immutable: nothing changes a run's token.
func BuildToken(run domain.PodRunID, token string, cfg Config) *corev1.Secret {
	yes := true
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:        Name(run),
			Namespace:   cfg.Namespace,
			Labels:      map[string]string{LabelManagedBy: ManagedBy},
			Annotations: map[string]string{annotationPodRun: string(run)},
		},
		Type:      corev1.SecretTypeOpaque,
		Immutable: &yes,
		Data:      map[string][]byte{TokenKey: []byte(token)},
	}
}

// BuildClaim is the agent's workspace claim: ClaimName, ReadWriteOncePod (one
// pod at a time: an old pod of the agent that is still going away holds it,
// and the new one waits), cfg.Workspace's size and class. An error only for
// a size Validate refuses (the same check: size).
func BuildClaim(a domain.AgentID, cfg Config) (*corev1.PersistentVolumeClaim, error) {
	q, err := size(cfg.Workspace.Size)
	if err != nil {
		return nil, err
	}
	c := &corev1.PersistentVolumeClaim{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{
			Name:        ClaimName(a),
			Namespace:   cfg.Namespace,
			Labels:      map[string]string{LabelManagedBy: ManagedBy},
			Annotations: map[string]string{annotationAgent: string(a)},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: q}},
		},
	}
	if sc := cfg.Workspace.StorageClass; sc != "" {
		c.Spec.StorageClassName = &sc
	}
	return c, nil
}

func isOneTask(l domain.Lifetime) bool {
	switch l := l.(type) {
	case domain.OneTask:
		return true
	case *domain.OneTask:
		return l != nil
	}
	return false
}
