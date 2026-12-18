package compute

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/popododo0720/factory/internal/domain"
)

// goodConfig is example data: no value of a real environment.
func goodConfig() Config {
	return Config{
		Namespace:    "agents-under-test",
		RuntimeClass: "rc-under-test",
		RunnerImage:  "registry.example/runner:1",
		RunnerURL:    "ws://factory-runner.factory.svc:8081",
		Workspace:    Workspace{Size: "10Gi", StorageClass: ""},
		Harnesses: map[domain.HarnessName]Harness{
			"h1": {Image: "registry.example/h1:1", Adapter: []string{"node", "/app/adapter.js"}},
		},
	}
}

var agent = domain.Agent{ID: "ag_x1", Name: "lead", Harness: "h1"}

const (
	run   = domain.PodRunID("pr_AbC-d_9")
	token = "pt_the-token-value-under-test"
)

func TestName(t *testing.T) {
	n := Name(run)
	if !regexp.MustCompile(`^run-[0-9a-f]{32}$`).MatchString(n) || len(validation.IsDNS1123Label(n)) > 0 {
		t.Errorf("Name = %q: want run- and 32 hex digits, a DNS label", n)
	}
	if Name(run) != n || Name("pr_AbC-d_8") == n || Name("pr_abc-d_9") == n {
		t.Error("Name must be the same for a run and differ between runs (case too)")
	}
	c := ClaimName(agent.ID)
	if !regexp.MustCompile(`^agent-[0-9a-f]{32}$`).MatchString(c) || len(validation.IsDNS1123Label(c)) > 0 || ClaimName("ag_x2") == c {
		t.Errorf("ClaimName = %q", c)
	}
}

// The isolation row of rationale 7: what every agent pod is, whatever the
// harness.
func TestBuildPodIsolation(t *testing.T) {
	cfg := goodConfig()
	p, err := BuildPod(agent, run, cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := p.Spec
	if p.Name != Name(run) || p.Namespace != cfg.Namespace || p.Labels[LabelManagedBy] != ManagedBy {
		t.Errorf("metadata: %+v", p.ObjectMeta)
	}
	if s.RuntimeClassName == nil || *s.RuntimeClassName != cfg.RuntimeClass {
		t.Errorf("runtimeClassName %v, want the config's", s.RuntimeClassName)
	}
	if s.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("restartPolicy %q, want Never", s.RestartPolicy)
	}
	if s.AutomountServiceAccountToken == nil || *s.AutomountServiceAccountToken {
		t.Error("automountServiceAccountToken must be false")
	}
	if s.EnableServiceLinks == nil || *s.EnableServiceLinks {
		t.Error("enableServiceLinks must be false")
	}
	if s.HostNetwork || s.HostPID || s.HostIPC || s.ServiceAccountName != "" {
		t.Error("a host namespace or a service account")
	}
	// Which node a volume is on is the volume's business: no node name, node
	// selector or affinity, so another storage is a StorageClass value and
	// nothing here (module-map rule 7).
	if s.NodeName != "" || s.NodeSelector != nil || s.Affinity != nil {
		t.Errorf("nodeName %q, nodeSelector %v, affinity %v: want none", s.NodeName, s.NodeSelector, s.Affinity)
	}
	for _, v := range s.Volumes {
		switch {
		case v.HostPath != nil:
			t.Errorf("volume %q: hostPath", v.Name)
		case v.EmptyDir != nil:
		case v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == ClaimName(agent.ID):
		default:
			t.Errorf("volume %q: only an emptyDir and the agent's own claim", v.Name)
		}
	}
	all := append(slices.Clone(s.InitContainers), s.Containers...)
	if len(s.Containers) != 1 || len(s.InitContainers) != 1 {
		t.Fatalf("%d containers, %d init containers: want 1 and 1", len(s.Containers), len(s.InitContainers))
	}
	for _, c := range all {
		sc := c.SecurityContext
		if sc == nil || sc.Privileged == nil || *sc.Privileged || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
			sc.Capabilities == nil || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) || len(sc.Capabilities.Add) > 0 {
			t.Errorf("container %q: securityContext %+v", c.Name, sc)
		}
		if len(c.Ports) > 0 || c.Resources.Limits != nil || c.Resources.Requests != nil {
			t.Errorf("container %q: ports or resources (stage 6-1 sets resources)", c.Name)
		}
	}
	// The token is in no pod spec: only a reference to the secret.
	raw, _ := json.Marshal(p)
	if strings.Contains(string(raw), token) {
		t.Error("the token is in the pod")
	}
	env := map[string]corev1.EnvVar{}
	for _, e := range s.Containers[0].Env {
		env[e.Name] = e
	}
	tok := env["FACTORY_TOKEN"].ValueFrom
	if tok == nil || tok.SecretKeyRef == nil || tok.SecretKeyRef.Name != Name(run) || tok.SecretKeyRef.Key != TokenKey || env["FACTORY_TOKEN"].Value != "" {
		t.Errorf("FACTORY_TOKEN: %+v, want the secret Name(run)", env["FACTORY_TOKEN"])
	}
}

// The pod asks for its folders' group: fsGroup 65532 with OnRootMismatch
// (what the kubelet then does depends on the volume type: BuildPod's
// comment). Nothing else at the pod's level and no user anywhere: which user
// an image runs as is the harness image contract's (Shared stage3-pods
// rationale 4 "폴더에 쓰기", module-map rule 8).
func TestBuildPodFolderGroup(t *testing.T) {
	p, err := BuildPod(agent, run, goodConfig())
	if err != nil {
		t.Fatal(err)
	}
	group, policy := int64(65532), corev1.PodFSGroupChangePolicy("OnRootMismatch")
	want := &corev1.PodSecurityContext{
		FSGroup:             &group,
		FSGroupChangePolicy: &policy,
		SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if got := p.Spec.SecurityContext; !reflect.DeepEqual(got, want) {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		t.Errorf("pod securityContext %s, want %s", g, w)
	}
	for _, c := range append(slices.Clone(p.Spec.InitContainers), p.Spec.Containers...) {
		if sc := c.SecurityContext; sc != nil && (sc.RunAsUser != nil || sc.RunAsGroup != nil || sc.RunAsNonRoot != nil) {
			t.Errorf("container %q: runAsUser %v, runAsGroup %v, runAsNonRoot %v: want none (the image's)", c.Name, sc.RunAsUser, sc.RunAsGroup, sc.RunAsNonRoot)
		}
	}
}

// The rest of the pod: the runner from the runner image runs the harness
// image's adapter, with the environment the runner and the adapter
// protocol read.
func TestBuildPodRunsTheAdapter(t *testing.T) {
	cfg := goodConfig()
	p, err := BuildPod(agent, run, cfg)
	if err != nil {
		t.Fatal(err)
	}
	init, c := p.Spec.InitContainers[0], p.Spec.Containers[0]
	if init.Image != cfg.RunnerImage || c.Image != cfg.Harnesses["h1"].Image {
		t.Errorf("images %q, %q", init.Image, c.Image)
	}
	if want := []string{runnerBin, "--", "node", "/app/adapter.js"}; !slices.Equal(c.Command, want) || len(c.Args) > 0 {
		t.Errorf("command %q, want %q", c.Command, want)
	}
	if !slices.Contains(init.Command, runnerBin) || c.WorkingDir != workspaceDir {
		t.Errorf("init %q, workingDir %q", init.Command, c.WorkingDir)
	}
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	want := map[string]string{
		"FACTORY_RUNNER_URL":  cfg.RunnerURL,
		"FACTORY_POD_RUN":     string(run),
		"FACTORY_SPOOL_DIR":   spoolDir,
		"FACTORY_BLOB_DIR":    blobDir,
		"FACTORY_AGENT_ID":    string(agent.ID),
		"FACTORY_AGENT_NAME":  agent.Name,
		"FACTORY_WORKSPACE":   workspaceDir,
		"FACTORY_SESSION_DIR": sessionDir,
		"FACTORY_TOKEN":       "", // from the secret
	}
	if !maps.Equal(env, want) {
		t.Errorf("env %v, want %v", env, want)
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, m := range c.VolumeMounts {
		mounts[m.MountPath] = m
	}
	if mounts[workspaceDir].Name != volAgent || mounts[workspaceDir].SubPath != "workspace" ||
		mounts[sessionDir].Name != volAgent || mounts[sessionDir].SubPath != "sessions" || mounts[runnerDir].Name != volRunner {
		t.Errorf("mounts %v", mounts)
	}
	// The directories the adapter is handed are there when it starts: each
	// is a mount, and nobody in the pod makes them (review #97 r1: the blob
	// directory was a path inside the runner's emptyDir, and the first blob
	// turn failed). The adapter writes in each. The blob directory is an
	// emptyDir of its own, not the runner's (review #97 r2).
	for _, k := range []string{"FACTORY_WORKSPACE", "FACTORY_SESSION_DIR", "FACTORY_BLOB_DIR"} {
		if m, ok := mounts[env[k]]; !ok || m.ReadOnly {
			t.Errorf("%s %q is not a writable mount of the container", k, env[k])
		}
	}
	if i := slices.IndexFunc(p.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == mounts[blobDir].Name }); i < 0 || p.Spec.Volumes[i].EmptyDir == nil || mounts[blobDir].SubPath != "" || mounts[blobDir].Name == mounts[runnerDir].Name {
		t.Errorf("the blob directory is not an emptyDir of its own: %v", mounts[blobDir])
	}
	// The same agent gets the same claim on its next run: the same folder
	// and conversation (rationale 7, on_demand row).
	q, _ := BuildPod(agent, "pr_next", cfg)
	if q.Spec.Volumes[1].PersistentVolumeClaim.ClaimName != p.Spec.Volumes[1].PersistentVolumeClaim.ClaimName || q.Name == p.Name {
		t.Error("the next run of the agent: same claim, another pod name")
	}
	// A harness the config does not have is refused.
	if _, err := BuildPod(domain.Agent{ID: "ag_y", Harness: "h2"}, run, cfg); err == nil {
		t.Error("a harness not in the config made a pod")
	}
}

func TestBuildToken(t *testing.T) {
	s := BuildToken(run, token, goodConfig())
	if s.Name != Name(run) || s.Namespace != goodConfig().Namespace || s.Labels[LabelManagedBy] != ManagedBy ||
		string(s.Data[TokenKey]) != token || len(s.Data) != 1 || len(s.StringData) > 0 || s.Immutable == nil || !*s.Immutable {
		t.Errorf("%+v", s)
	}
}

func TestBuildClaim(t *testing.T) {
	cfg := goodConfig()
	c, err := BuildClaim(agent.ID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != ClaimName(agent.ID) || c.Namespace != cfg.Namespace || c.Labels[LabelManagedBy] != ManagedBy ||
		!slices.Equal(c.Spec.AccessModes, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod}) ||
		c.Spec.Resources.Requests.Storage().String() != "10Gi" || c.Spec.StorageClassName != nil {
		t.Errorf("%+v", c)
	}
	// The sizes Validate refuses, BuildClaim refuses too (review #94 r1).
	for _, bad := range []string{"0", "-1Gi", "", "10X"} {
		cfg := goodConfig()
		cfg.Workspace.Size = bad
		if c, err := BuildClaim(agent.ID, cfg); err == nil || c != nil || cfg.Validate() == nil {
			t.Errorf("size %q: claim %v, %v; Validate %v", bad, c, err, cfg.Validate())
		}
	}
	cfg.Workspace.StorageClass = "sc-under-test"
	if c, _ := BuildClaim(agent.ID, cfg); c.Spec.StorageClassName == nil || *c.Spec.StorageClassName != "sc-under-test" {
		t.Error("storageClassName: want the config's")
	}
}

func TestValidate(t *testing.T) {
	if err := goodConfig().Validate(); err != nil {
		t.Fatalf("good config: %v", err)
	}
	for _, c := range []struct {
		name, want string
		bad        func(*Config)
	}{
		{"namespace empty", "cluster.namespace", func(c *Config) { c.Namespace = "" }},
		{"namespace not a name", "cluster.namespace", func(c *Config) { c.Namespace = "Agents_X1" }},
		{"runtimeClass empty", "cluster.runtimeClass", func(c *Config) { c.RuntimeClass = "" }},
		{"runtimeClass not a name", "cluster.runtimeClass", func(c *Config) { c.RuntimeClass = "RC X1" }},
		{"runnerImage empty", "cluster.runnerImage", func(c *Config) { c.RunnerImage = "" }},
		{"runnerImage with a space", "cluster.runnerImage", func(c *Config) { c.RunnerImage = "a X1" }},
		{"runnerURL http", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "http://X1:8081" }},
		{"runnerURL no host", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws:///X1" }},
		{"runnerURL with a password", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://u:X1@h:8081" }},
		{"runnerURL with a query", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://h:8081/?X1" }},
		{"runnerURL with a port and no host", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://:8081/X1" }},
		{"runnerURL port too big", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://127.0.0.1:65536/X1" }},
		{"runnerURL port zero", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://h:0/X1" }},
		{"runnerURL colon and no port", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://h:/X1" }},
		{"runnerURL IPv6 without brackets", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://2001:db8::1/X1" }},
		{"runnerURL IPv6 without brackets, port-like tail", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://2001:db8::1:8081/X1" }},
		{"runnerURL bracketed host that is no address", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://[h:x]:8081/X1" }},
		{"runnerURL with an empty query", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://h/X1?" }},
		{"runnerURL with an empty fragment", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://h/X1#" }},
		{"runnerURL with a fragment", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://h/X1#part" }},
		{"runnerURL IPv4 in brackets", "cluster.runnerURL", func(c *Config) { c.RunnerURL = "ws://[127.0.0.1]:8081/X1" }},
		{"size empty", "cluster.workspace.size", func(c *Config) { c.Workspace.Size = "" }},
		{"size not a quantity", "cluster.workspace.size", func(c *Config) { c.Workspace.Size = "10X1" }},
		{"size zero", "cluster.workspace.size", func(c *Config) { c.Workspace.Size = "0" }},
		{"size negative", "cluster.workspace.size", func(c *Config) { c.Workspace.Size = "-1Gi" }},
		{"storageClass not a name", "cluster.workspace.storageClass", func(c *Config) { c.Workspace.StorageClass = "SC X1" }},
		{"no harness", "harnesses", func(c *Config) { c.Harnesses = nil }},
		{"harness without a name", "harnesses", func(c *Config) { c.Harnesses[""] = c.Harnesses["h1"] }},
		{"harness without an image", "image", func(c *Config) { c.Harnesses["h1"] = Harness{Adapter: []string{"a"}} }},
		{"harness without an adapter", "adapter", func(c *Config) { c.Harnesses["h1"] = Harness{Image: "i"} }},
		{"adapter with an empty command", "adapter", func(c *Config) { c.Harnesses["h1"] = Harness{Image: "i", Adapter: []string{"", "X1"}} }},
		{"adapter with a NUL", "adapter", func(c *Config) { c.Harnesses["h1"] = Harness{Image: "i", Adapter: []string{"a", "X1\x00"}} }},
	} {
		cfg := goodConfig()
		cfg.Harnesses = maps.Clone(cfg.Harnesses)
		c.bad(&cfg)
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "X1") {
			t.Errorf("%s: %v, want an error naming %s and no value", c.name, err, c.want)
		}
	}
	// Optional and edge forms that pass.
	for _, ok := range []func(*Config){
		func(c *Config) { c.RunnerURL = "wss://h/runner" },
		func(c *Config) { c.RunnerURL = "ws://[fd00::1]:8081" },
		func(c *Config) { c.RunnerURL = "wss://[::1]/runner" },
		func(c *Config) { c.RunnerURL = "ws://[2001:db8::1]:8081" },
		func(c *Config) { c.RunnerURL = "ws://[fe80::1%25eth0]:8081" },
		func(c *Config) { c.RunnerURL = "ws://127.0.0.1:65535" },
		func(c *Config) { c.Workspace.StorageClass = "local-path" },
		func(c *Config) { c.Workspace.Size = "512Mi" },
		func(c *Config) { c.Harnesses["h1"] = Harness{Image: "i", Adapter: []string{"a", ""}} },
	} {
		cfg := goodConfig()
		cfg.Harnesses = maps.Clone(cfg.Harnesses)
		ok(&cfg)
		if err := cfg.Validate(); err != nil {
			t.Errorf("%+v: %v", cfg, err)
		}
	}
}

func pod(run domain.PodRunID, phase corev1.PodPhase, deleting bool) corev1.Pod {
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: Name(run)}, Status: corev1.PodStatus{Phase: phase}}
	if deleting {
		p.DeletionTimestamp = &metav1.Time{}
	}
	return p
}

func secret(run domain.PodRunID, deleting bool) corev1.Secret {
	s := corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: Name(run)}}
	if deleting {
		s.DeletionTimestamp = &metav1.Time{}
	}
	return s
}

func TestJudge(t *testing.T) {
	const a, b, c, x, y = domain.PodRunID("pr_a"), domain.PodRunID("pr_b"), domain.PodRunID("pr_c"), domain.PodRunID("pr_x"), domain.PodRunID("pr_y")
	keep := func(runs ...domain.PodRunID) map[domain.PodRunID]domain.AgentID {
		m := map[domain.PodRunID]domain.AgentID{}
		for _, r := range runs {
			m[r] = "ag_" + domain.AgentID(r)
		}
		return m
	}
	names := func(runs ...domain.PodRunID) []string {
		var l []string
		for _, r := range runs {
			l = append(l, Name(r))
		}
		slices.Sort(l)
		return l
	}
	for _, tc := range []struct {
		name                string
		keep                map[domain.PodRunID]domain.AgentID
		pods                []corev1.Pod
		secrets             []corev1.Secret
		delPods, delSecrets []string
		gone                map[domain.PodRunID]string
	}{
		{"nothing", keep(), nil, nil, nil, nil, map[domain.PodRunID]string{}},
		{"kept, running", keep(a), []corev1.Pod{pod(a, corev1.PodRunning, false)}, []corev1.Secret{secret(a, false)}, nil, nil, map[domain.PodRunID]string{}},
		{"kept, pending", keep(a), []corev1.Pod{pod(a, corev1.PodPending, false)}, []corev1.Secret{secret(a, false)}, nil, nil, map[domain.PodRunID]string{}},
		{"kept, a phase this code does not know: not gone", keep(a), []corev1.Pod{pod(a, "Hibernating", false)}, nil, nil, nil, map[domain.PodRunID]string{}},
		{"kept, phase empty: not gone", keep(a), []corev1.Pod{pod(a, "", false)}, nil, nil, nil, map[domain.PodRunID]string{}},
		{"kept, no pod", keep(a), nil, []corev1.Secret{secret(a, false)}, nil, nil, map[domain.PodRunID]string{a: GonePod}},
		{"kept, pod being deleted", keep(a), []corev1.Pod{pod(a, corev1.PodRunning, true)}, nil, nil, nil, map[domain.PodRunID]string{a: GonePod}},
		{"kept, exited", keep(a, b), []corev1.Pod{pod(a, corev1.PodSucceeded, false), pod(b, corev1.PodFailed, false)}, nil, nil, nil,
			map[domain.PodRunID]string{a: ExitedPod, b: ExitedPod}},
		{"kept, exited and being deleted: gone", keep(a), []corev1.Pod{pod(a, corev1.PodFailed, true)}, nil, nil, nil, map[domain.PodRunID]string{a: GonePod}},
		{"kept, secret missing, pod usable: left alone", keep(a), []corev1.Pod{pod(a, corev1.PodRunning, false)}, nil, nil, nil, map[domain.PodRunID]string{}},
		{"not kept: pod and secret deleted", keep(a), []corev1.Pod{pod(a, corev1.PodRunning, false), pod(x, corev1.PodRunning, false), pod(y, corev1.PodSucceeded, false)},
			[]corev1.Secret{secret(a, false), secret(x, false), secret(c, false)}, names(x, y), names(c, x), map[domain.PodRunID]string{}},
		{"not kept and already being deleted: not again", keep(), []corev1.Pod{pod(x, corev1.PodRunning, true)}, []corev1.Secret{secret(x, true)}, nil, nil, map[domain.PodRunID]string{}},
		{"a name of no run", keep(a), []corev1.Pod{pod(a, corev1.PodRunning, false), {ObjectMeta: metav1.ObjectMeta{Name: "someone-elses"}}}, nil,
			[]string{"someone-elses"}, nil, map[domain.PodRunID]string{}},
		{"all three at once", keep(a, b, c), []corev1.Pod{pod(a, corev1.PodRunning, false), pod(b, corev1.PodFailed, false), pod(x, corev1.PodRunning, false)},
			[]corev1.Secret{secret(a, false), secret(b, false), secret(c, false), secret(x, false)}, names(x), names(x),
			map[domain.PodRunID]string{b: ExitedPod, c: GonePod}},
	} {
		delPods, delSecrets, gone := judge(tc.keep, tc.pods, tc.secrets)
		slices.Sort(delPods)
		slices.Sort(delSecrets)
		if !slices.Equal(delPods, tc.delPods) || !slices.Equal(delSecrets, tc.delSecrets) || !maps.Equal(gone, tc.gone) {
			t.Errorf("%s: del pods %v secrets %v gone %v; want %v %v %v", tc.name, delPods, delSecrets, gone, tc.delPods, tc.delSecrets, tc.gone)
		}
	}
}

// What reaches the container is the text given, after Kubernetes expands
// $(…) in env values and the command (review #94 r1): an agent's display
// name and the adapter command are text, never a reference.
func TestBuildPodValuesAreLiteral(t *testing.T) {
	cfg := goodConfig()
	adapterCmd := []string{"node", "literal $$ and $(FACTORY_AGENT_ID)", "$", "$(", "end$"}
	cfg.Harnesses = map[domain.HarnessName]Harness{"h1": {Image: "i", Adapter: adapterCmd}}
	cfg.RunnerURL = "ws://h:8081/$$x/$(FACTORY_POD_RUN)"
	a := agent
	a.Name = "display $(FACTORY_AGENT_ID) $$ $"
	p, err := BuildPod(a, run, cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := p.Spec.Containers[0]
	vars := map[string]string{}
	for _, e := range c.Env {
		if e.ValueFrom == nil {
			vars[e.Name] = expand(e.Value, vars) // in order, as the kubelet does
		}
	}
	if vars["FACTORY_AGENT_NAME"] != a.Name || vars["FACTORY_RUNNER_URL"] != cfg.RunnerURL || vars["FACTORY_AGENT_ID"] != string(a.ID) {
		t.Errorf("after expansion: name %q, runner URL %q, id %q", vars["FACTORY_AGENT_NAME"], vars["FACTORY_RUNNER_URL"], vars["FACTORY_AGENT_ID"])
	}
	var cmd []string
	for _, s := range c.Command {
		cmd = append(cmd, expand(s, vars))
	}
	if want := append([]string{runnerBin, "--"}, adapterCmd...); !slices.Equal(cmd, want) {
		t.Errorf("command after expansion %q, want %q", cmd, want)
	}
}

// expand is Kubernetes v1.36.7's third_party/forked/golang/expansion Expand
// with MappingFuncFor(vars), copied (Apache License 2.0, The Kubernetes
// Authors): the rule the kubelet applies to env values, command and args.
func expand(input string, vars map[string]string) string {
	mapping := func(name string) string {
		if v, ok := vars[name]; ok {
			return v
		}
		return "$(" + name + ")"
	}
	var buf bytes.Buffer
	checkpoint := 0
	for cursor := 0; cursor < len(input); cursor++ {
		if input[cursor] == '$' && cursor+1 < len(input) {
			buf.WriteString(input[checkpoint:cursor])
			read, isVar, advance := tryReadVariableName(input[cursor+1:])
			if isVar {
				buf.WriteString(mapping(read))
			} else {
				buf.WriteString(read)
			}
			cursor += advance
			checkpoint = cursor + 1
		}
	}
	return buf.String() + input[checkpoint:]
}

func tryReadVariableName(input string) (string, bool, int) {
	r, size := utf8.DecodeRuneInString(input)
	switch r {
	case '$':
		return input[0:size], false, size
	case '(':
		for i := 1; i < len(input); i++ {
			if input[i] == ')' {
				return input[1:i], true, i + 1
			}
		}
		return "$(", false, 1
	default:
		return "$" + string(r), false, size
	}
}

// sizeCases reads ../deploycheck/testdata/workspace-sizes.txt: the sizes
// the chart's values-check and size here must judge the same way.
func sizeCases(t *testing.T) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "deploycheck", "testdata", "workspace-sizes.txt"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		v, want, ok := strings.Cut(line, "\t")
		if !ok || (want != "yes" && want != "no") {
			t.Fatalf("workspace-sizes.txt: %q is not VALUE<tab>yes|no", line)
		}
		out[v] = want == "yes"
	}
	return out
}

// TestWorkspaceSizes: the server reads each size of the shared list as the
// list says; TestWorkspaceSizesInTheChart holds the chart to the same list
// (review #101 r2, #103 r1: the chart refused 2e10, then took exponents
// past 64 bits).
func TestWorkspaceSizes(t *testing.T) {
	for v, want := range sizeCases(t) {
		if err := sizeSoon(t, v); (err == nil) != want {
			t.Errorf("size(%q): %v, want a size above zero: %v", v, err, want)
		}
	}
}

// sizeSoon is size(v)'s error, or the test's end if it has none within a
// bound: size must answer at once on any input.
func sizeSoon(t *testing.T, v string) error {
	t.Helper()
	return soon(t, v, func() error { _, err := size(v); return err })
}

// soon is f's error, or the test's end if it has none within a bound. The
// bound only judges a failure; nothing waits for it.
func soon(t *testing.T, v string, f func() error) error {
	t.Helper()
	const bound = 2 * time.Second
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(bound):
		t.Fatalf("size %.20q… (%d bytes): no answer in %v", v, len(v), bound)
		return nil
	}
}

// TestTheLargestSizesAreWrittenSoon: a size at the bounds (64 characters,
// exponent 1000) is read and, if taken, its claim written, what Start
// sends, at once.
// Writing grows with the exponent times the digits: at exponent 1000000,
// 12345678901234567890e1000000 took more than 3 s (review #109 r1).
func TestTheLargestSizesAreWrittenSoon(t *testing.T) {
	// fill: prefix, then digit to the longest size, then suffix.
	fill := func(prefix, digit, suffix string) string {
		return prefix + strings.Repeat(digit, maxSizeLen-len(prefix)-len(suffix)) + suffix
	}
	e := strconv.Itoa(maxSizeExponent)
	for _, v := range []string{
		fill("", "9", "e"+e),
		fill("", "9", "e-"+e),
		fill("1.", "9", "e"+e),
		fill("1.", "9", "e-"+e),
		fill("", "1", "0000e"+e),
		fill("0.", "0", "1e-"+e),
		fill("0.", "7", "e+"+e),
	} {
		if len(v) != maxSizeLen {
			t.Fatalf("%q: %d bytes, want the longest, %d", v, len(v), maxSizeLen)
		}
		cfg := goodConfig()
		cfg.Workspace.Size = v
		err := soon(t, v, func() error {
			c, err := BuildClaim(agent.ID, cfg)
			if err != nil {
				return err
			}
			_, err = json.Marshal(c)
			return err
		})
		// Past 4Ei it is refused (at once): that is not what this times.
		if over := exactBytes(t, v).Cmp(maxBytes) > 0; (err != nil) != over {
			t.Errorf("size %q: %v, want refused: %v", v, err, over)
		}
	}
}

// TestEverySizeTakenIsWrittenAsRead: for each size of the shared list that
// is taken, the claim Start sends holds that size: parsed, written as the
// claim's JSON and read back, it is the number the text says (exactBytes,
// read without the parser, rounded up to a nanobyte as the parser does) and
// the same whole bytes. Past 4Ei it was not: 8Ei read as 2^63-1 bytes, 1000E
// written back as "1".
func TestEverySizeTakenIsWrittenAsRead(t *testing.T) {
	n := 0
	for v, want := range sizeCases(t) {
		if !want {
			continue
		}
		n++
		cfg := goodConfig()
		cfg.Workspace.Size = v
		var c *corev1.PersistentVolumeClaim
		if err := soon(t, v, func() (err error) { c, err = BuildClaim(agent.ID, cfg); return err }); err != nil {
			t.Errorf("size %q: %v", v, err)
			continue
		}
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		var back corev1.PersistentVolumeClaim
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatalf("size %q: the claim written does not read back: %v", v, err)
		}
		got := back.Spec.Resources.Requests[corev1.ResourceStorage]
		gotRat, ok := new(big.Rat).SetString(got.AsDec().String())
		if !ok {
			t.Fatalf("size %q: read back as %q", v, got.AsDec())
		}
		want := ceilNano(exactBytes(t, v))
		if gotRat.Cmp(want) != 0 {
			t.Errorf("size %q: the claim says %s (%s bytes), the text %s", v, got.String(), gotRat.FloatString(9), want.FloatString(9))
		}
		if whole := new(big.Int).Quo(new(big.Int).Add(want.Num(), new(big.Int).Sub(want.Denom(), big.NewInt(1))), want.Denom()); !whole.IsInt64() || got.Value() != whole.Int64() {
			t.Errorf("size %q: the claim's bytes %d, the text's %s", v, got.Value(), whole)
		}
	}
	if n < 40 {
		t.Errorf("%d sizes taken in the list: want the bounds and the ordinary ones", n)
	}
}

// maxBytes is 4Ei, 2^62 bytes, read without the parser.
var maxBytes = new(big.Rat).SetInt(new(big.Int).Lsh(big.NewInt(1), 62))

// quantityText is the grammar of a size (the chart's values-check has it too).
var quantityText = regexp.MustCompile(`^\+?([0-9]+(?:\.[0-9]*)?|\.[0-9]+)([KMGTPE]i|[numkMGTPE]|[eE][+-]?[0-9]+)?$`)

// exactBytes is the number of bytes v says, read from the text without the
// parser: the number times its suffix, exactly.
func exactBytes(t *testing.T, v string) *big.Rat {
	t.Helper()
	m := quantityText.FindStringSubmatch(v)
	if m == nil {
		t.Fatalf("size %q: not a quantity", v)
	}
	num := strings.TrimSuffix(m[1], ".")
	if strings.HasPrefix(num, ".") {
		num = "0" + num
	}
	r, ok := new(big.Rat).SetString(num)
	if !ok {
		t.Fatalf("size %q: number %q", v, num)
	}
	pow := func(base int64, e int) *big.Rat {
		p := new(big.Int).Exp(big.NewInt(base), big.NewInt(int64(max(e, -e))), nil)
		if e < 0 {
			return new(big.Rat).SetFrac(big.NewInt(1), p)
		}
		return new(big.Rat).SetInt(p)
	}
	binary := map[string]int{"Ki": 1, "Mi": 2, "Gi": 3, "Ti": 4, "Pi": 5, "Ei": 6}
	decimal := map[string]int{"": 0, "n": -9, "u": -6, "m": -3, "k": 3, "M": 6, "G": 9, "T": 12, "P": 15, "E": 18}
	switch s := m[2]; {
	case binary[s] > 0:
		return r.Mul(r, pow(1024, binary[s]))
	case s == "" || len(s) == 1:
		return r.Mul(r, pow(10, decimal[s]))
	default:
		e, err := strconv.Atoi(s[1:])
		if err != nil {
			t.Fatalf("size %q: exponent %q", v, s[1:])
		}
		return r.Mul(r, pow(10, e))
	}
}

// ceilNano is r rounded up to a whole nanobyte: the parser takes any size
// above zero as at least 1n.
func ceilNano(r *big.Rat) *big.Rat {
	n := new(big.Rat).Mul(r, big.NewRat(1e9, 1))
	q := new(big.Int).Quo(n.Num(), n.Denom())
	if new(big.Rat).SetInt(q).Cmp(n) < 0 {
		q.Add(q, big.NewInt(1))
	}
	return new(big.Rat).SetFrac(q, big.NewInt(1e9))
}

// TestTheChartSaysTheSizeLimits: the chart's description of
// agents.workspace.size (values.yaml) names the limits size holds, so a user
// reads them before helm or factoryd refuses (review #111 r1: 5Ei, taken
// before, was refused with no word of it there).
func TestTheChartSaysTheSizeLimits(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "charts", "factory", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	say, err := sizeComment(string(b))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		re   string
		want []string
	}{
		{`0 < size <= (\S+) `, []string{maxSize.String()}},
		{`at most (\d+) characters`, []string{strconv.Itoa(maxSizeLen)}},
		{`exponent within -(\d+)\.\.(\d+)\.`, []string{strconv.Itoa(maxSizeExponent), strconv.Itoa(maxSizeExponent)}},
	} {
		m := regexp.MustCompile(c.re).FindStringSubmatch(say)
		if m == nil || !slices.Equal(m[1:], c.want) {
			t.Errorf("values.yaml agents.workspace.size says %q: want %s with %q", say, c.re, c.want)
		}
	}
}

// sizeComment is the comment right above agents.workspace.size in a values
// file (two-space indents): the key is found by its path, not by its words.
func sizeComment(values string) (string, error) {
	var path []string
	var comment []string
	for _, line := range strings.Split(values, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			comment = append(comment, strings.TrimSpace(strings.TrimPrefix(trimmed, "#")))
			continue
		}
		key, _, ok := strings.Cut(trimmed, ":")
		if trimmed == "" || !ok {
			comment = nil
			continue
		}
		depth := (len(line) - len(strings.TrimLeft(line, " "))) / 2
		path = append(path[:min(depth, len(path))], key)
		if slices.Equal(path, []string{"agents", "workspace", "size"}) {
			if len(comment) == 0 {
				return "", errors.New("values.yaml: no comment right above agents.workspace.size")
			}
			return strings.Join(comment, " "), nil
		}
		comment = nil
	}
	return "", errors.New("values.yaml: no agents.workspace.size")
}

// TestSizeCommentIsFoundByItsPath: the comment of another size, or none,
// is not taken for agents.workspace.size's (review #112 r1).
func TestSizeCommentIsFoundByItsPath(t *testing.T) {
	const good = "agents:\n  workspace:\n    # 0 < size <= 4Ei here\n    size: 20Gi\n"
	if say, err := sizeComment(good); err != nil || say != "0 < size <= 4Ei here" {
		t.Errorf("sizeComment(good) = %q, %v", say, err)
	}
	for _, bad := range []string{
		"server:\n  storage:\n    # 0 < size <= 4Ei\n    size: 20Gi\nagents:\n  workspace:\n    size: 20Gi\n",
		"agents:\n  workspace:\n    size: 20Gi\n",
		"agents:\n  # 0 < size <= 4Ei\n  size: 20Gi\n",
		"# 0 < size <= 4Ei\nagents.workspace.size: 8Ei\nagents:\n  workspace:\n    size: 20Gi\n",
	} {
		if say, err := sizeComment(bad); err == nil {
			t.Errorf("sizeComment(%q) = %q: want an error", bad, say)
		}
	}
}

// TestWorkspaceSizesEndSoon: size answers at once on what the parser reads
// for long or never ends on. Without the checks before it, 1e2147483648 does
// not end, 1e-2147483647 neither, and a number of a million digits takes
// seconds.
func TestWorkspaceSizesEndSoon(t *testing.T) {
	for _, v := range []string{
		"1e2147483648",
		"1e-2147483647",
		"1e-2147483648",
		"1e-10000000",
		"12345678901234567890e1000000",
		"1e-" + strings.Repeat("9", 60),
		"1" + strings.Repeat("0", 1000000),
		"0." + strings.Repeat("0", 4000000) + "1",
		strings.Repeat("9", 1000000) + "e-1000000",
	} {
		if sizeSoon(t, v) == nil {
			t.Errorf("size(%.20q…, %d bytes) took it", v, len(v))
		}
	}
}

func qtyBytes(s string) int64 {
	q := resource.MustParse(s)
	return q.Value()
}

func fullResources() PodResources {
	return PodResources{
		Requests:         ResourcePair{CPU: "250m", Memory: "256Mi"},
		Limits:           ResourcePair{CPU: "1000m", Memory: "1Gi"},
		RuntimeOverhead:  ResourcePair{CPU: "100m", Memory: "128Mi"},
		NodeReserve:      ResourcePair{CPU: "250m", Memory: "512Mi"},
		AlwaysOnHeadroom: ResourcePair{CPU: "350m", Memory: "384Mi"},
	}
}

func TestValidateResourcesAndPriority(t *testing.T) {
	cfg := goodConfig()
	cfg.Resources = fullResources()
	cfg.PriorityClasses = PriorityClasses{AlwaysOn: "factory-always-on", OnDemand: "factory-on-demand"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid resources config failed: %v", err)
	}
	for _, c := range []struct {
		name, want string
		bad        func(*Config)
	}{
		{"missing requests cpu", "cluster.resources.requests.cpu", func(c *Config) { c.Resources.Requests.CPU = "" }},
		{"zero requests memory", "cluster.resources.requests.memory", func(c *Config) { c.Resources.Requests.Memory = "0" }},
		{"negative requests cpu", "cluster.resources.requests.cpu", func(c *Config) { c.Resources.Requests.CPU = "-100m" }},
		{"bad requests qty no leak", "cluster.resources.requests.cpu", func(c *Config) { c.Resources.Requests.CPU = "badX1" }},
		{"missing limits memory", "cluster.resources.limits.memory", func(c *Config) { c.Resources.Limits.Memory = "" }},
		{"limits cpu below requests", "cluster.resources.limits.cpu", func(c *Config) { c.Resources.Limits.CPU = "100m" }},
		{"limits mem below requests", "cluster.resources.limits.memory", func(c *Config) { c.Resources.Limits.Memory = "128Mi" }},
		{"negative overhead", "cluster.resources.runtimeOverhead.cpu", func(c *Config) { c.Resources.RuntimeOverhead.CPU = "-1m" }},
		{"half-empty reserve", "cluster.resources.nodeReserve.memory", func(c *Config) { c.Resources.NodeReserve = ResourcePair{CPU: "100m"} }},
		{"bad headroom", "cluster.resources.alwaysOnHeadroom.memory", func(c *Config) { c.Resources.AlwaysOnHeadroom.Memory = "badX1" }},
		{"bad priority alwaysOn", "cluster.priorityClasses.alwaysOn", func(c *Config) { c.PriorityClasses.AlwaysOn = "Bad Name X1" }},
		{"bad priority onDemand", "cluster.priorityClasses.onDemand", func(c *Config) { c.PriorityClasses.OnDemand = "Bad Name X1" }},
	} {
		cc := cfg
		c.bad(&cc)
		err := cc.Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "X1") {
			t.Errorf("%s: got %v, want naming %q without leaking value", c.name, err, c.want)
		}
	}
	cfg.Resources.RuntimeOverhead = ResourcePair{CPU: "0", Memory: "0"}
	cfg.Resources.NodeReserve = ResourcePair{CPU: "0", Memory: "0"}
	cfg.Resources.AlwaysOnHeadroom = ResourcePair{CPU: "0", Memory: "0"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("zero optional resource pairs should be valid: %v", err)
	}
}

func TestBuildPodResourcesAndPriority(t *testing.T) {
	cfg := goodConfig()
	cfg.Resources = fullResources()
	cfg.PriorityClasses = PriorityClasses{AlwaysOn: "factory-always-on", OnDemand: "factory-on-demand"}

	alwaysAgent := agent
	alwaysAgent.Lifetime = domain.Standing{Pod: domain.AlwaysOn}
	onDemandAgent := agent
	onDemandAgent.Lifetime = domain.Standing{Pod: domain.OnDemand}
	oneTaskAgent := agent
	oneTaskAgent.Lifetime = domain.OneTask{Task: "do work"}

	for _, tc := range []struct {
		name string
		ag   domain.Agent
		want string
	}{
		{"always_on", alwaysAgent, "factory-always-on"},
		{"on_demand", onDemandAgent, "factory-on-demand"},
		{"one_task", oneTaskAgent, "factory-on-demand"},
	} {
		p, err := BuildPod(tc.ag, run, cfg)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if p.Spec.PriorityClassName != tc.want {
			t.Errorf("%s: PriorityClassName %q, want %q", tc.name, p.Spec.PriorityClassName, tc.want)
		}
		for _, c := range append(slices.Clone(p.Spec.InitContainers), p.Spec.Containers...) {
			if got := c.Resources.Requests.Cpu().MilliValue(); got != 250 {
				t.Errorf("%s container %s req cpu %dm, want 250m", tc.name, c.Name, got)
			}
			if got := c.Resources.Requests.Memory().Value(); got != qtyBytes("256Mi") {
				t.Errorf("%s container %s req mem %d, want 256Mi", tc.name, c.Name, got)
			}
			if got := c.Resources.Limits.Cpu().MilliValue(); got != 1000 {
				t.Errorf("%s container %s lim cpu %dm, want 1000m", tc.name, c.Name, got)
			}
			if got := c.Resources.Limits.Memory().Value(); got != qtyBytes("1Gi") {
				t.Errorf("%s container %s lim mem %d, want 1Gi", tc.name, c.Name, got)
			}
		}
	}
}

func makeNode(name string, cpu, mem string, ready, unschedulable bool) corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{Unschedulable: unschedulable},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(cpu),
				corev1.ResourceMemory: resource.MustParse(mem),
			},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
		},
	}
}

func TestClusterCapacity(t *testing.T) {
	res := fullResources()
	nodes := []corev1.Node{
		makeNode("ready-big", "4000m", "4Gi", true, false),
		makeNode("ready-small", "100m", "256Mi", true, false), // below nodeReserve (250m, 512Mi) -> clamped to 0
		makeNode("not-ready", "8000m", "8Gi", false, false),
		makeNode("cordoned", "8000m", "8Gi", true, true),
	}
	cap, err := clusterCapacity(nodes, res)
	if err != nil {
		t.Fatal(err)
	}
	wantCPU := int64(4000 - 250)
	wantMem := qtyBytes("4Gi") - qtyBytes("512Mi")
	if !cap.Known || cap.Allocatable.CPUMilli != wantCPU || cap.Allocatable.MemoryBytes != wantMem {
		t.Fatalf("Allocatable = %+v, want cpu=%d mem=%d", cap, wantCPU, wantMem)
	}
	wantCostCPU := int64(250 + 100)
	wantCostMem := qtyBytes("384Mi")
	if cap.PodCost.CPUMilli != wantCostCPU || cap.PodCost.MemoryBytes != wantCostMem {
		t.Fatalf("PodCost = %+v, want cpu=%d mem=%d", cap.PodCost, wantCostCPU, wantCostMem)
	}
	if cap.AlwaysOnHeadroom.CPUMilli != 350 || cap.AlwaysOnHeadroom.MemoryBytes != qtyBytes("384Mi") {
		t.Fatalf("AlwaysOnHeadroom = %+v", cap.AlwaysOnHeadroom)
	}

	noneCap, err := clusterCapacity([]corev1.Node{makeNode("down", "4000m", "4Gi", false, false)}, res)
	if err != nil || !noneCap.Known || !noneCap.Allocatable.Zero() {
		t.Fatalf("no ready nodes: %+v, %v", noneCap, err)
	}

	unknownCap, err := clusterCapacity(nodes, PodResources{})
	if err != nil || unknownCap.Known {
		t.Fatalf("zero resources config should stay unknown: %+v, %v", unknownCap, err)
	}
}

func TestBuildPodOneTaskUsesEphemeralVolume(t *testing.T) {
	cfg := goodConfig()
	ephemeral := agent
	ephemeral.ID = "ag_eval1"
	ephemeral.Lifetime = domain.OneTask{Task: "eval"}
	p, err := BuildPod(ephemeral, run, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, v := range p.Spec.Volumes {
		if v.Name == volAgent {
			found = true
			if v.EmptyDir == nil || v.PersistentVolumeClaim != nil {
				t.Fatalf("one-task agent volume = %+v, want EmptyDir only", v)
			}
		}
	}
	if !found {
		t.Fatal("volAgent not found")
	}
}

func TestBuildPodCredentialAndKeeperObjects(t *testing.T) {
	cfg := goodConfig()
	h1 := cfg.Harnesses["h1"]
	h1.Keeper = []string{"node", "/app/keeper.js"}
	cfg.Harnesses["h1"] = h1
	cfg.PriorityClasses.AlwaysOn = "factory-always-on"

	ag := agent
	ag.Grants.LoginGroup = "claude"
	p, err := BuildPod(ag, run, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var gotCredEnv string
	for _, e := range p.Spec.Containers[0].Env {
		if e.Name == "FACTORY_CREDENTIAL_FILE" {
			gotCredEnv = e.Value
		}
	}
	if gotCredEnv != credentialFile {
		t.Fatalf("FACTORY_CREDENTIAL_FILE = %q, want %q", gotCredEnv, credentialFile)
	}

	l := domain.Login{ID: "lg_1", Harness: "h1", Group: "claude"}
	claim, err := BuildLoginClaim(l.ID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if claim.Name != LoginClaimName(l.ID) || claim.Labels[LabelManagedBy] != KeeperManagedBy {
		t.Fatalf("login claim = %+v", claim)
	}
	sec := BuildKeeperToken(l.ID, "kt_secret", cfg)
	if sec.Name != KeeperName(l.ID) || sec.Labels[LabelManagedBy] != KeeperManagedBy || string(sec.Data[TokenKey]) != "kt_secret" {
		t.Fatalf("keeper secret = %+v", sec)
	}
	kpod, err := BuildKeeperPod(l, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if kpod.Name != KeeperName(l.ID) || kpod.Labels[LabelManagedBy] != KeeperManagedBy || kpod.Spec.PriorityClassName != "factory-always-on" {
		t.Fatalf("keeper pod meta = %+v %q", kpod.ObjectMeta, kpod.Spec.PriorityClassName)
	}
	if !slices.Equal(kpod.Spec.Containers[0].Command, []string{runnerBin, "keeper", "--", "node", "/app/keeper.js"}) {
		t.Fatalf("keeper command = %v", kpod.Spec.Containers[0].Command)
	}
}
