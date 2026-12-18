package deploycheck

// Stage 3's render rules (Shared 2026-12-01-stage3-pods sketch/chart.md,
// last section): what the server may do in the cluster, where an agent pod
// may connect to, and the config.json that tells the server where to make
// the pods. Proved on small manifests here, run on the chart by
// TestChartAgents through helm.

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// serverAccount is the server pod's service account.
const serverAccount = "factory-server"

// serverRights is everything the server may do, all of it in the agents'
// namespace: make and remove the pods and their token secrets, make the
// volume claims. Not one verb more: no get, watch, update, patch, no
// pods/exec, no deleting a claim, no ClusterRole (sketch/chart.md table).
var serverRights = []string{ // sorted, as rights returns them
	"/persistentvolumeclaims create",
	"/pods create", "/pods delete", "/pods list",
	"/secrets create", "/secrets delete", "/secrets list",
}

var clusterNodeRights = []string{"/nodes list"}

// rights expands a Role's rules into "group/resource verb", sorted. A key
// other than apiGroups, resources and verbs is a problem: this check does
// not read it, so it cannot say what it grants.
func rights(role map[string]any) ([]string, []string) {
	var got, problems []string
	for i, r := range list(role, "rules") {
		m, _ := r.(map[string]any)
		for k := range m {
			if k != "apiGroups" && k != "resources" && k != "verbs" {
				problems = append(problems, fmt.Sprintf("%s: rule %d has %s", name(role), i, k))
			}
		}
		for _, g := range list(m, "apiGroups") {
			for _, res := range list(m, "resources") {
				for _, v := range list(m, "verbs") {
					got = append(got, fmt.Sprintf("%v/%v %v", g, res, v))
				}
			}
		}
	}
	slices.Sort(got)
	return slices.Compact(got), problems
}

// serverRole: the render gives the server's service account exactly
// serverRights in agents, through one Role and one RoleBinding there, and
// nothing anywhere else; the server pod runs as that account.
func serverRole(render []map[string]any, release, agents string) []string {
	var out []string
	var roles, bindings, croles, cbindings []map[string]any
	for _, o := range render {
		switch str(o, "kind") {
		case "ClusterRole":
			croles = append(croles, o)
		case "ClusterRoleBinding":
			cbindings = append(cbindings, o)
		case "Role":
			roles = append(roles, o)
		case "RoleBinding":
			bindings = append(bindings, o)
		}
	}
	names := func(l []map[string]any) []string {
		var n []string
		for _, o := range l {
			n = append(n, name(o))
		}
		return n
	}
	wantClusterRole := release + "-factory-nodes"
	if len(croles) != 1 || str(croles[0], "metadata", "name") != wantClusterRole {
		out = append(out, fmt.Sprintf("ClusterRoles %v, want one named %s", names(croles), wantClusterRole))
	} else {
		got, problems := rights(croles[0])
		out = append(out, problems...)
		if !slices.Equal(got, clusterNodeRights) {
			out = append(out, fmt.Sprintf("%s grants %v, want exactly %v", name(croles[0]), got, clusterNodeRights))
		}
	}
	if len(cbindings) != 1 || str(cbindings[0], "metadata", "name") != wantClusterRole {
		out = append(out, fmt.Sprintf("ClusterRoleBindings %v, want one named %s", names(cbindings), wantClusterRole))
	} else {
		cb := cbindings[0]
		if ref := at(cb, "roleRef"); str(ref, "kind") != "ClusterRole" || str(ref, "name") != wantClusterRole {
			out = append(out, fmt.Sprintf("%s: roleRef %v, want ClusterRole %s", name(cb), ref, wantClusterRole))
		}
		want := []any{map[string]any{"kind": "ServiceAccount", "name": serverAccount, "namespace": release}}
		if !reflect.DeepEqual(list(cb, "subjects"), want) {
			out = append(out, fmt.Sprintf("%s: subjects %v, want the ServiceAccount %s/%s alone", name(cb), list(cb, "subjects"), release, serverAccount))
		}
	}
	if len(roles) != 1 || namespace(roles[0]) != agents {
		return append(out, fmt.Sprintf("Roles %v, want one, in %s", names(roles), agents))
	}
	role := roles[0]
	if len(bindings) != 1 || namespace(bindings[0]) != agents {
		out = append(out, fmt.Sprintf("RoleBindings %v, want one, in %s", names(bindings), agents))
	} else {
		b := bindings[0]
		if ref := at(b, "roleRef"); str(ref, "kind") != "Role" || str(ref, "name") != str(role, "metadata", "name") {
			out = append(out, fmt.Sprintf("%s: roleRef %v, want %s", name(b), ref, name(role)))
		}
		want := []any{map[string]any{"kind": "ServiceAccount", "name": serverAccount, "namespace": release}}
		if !reflect.DeepEqual(list(b, "subjects"), want) {
			out = append(out, fmt.Sprintf("%s: subjects %v, want the ServiceAccount %s/%s alone", name(b), list(b, "subjects"), release, serverAccount))
		}
	}
	got, problems := rights(role)
	out = append(out, problems...)
	if !slices.Equal(got, serverRights) {
		out = append(out, fmt.Sprintf("%s grants %v, want exactly %v", name(role), got, serverRights))
	}
	accounts := 0
	for _, o := range render {
		if str(o, "kind") == "ServiceAccount" && namespace(o) == release && str(o, "metadata", "name") == serverAccount {
			accounts++
		}
	}
	if accounts != 1 {
		out = append(out, fmt.Sprintf("%d ServiceAccounts %s/%s, want 1", accounts, release, serverAccount))
	}
	pods, err := podTemplates(render, release)
	if err != nil {
		return append(out, err.Error())
	}
	for n, p := range pods {
		if sa := str(p, "spec", "serviceAccountName"); sa != serverAccount {
			out = append(out, fmt.Sprintf("%s: serviceAccountName %q, want %s", n, sa, serverAccount))
		}
	}
	return out
}

func priorityClasses(render []map[string]any, release string) []string {
	var pcs []map[string]any
	for _, o := range render {
		if str(o, "kind") == "PriorityClass" {
			pcs = append(pcs, o)
		}
	}
	wantAlways := release + "-always-on"
	wantOnDemand := release + "-on-demand"
	if len(pcs) != 2 {
		return []string{fmt.Sprintf("%d PriorityClasses, want 2 (%s and %s)", len(pcs), wantAlways, wantOnDemand)}
	}
	byName := map[string]map[string]any{}
	for _, pc := range pcs {
		byName[str(pc, "metadata", "name")] = pc
	}
	var out []string
	checkOne := func(pcName, wantPreempt string) (int, bool) {
		pc, ok := byName[pcName]
		if !ok {
			out = append(out, fmt.Sprintf("missing PriorityClass %s", pcName))
			return 0, false
		}
		if gd, ok := at(pc, "globalDefault").(bool); !ok || gd {
			out = append(out, fmt.Sprintf("PriorityClass %s: globalDefault %v, want false", pcName, at(pc, "globalDefault")))
		}
		if pp := str(pc, "preemptionPolicy"); pp != wantPreempt {
			out = append(out, fmt.Sprintf("PriorityClass %s: preemptionPolicy %q, want %q", pcName, pp, wantPreempt))
		}
		val, ok := at(pc, "value").(int)
		if !ok {
			out = append(out, fmt.Sprintf("PriorityClass %s: value %v is not an integer", pcName, at(pc, "value")))
			return 0, false
		}
		return val, true
	}
	av, okA := checkOne(wantAlways, "PreemptLowerPriority")
	ov, okO := checkOne(wantOnDemand, "Never")
	if okA && okO {
		if ov < 0 {
			out = append(out, fmt.Sprintf("PriorityClass %s: value %d must be >= 0", wantOnDemand, ov))
		}
		if av <= ov {
			out = append(out, fmt.Sprintf("PriorityClass %s value %d must be greater than %s value %d", wantAlways, av, wantOnDemand, ov))
		}
	}
	return out
}

// serverPort is the number of the server container's port called port in
// release (the StatefulSet factory-server), and the server pods' labels.
func serverPort(render []map[string]any, release, port string) (int, map[string]any, error) {
	pods, err := podTemplates(render, release)
	if err != nil {
		return 0, nil, err
	}
	p, ok := pods["StatefulSet "+release+"/factory-server"]
	if !ok {
		return 0, nil, fmt.Errorf("no StatefulSet %s/factory-server", release)
	}
	labels, _ := at(p, "metadata", "labels").(map[string]any)
	n, err := targetPort(p, map[string]any{"targetPort": port})
	return n, labels, err
}

// agentEgress: an agent pod in agents may connect to the server pods'
// runner port and to the cluster DNS, and to nothing else: not the API
// server, not the internet, not the server's API port. Every NetworkPolicy
// there is read: a default deny both ways, no way in, and every egress rule
// one of those two, with its peers and ports spelled out (an empty to or
// ports is everything). The way to the runner port must be there.
func agentEgress(render []map[string]any, release, agents string) []string {
	runner, labels, err := serverPort(render, release, "runner")
	if err != nil {
		return []string{err.Error()}
	}
	server := map[string]any{
		"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": release}},
		"podSelector":       map[string]any{"matchLabels": labels},
	}
	dns := map[string]any{
		"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": "kube-system"}},
		"podSelector":       map[string]any{"matchLabels": map[string]any{"k8s-app": "kube-dns"}},
	}
	// portsAre: every port is one of want (protocol, port), and there is one.
	portsAre := func(ports []any, want ...string) bool {
		for _, p := range ports {
			proto := str(p, "protocol")
			if proto == "" {
				proto = "TCP"
			}
			m, _ := p.(map[string]any)
			for k := range m {
				if k != "protocol" && k != "port" { // endPort makes a range
					return false
				}
			}
			if !slices.Contains(want, fmt.Sprintf("%s %v", proto, at(p, "port"))) {
				return false
			}
		}
		return len(ports) > 0
	}
	// peersAre: every peer is exactly want, and there is one.
	peersAre := func(to []any, want map[string]any) bool {
		for _, p := range to {
			if !reflect.DeepEqual(p, want) {
				return false
			}
		}
		return len(to) > 0
	}
	var out []string
	deny := false
	// What every agent pod may reach: rules of a policy with podSelector {}.
	opened := map[string]bool{}
	open := func(sel map[string]any, ports []any, as func(proto string, port any) string) {
		if len(sel) != 0 {
			return
		}
		for _, p := range ports {
			proto := str(p, "protocol")
			if proto == "" {
				proto = "TCP"
			}
			opened[as(proto, at(p, "port"))] = true
		}
	}
	for _, o := range render {
		if str(o, "kind") != "NetworkPolicy" || namespace(o) != agents {
			continue
		}
		types := list(o, "spec", "policyTypes")
		sel, _ := at(o, "spec", "podSelector").(map[string]any)
		if len(sel) == 0 && slices.Contains(types, any("Ingress")) && slices.Contains(types, any("Egress")) &&
			at(o, "spec", "ingress") == nil && at(o, "spec", "egress") == nil {
			deny = true
		}
		if len(list(o, "spec", "ingress")) > 0 {
			out = append(out, name(o)+": lets something in to an agent pod")
		}
		for i, r := range list(o, "spec", "egress") {
			switch to, ports := list(r, "to"), list(r, "ports"); {
			case peersAre(to, server) && portsAre(ports, fmt.Sprintf("TCP %d", runner), "TCP runner"):
				open(sel, ports, func(string, any) string { return "the runner port" })
			case peersAre(to, dns) && portsAre(ports, "UDP 53", "TCP 53"):
				open(sel, ports, func(proto string, _ any) string { return "DNS " + proto + " 53" })
			default:
				out = append(out, fmt.Sprintf("%s: egress %d %v is wider than the server's runner port (TCP %d) and the cluster DNS (53)", name(o), i, r, runner))
			}
		}
	}
	if !deny {
		out = append(out, fmt.Sprintf("no default deny both ways (podSelector {}) in %s", agents))
	}
	for _, w := range []string{"the runner port", "DNS UDP 53", "DNS TCP 53"} {
		if !opened[w] {
			out = append(out, fmt.Sprintf("no way from every pod in %s to %s", agents, w))
		}
	}
	return out
}

// keysAre: m's keys are exactly want.
func keysAre(m map[string]any, want ...string) bool {
	return slices.Equal(slices.Sorted(maps.Keys(m)), slices.Sorted(slices.Values(want)))
}

// clusterConfig: the server's config.json (the ConfigMap factory-config)
// has the shape cmd/factoryd/config.go reads, with "cluster": its namespace
// is the agents' namespace the chart makes, and its runnerURL is the
// factory-runner Service of the release on the port that leads to the
// server's runner port. It returns the agents' namespace too.
func clusterConfig(render []map[string]any, release string) (string, []string) {
	var cm []map[string]any
	for _, o := range render {
		if str(o, "kind") == "ConfigMap" && namespace(o) == release && str(o, "metadata", "name") == "factory-config" {
			cm = append(cm, o)
		}
	}
	if len(cm) != 1 {
		return "", []string{fmt.Sprintf("%d ConfigMaps %s/factory-config, want 1", len(cm), release)}
	}
	var c map[string]any
	if err := json.Unmarshal([]byte(str(cm[0], "data", "config.json")), &c); err != nil {
		return "", []string{"config.json: " + err.Error()}
	}
	var out []string
	cl, _ := c["cluster"].(map[string]any)
	if !keysAre(c, "harnesses", "limits", "cluster") || !keysAre(cl, "namespace", "runtimeClass", "runnerImage", "runnerURL", "workspace", "resources", "priorityClasses") {
		out = append(out, fmt.Sprintf("config.json keys %v, cluster %v: want what cmd/factoryd/config.go reads", slices.Sorted(maps.Keys(c)), slices.Sorted(maps.Keys(cl))))
	}
	if ws, _ := cl["workspace"].(map[string]any); !keysAre(ws, "size", "storageClass") {
		out = append(out, fmt.Sprintf("config.json cluster.workspace %v, want size and storageClass", ws))
	}
	if res, _ := cl["resources"].(map[string]any); !keysAre(res, "requests", "limits", "runtimeOverhead", "nodeReserve", "alwaysOnHeadroom") {
		out = append(out, fmt.Sprintf("config.json cluster.resources %v, want requests, limits, runtimeOverhead, nodeReserve, alwaysOnHeadroom", res))
	} else {
		for _, k := range []string{"requests", "limits", "runtimeOverhead", "nodeReserve", "alwaysOnHeadroom"} {
			if pair, _ := res[k].(map[string]any); !keysAre(pair, "cpu", "memory") {
				out = append(out, fmt.Sprintf("config.json cluster.resources.%s %v, want cpu and memory", k, pair))
			}
		}
	}
	if pc, _ := cl["priorityClasses"].(map[string]any); !keysAre(pc, "alwaysOn", "onDemand") ||
		str(pc, "alwaysOn") != release+"-always-on" || str(pc, "onDemand") != release+"-on-demand" {
		out = append(out, fmt.Sprintf("config.json cluster.priorityClasses %v, want alwaysOn=%s-always-on onDemand=%s-on-demand", pc, release, release))
	}
	hs, _ := c["harnesses"].(map[string]any)
	for n, h := range hs {
		if h, _ := h.(map[string]any); !keysAre(h, "image", "adapter") && !keysAre(h, "image", "adapter", "keeper") {
			out = append(out, fmt.Sprintf("config.json harness %s: %v, want image, adapter and optional keeper", n, h))
		}
	}
	agents, _ := cl["namespace"].(string)
	made := false
	for _, o := range render {
		made = made || str(o, "kind") == "Namespace" && str(o, "metadata", "name") == agents
	}
	if !made {
		out = append(out, fmt.Sprintf("config.json cluster.namespace %q is no Namespace the chart makes", agents))
	}
	if agents == release {
		out = append(out, fmt.Sprintf("config.json cluster.namespace is the release's own namespace %s", release))
	}
	runner, _, err := serverPort(render, release, "runner")
	if err != nil {
		return agents, append(out, err.Error())
	}
	url, _ := cl["runnerURL"].(string)
	host, port, _ := strings.Cut(strings.TrimPrefix(url, "ws://"), ":")
	svc, p, err := servicePort(render, release, "factory-runner", nil)
	if err == nil {
		var got int
		if got, err = leadsTo(svc, p, render); err == nil && got != runner {
			err = fmt.Errorf("leads to port %d", got)
		}
	}
	if err != nil || host != "factory-runner."+release+".svc" || port != fmt.Sprint(at(p, "port")) || !strings.HasPrefix(url, "ws://") {
		out = append(out, fmt.Sprintf("config.json cluster.runnerURL %q (%v): want ws://factory-runner.%s.svc:<its port> to the server's runner port %d", url, err, release, runner))
	}
	return agents, out
}

// agentsRender is the chart's stage 3 shape, installed in namespace factory,
// with agents in factory-agents.
const agentsRender = `
apiVersion: v1
kind: Namespace
metadata: {name: factory-agents}
---
kind: NetworkPolicy
metadata: {name: default-deny, namespace: factory-agents}
spec: {podSelector: {}, policyTypes: [Ingress, Egress]}
---
kind: NetworkPolicy
metadata: {name: to-the-runner-port, namespace: factory-agents}
spec:
  podSelector: {}
  policyTypes: [Egress]
  egress:
    - to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: factory}}, podSelector: {matchLabels: {app.kubernetes.io/name: factory, app.kubernetes.io/component: server}}}]
      ports: [{protocol: TCP, port: 8081}]
    - to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: kube-system}}, podSelector: {matchLabels: {k8s-app: kube-dns}}}]
      ports: [{protocol: UDP, port: 53}, {protocol: TCP, port: 53}]
---
kind: ServiceAccount
metadata: {name: factory-server}
---
kind: Role
metadata: {name: factory-server, namespace: factory-agents}
rules:
  - {apiGroups: [""], resources: [pods], verbs: [create, list, delete]}
  - {apiGroups: [""], resources: [secrets], verbs: [create, list, delete]}
  - {apiGroups: [""], resources: [persistentvolumeclaims], verbs: [create]}
---
kind: RoleBinding
metadata: {name: factory-server, namespace: factory-agents}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: factory-server}
subjects: [{kind: ServiceAccount, name: factory-server, namespace: factory}]
---
kind: ClusterRole
metadata: {name: factory-factory-nodes}
rules:
  - {apiGroups: [""], resources: [nodes], verbs: [list]}
---
kind: ClusterRoleBinding
metadata: {name: factory-factory-nodes}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: factory-factory-nodes}
subjects: [{kind: ServiceAccount, name: factory-server, namespace: factory}]
---
kind: PriorityClass
metadata: {name: factory-always-on}
value: 100000
globalDefault: false
preemptionPolicy: PreemptLowerPriority
---
kind: PriorityClass
metadata: {name: factory-on-demand}
value: 10000
globalDefault: false
preemptionPolicy: Never
---
kind: ConfigMap
metadata: {name: factory-config}
data:
  config.json: '{"harnesses":{"h":{"image":"i","adapter":["a"]}},"limits":{},"cluster":{"namespace":"factory-agents","runtimeClass":"r","runnerImage":"i","runnerURL":"ws://factory-runner.factory.svc:8081","workspace":{"size":"1Gi","storageClass":""},"resources":{"requests":{"cpu":"250m","memory":"256Mi"},"limits":{"cpu":"1000m","memory":"1Gi"},"runtimeOverhead":{"cpu":"100m","memory":"128Mi"},"nodeReserve":{"cpu":"250m","memory":"512Mi"},"alwaysOnHeadroom":{"cpu":"350m","memory":"384Mi"}},"priorityClasses":{"alwaysOn":"factory-always-on","onDemand":"factory-on-demand"}}}'
---
apiVersion: v1
kind: Service
metadata: {name: factory-runner}
spec:
  selector: {app.kubernetes.io/name: factory, app.kubernetes.io/component: server}
  ports: [{name: runner, port: 8081, targetPort: runner}]
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: factory-server}
spec:
  template:
    metadata:
      labels: {app.kubernetes.io/name: factory, app.kubernetes.io/component: server}
    spec:
      serviceAccountName: factory-server
      containers:
        - name: factoryd
          ports:
            - {name: api, containerPort: 8080}
            - {name: runner, containerPort: 8081}
`

// agentsChecks runs the three rules on a render installed in factory.
func agentsChecks(t *testing.T, doc string) string {
	t.Helper()
	r := rendered(t, doc)
	agents, out := clusterConfig(r, "factory")
	out = append(out, serverRole(r, "factory", agents)...)
	out = append(out, priorityClasses(r, "factory")...)
	out = append(out, agentEgress(r, "factory", agents)...)
	return strings.Join(out, "; ")
}

func TestAgentsRules(t *testing.T) {
	if got := agentsChecks(t, agentsRender); got != "" {
		t.Errorf("the chart's shape: %s", got)
	}
	rep := func(old, new string) string {
		if !strings.Contains(agentsRender, old) {
			t.Fatalf("the shape has no %q", old)
		}
		return strings.Replace(agentsRender, old, new, 1)
	}
	for _, c := range []struct{ doc, want string }{
		// The Role: one verb or resource more, a wildcard, a rule this
		// check does not read, cluster-wide or in another namespace.
		{rep("verbs: [create, list, delete]}", "verbs: [create, list, delete, get]}"), "/pods get /pods list"},
		{rep("verbs: [create]}", "verbs: [create, delete]}"), "/persistentvolumeclaims delete"},
		{rep("resources: [pods]", "resources: [pods, pods/exec]"), "/pods/exec create"},
		{rep("verbs: [create, list, delete]}", "verbs: ['*']}"), "/pods *"},
		{rep(`apiGroups: [""], resources: [pods]`, `apiGroups: ["", apps], resources: [pods]`), "apps/pods create"},
		{rep("resources: [persistentvolumeclaims], verbs: [create]}", "resources: [persistentvolumeclaims], verbs: [create], nonResourceURLs: ['*']}"), "has nonResourceURLs"},
		{rep("verbs: [create]}", "verbs: []}"), "want exactly"},
		{rep("verbs: [list]}", "verbs: [list, get]}"), "/nodes get /nodes list"},
		{rep("resources: [nodes], verbs: [list]}", "resources: [nodes, pods], verbs: [list]}"), "/pods list"},
		{rep("kind: ClusterRoleBinding\nmetadata: {name: factory-factory-nodes}\nroleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: factory-factory-nodes}\nsubjects: [{kind: ServiceAccount, name: factory-server, namespace: factory}]",
			"kind: ClusterRoleBinding\nmetadata: {name: factory-factory-nodes}\nroleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: factory-factory-nodes}\nsubjects: [{kind: ServiceAccount, name: default, namespace: factory}]"), "want the ServiceAccount factory/factory-server alone"},
		{agentsRender + "---\nkind: ClusterRole\nmetadata: {name: x}\n", "want one named factory-factory-nodes"},
		{agentsRender + "---\nkind: ClusterRoleBinding\nmetadata: {name: x}\n", "want one named factory-factory-nodes"},
		{rep("preemptionPolicy: Never", "preemptionPolicy: PreemptLowerPriority"), `preemptionPolicy "PreemptLowerPriority", want "Never"`},
		{rep("value: 100000\nglobalDefault: false", "value: 100000\nglobalDefault: true"), "globalDefault true, want false"},
		{rep("value: 100000", "value: 5000"), "must be greater than"},
		{agentsRender + "---\nkind: Role\nmetadata: {name: x}\n", "want one, in factory-agents"},
		{rep("kind: Role\nmetadata: {name: factory-server, namespace: factory-agents}", "kind: Role\nmetadata: {name: factory-server}"), "want one, in factory-agents"},
		{rep("name: factory-server, namespace: factory}]", "name: default, namespace: factory}]"), "want the ServiceAccount factory/factory-server alone"},
		{rep("subjects: [{kind: ServiceAccount, name: factory-server, namespace: factory}]", "subjects: [{kind: ServiceAccount, name: factory-server, namespace: factory}, {kind: Group, name: system:authenticated}]"), "alone"},
		{rep("serviceAccountName: factory-server", "serviceAccountName: default"), `serviceAccountName "default"`},
		{rep("kind: ServiceAccount\nmetadata: {name: factory-server}", "kind: ConfigMap\nmetadata: {name: sa}"), "0 ServiceAccounts factory/factory-server"},
		// The way out: anywhere, any port, the API server's address, the
		// server's API port, another namespace's pods, a way in, no deny.
		{rep("ports: [{protocol: TCP, port: 8081}]", "ports: [{protocol: TCP, port: 8081}, {protocol: TCP, port: 8080}]"), "wider than"},
		{rep("ports: [{protocol: TCP, port: 8081}]", "ports: []"), "wider than"},
		{rep("ports: [{protocol: TCP, port: 8081}]", "ports: [{protocol: TCP, port: 8081, endPort: 9000}]"), "wider than"},
		{rep("    - to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: factory}}", "    - to: [{ipBlock: {cidr: 0.0.0.0/0}}]\n      ports: [{port: 443}]\n    - to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: factory}}"), "wider than"},
		{rep("    - to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: kube-system}}, podSelector: {matchLabels: {k8s-app: kube-dns}}}]", "    - to: [{namespaceSelector: {}}]"), "wider than"},
		{rep("    - to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: factory}}, podSelector: {matchLabels: {app.kubernetes.io/name: factory, app.kubernetes.io/component: server}}}]", "    - to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: factory}}}]"), "wider than"},
		{rep("ports: [{protocol: UDP, port: 53}, {protocol: TCP, port: 53}]", "ports: [{protocol: UDP, port: 53}, {protocol: TCP, port: 443}]"), "wider than"},
		{rep("  policyTypes: [Egress]\n  egress:", "  policyTypes: [Egress]\n  ingress: [{}]\n  egress:"), "lets something in"},
		{agentsRender + "---\nkind: NetworkPolicy\nmetadata: {name: all, namespace: factory-agents}\nspec: {podSelector: {}, policyTypes: [Egress], egress: [{}]}\n", "NetworkPolicy factory-agents/all: egress 0"},
		{rep("spec: {podSelector: {}, policyTypes: [Ingress, Egress]}", "spec: {podSelector: {}, policyTypes: [Ingress]}"), "no default deny"},
		{rep("ports: [{protocol: TCP, port: 8081}]", "ports: [{protocol: UDP, port: 53}]"), "no way from every pod in factory-agents to the runner port"},
		// review #101 r1: a range without a protocol, DNS missing or half
		// of it, the runner allowed to some pods only.
		{rep("ports: [{protocol: TCP, port: 8081}]", "ports: [{port: 8081, endPort: 9000}]"), "wider than"},
		{rep("ports: [{protocol: UDP, port: 53}, {protocol: TCP, port: 53}]", "ports: [{protocol: UDP, port: 53}]"), "no way from every pod in factory-agents to DNS TCP 53"},
		{rep("    - to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: kube-system}}, podSelector: {matchLabels: {k8s-app: kube-dns}}}]\n      ports: [{protocol: UDP, port: 53}, {protocol: TCP, port: 53}]\n", ""), "to DNS UDP 53"},
		{rep("metadata: {name: to-the-runner-port, namespace: factory-agents}\nspec:\n  podSelector: {}", "metadata: {name: to-the-runner-port, namespace: factory-agents}\nspec:\n  podSelector: {matchLabels: {some: pods}}"), "no way from every pod in factory-agents to the runner port"},
		// config.json: another namespace, another Service, a key the
		// server does not read or a missing one.
		{rep(`"namespace":"factory-agents"`, `"namespace":"elsewhere"`), `"elsewhere" is no Namespace the chart makes`},
		{rep(`"namespace":"factory-agents"`, `"namespace":"factory"`), "the release's own namespace factory"},
		{rep("ws://factory-runner.factory.svc:8081", "ws://factory-api.factory.svc:8081"), "cluster.runnerURL"},
		{rep("ws://factory-runner.factory.svc:8081", "ws://factory-runner.other.svc:8081"), "cluster.runnerURL"},
		{rep("ws://factory-runner.factory.svc:8081", "ws://factory-runner.factory.svc:8080"), "cluster.runnerURL"},
		{rep("ports: [{name: runner, port: 8081, targetPort: runner}]", "ports: [{name: runner, port: 8081, targetPort: api}]"), "leads to port 8080"},
		{rep(`,"storageClass":""}`, `}`), "cluster.workspace"},
		{rep(`"image":"i","adapter":["a"]}`, `"image":"i"}`), "harness h"},
		{rep(`"runnerImage":"i",`, ``), "want what cmd/factoryd/config.go reads"},
	} {
		if got := agentsChecks(t, c.doc); !strings.Contains(got, c.want) {
			t.Errorf("want %q, got %q", c.want, got)
		}
	}
}

// repoValues reads the chart's values.yaml.
func repoValues(t *testing.T, chart string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(chart, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := yaml.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestChartAgents is stage 3's render rules on charts/factory (S6): the
// Role, the agents' way out and config.json, rendered with the chart's
// made-up example values (charts/factory/ci) and, when FACTORY_VALUES names
// one, with the environment's; every value the chart must refuse, refused
// by name; and no environment value among the chart's defaults. Skipped
// without helm, except under CI, as TestChart.
func TestChartAgents(t *testing.T) {
	chart := filepath.Join("..", "..", "charts", "factory")
	bin := os.Getenv("FACTORY_HELM")
	if bin == "" {
		bin = "helm"
	}
	if _, err := exec.LookPath(bin); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("no helm (%v): stage 3's render rules need it in CI", err)
		}
		t.Skipf("no helm (%v)", err)
	}
	ns := "factory"
	example := []string{"-f", filepath.Join(chart, "ci", "example-values.yaml")}
	renders := [][]string{example}
	// Sizes the server takes as above zero render (review #101 r2: the
	// server reads a Kubernetes quantity, exponents and a sign too).
	for _, size := range []string{"2e10", "+20Gi", "0.5Gi", "500M", "1E+3"} {
		renders = append(renders, append(slices.Clone(example), "--set-string", "agents.workspace.size="+size))
	}
	renders = append(renders, append(slices.Clone(example), "--set-json", `harnesses.fake.keeper=["/k"]`))
	if v := os.Getenv("FACTORY_VALUES"); v != "" {
		renders = append(renders, []string{"-f", v})
	}
	for _, args := range renders {
		out, stderr, err := helm(t, bin, chart, ns, args...)
		if err != nil {
			t.Fatalf("the render %v failed: %v\n%s", args, err, stderr)
		}
		r, err := objects(out)
		if err != nil {
			t.Fatal(err)
		}
		r = place(r, ns)
		agents, problems := clusterConfig(r, ns)
		problems = append(problems, serverRole(r, ns, agents)...)
		problems = append(problems, priorityClasses(r, ns)...)
		problems = append(problems, agentEgress(r, ns, agents)...)
		if len(problems) != 0 {
			t.Errorf("the render %v:\n%s", args, strings.Join(problems, "\n"))
		}
	}

	// Refused, each by the value's name: what the server needs to make a
	// pod has no default and no bad shape gets through to the server.
	for _, c := range []struct {
		set  []string
		want string
	}{
		{[]string{"--set", "agents.runtimeClass="}, "agents.runtimeClass is required"},
		{[]string{"--set", "agents.runtimeClass= "}, "agents.runtimeClass is required"},
		{[]string{"--set", "agents.runnerImage="}, "agents.runnerImage is required"},
		{[]string{"--set", "agents.workspace.size="}, "agents.workspace.size is required"},
		{[]string{"--set-json", "agents.runtimeClass=true"}, "agents.runtimeClass must be a string"},
		{[]string{"--set-json", "agents.workspace.size=20"}, "agents.workspace.size must be a string"},
		{[]string{"--set-json", "agents.workspace.storageClass=null"}, "agents.workspace.storageClass must be a string"},
		{[]string{"--set-json", "harnesses={}"}, "harnesses: at least one is required"},
		{[]string{"--set-json", "harnesses=null"}, "harnesses must be a map"},
		{[]string{"--set-json", "harnesses.fake=3"}, "harnesses.fake must be {image, adapter}"},
		{[]string{"--set", "harnesses.fake.image="}, "harnesses.fake.image is required"},
		{[]string{"--set-json", "harnesses.fake.image=1"}, "harnesses.fake.image is required"},
		{[]string{"--set-json", "harnesses.fake.adapter=[]"}, "harnesses.fake.adapter is required"},
		{[]string{"--set-json", `harnesses.fake.adapter="/a"`}, "harnesses.fake.adapter is required"},
		{[]string{"--set-json", "harnesses.fake.adapter=[1]"}, "harnesses.fake.adapter must be a list of strings"},
		{[]string{"--set-json", `harnesses.fake.adapter=[""]`}, "harnesses.fake.adapter: the first word"},
		{[]string{"--set-json", `harnesses.fake.keeper=[]`}, "harnesses.fake.keeper must be a non-empty list of strings"},
		{[]string{"--set-json", `harnesses.fake.keeper=[1]`}, "harnesses.fake.keeper must be a list of strings"},
		{[]string{"--set-json", `harnesses.fake.keeper=[""]`}, "harnesses.fake.keeper: the first word"},
		{[]string{"--set", "harnesses.fake.extra=1"}, "harnesses.fake: only image, adapter and keeper, not extra"},
		// review #101 r1: one namespace for both, no namespace, a size the
		// server refuses, a misspelt key.
		{[]string{"--set", "agents.namespace=" + ns}, "agents.namespace must not be the release's namespace"},
		{[]string{"--set", "agents.namespace="}, "agents.namespace must be a namespace name"},
		{[]string{"--set", "agents.namespace=Agents"}, "agents.namespace must be a namespace name"},
		{[]string{"--set-string", "agents.workspace.size=0"}, "agents.workspace.size must be a Kubernetes quantity above zero"},
		{[]string{"--set", "agents.workspace.size=0Gi"}, "agents.workspace.size must be a Kubernetes quantity above zero"},
		{[]string{"--set", "agents.workspace.size=20Gx"}, "agents.workspace.size must be a Kubernetes quantity above zero"},
		// review #101 r2: the server's grammar (resource.ParseQuantity), not a
		// narrower one: these are refused there too.
		{[]string{"--set-string", "agents.workspace.size=0e5"}, "agents.workspace.size must be a Kubernetes quantity above zero"},
		{[]string{"--set-string", "agents.workspace.size=-1Gi"}, "agents.workspace.size must be a Kubernetes quantity above zero"},
		{[]string{"--set-string", "agents.workspace.size=1K"}, "agents.workspace.size must be a Kubernetes quantity above zero"},
		{[]string{"--set-string", "agents.workspace.size=1e"}, "agents.workspace.size must be a Kubernetes quantity above zero"},
		{[]string{"--set", "agents.workspace.storageClas=x"}, "agents.workspace.storageClas: not a value of this chart"},
		{[]string{"--set", "agents.runtimeclass=x"}, "agents.runtimeclass: not a value of this chart"},
		{[]string{"--set", "agents.resources.extra=1"}, "agents.resources.extra: not a value of this chart"},
		{[]string{"--set-string", "agents.resources.requests.cpu=0"}, "agents.resources.requests.cpu must be above zero"},
		{[]string{"--set", "agents.resources.limits.memory=-1Gi"}, "agents.resources.limits.memory must be a valid non-negative Kubernetes quantity"},
		{[]string{"--set-json", "agents.resources.nodeReserve.cpu=250"}, "agents.resources.nodeReserve.cpu must be a string"},
		{[]string{"--set", "agents.priorityClasses.extra=1"}, "agents.priorityClasses.extra: not a value of this chart"},
		{[]string{"--set-json", "agents.priorityClasses.alwaysOnValue=1.5"}, "agents.priorityClasses.alwaysOnValue must be a whole integer"},
		{[]string{"--set", "agents.priorityClasses.alwaysOnValue=100"}, "agents.priorityClasses.alwaysOnValue must be greater than onDemandValue"},
		{[]string{"--set", "agents.priorityClasses.onDemandValue=-1"}, "agents.priorityClasses.onDemandValue must be non-negative"},
	} {
		_, stderr, err := helm(t, bin, chart, ns, append(slices.Clone(example), c.set...)...)
		if err == nil || !strings.Contains(stderr, c.want) {
			t.Errorf("%v: exit %v, stderr %q, want a failure that says %q", c.set, err, stderr, c.want)
		}
	}

	// No environment value among the chart's defaults: what differs per
	// cluster is empty there, so the defaults alone do not render.
	v := repoValues(t, chart)
	for _, k := range [][]string{{"server", "image"}, {"agents", "runtimeClass"}, {"agents", "runnerImage"}, {"agents", "workspace", "storageClass"}, {"server", "storage", "storageClass"}} {
		if s, ok := at(v, k...).(string); !ok || s != "" {
			t.Errorf("values.yaml %s is %v, want \"\": a cluster's value comes from its values file", strings.Join(k, "."), at(v, k...))
		}
	}
	if h, ok := v["harnesses"].(map[string]any); !ok || len(h) != 0 {
		t.Errorf("values.yaml harnesses is %v, want {}: a harness's image comes from the cluster's values file", v["harnesses"])
	}
	if _, stderr, err := helm(t, bin, chart, ns, "--set", "server.image=x"); err == nil || !strings.Contains(stderr, "is required") {
		t.Errorf("the defaults with only an image rendered (exit %v, %q): a required value has a default", err, stderr)
	}
}

// TestWorkspaceSizesInTheChart: the chart takes a workspace size exactly
// when the server does, over testdata/workspace-sizes.txt, which
// TestWorkspaceSizes (internal/compute) holds the server to (review #101
// r2, #103 r1).
func TestWorkspaceSizesInTheChart(t *testing.T) {
	chart := filepath.Join("..", "..", "charts", "factory")
	bin := os.Getenv("FACTORY_HELM")
	if bin == "" {
		bin = "helm"
	}
	if _, err := exec.LookPath(bin); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("no helm (%v): the size rule needs it in CI", err)
		}
		t.Skipf("no helm (%v)", err)
	}
	b, err := os.ReadFile(filepath.Join("testdata", "workspace-sizes.txt"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		v, want, ok := strings.Cut(line, "\t")
		if !ok || (want != "yes" && want != "no") {
			t.Fatalf("workspace-sizes.txt: %q is not VALUE<tab>yes|no", line)
		}
		n++
		_, stderr, err := helm(t, bin, chart, "factory", "-f", filepath.Join(chart, "ci", "example-values.yaml"), "--set-string", "agents.workspace.size="+v)
		switch {
		case want == "yes" && err != nil:
			t.Errorf("size %q: the server takes it, the chart refused it: %s", v, stderr)
		case want == "no" && (err == nil || !strings.Contains(stderr, "agents.workspace.size")):
			t.Errorf("size %q: the server refuses it, the chart: exit %v, %q", v, err, stderr)
		}
	}
	if n < 40 {
		t.Errorf("workspace-sizes.txt has %d sizes: the list is what holds the chart to the server", n)
	}
}
