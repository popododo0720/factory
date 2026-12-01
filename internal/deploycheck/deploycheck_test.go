// Package deploycheck checks what puts factory on a cluster, the way stage
// 0's checks without a cluster say (checks 3 and 4(가) of Shared
// 2026-12-01-stage0-omni verify.md): the chart charts/factory, rendered with
// the environment's values file, and the manifests the environment applies
// beside it (a NodePort Service for the home network, say). The values and
// those manifests live outside this repository; they come in by path. It
// reads YAML, so it is tests only (rationale 4-9: the YAML parser stays out
// of every binary). The rules are proved on small manifests here and run on
// a real chart by TestChart, through helm.
package deploycheck

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// apiPort is the server container's API port: the only one a way in from
// outside the cluster (an Ingress, a NodePort or LoadBalancer Service) may
// lead to.
const apiPort = 8080

// objects reads a stream of YAML documents, as helm template writes and a
// manifest file holds (JSON is YAML too), and drops the empty ones (a
// document of comments only). A list (kind List, ServiceList, …) is its
// items, the way kubectl apply takes it (review #88 r1).
func objects(b []byte) ([]map[string]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var out []map[string]any
	for {
		var o map[string]any
		err := dec.Decode(&o)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		items, err := flatten(o)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
}

func flatten(o map[string]any) ([]map[string]any, error) {
	if o == nil {
		return nil, nil
	}
	if !strings.HasSuffix(str(o, "kind"), "List") {
		return []map[string]any{o}, nil
	}
	var out []map[string]any
	for i, it := range list(o, "items") {
		m, ok := it.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: item %d is no object", str(o, "kind"), i)
		}
		f, err := flatten(m)
		if err != nil {
			return nil, err
		}
		out = append(out, f...)
	}
	return out, nil
}

func at(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func str(v any, keys ...string) string {
	s, _ := at(v, keys...).(string)
	return s
}

func list(v any, keys ...string) []any {
	l, _ := at(v, keys...).([]any)
	return l
}

func name(o map[string]any) string {
	return fmt.Sprintf("%s %s/%s", str(o, "kind"), namespace(o), str(o, "metadata", "name"))
}

func namespace(o map[string]any) string { return str(o, "metadata", "namespace") }

// place puts every object that names no namespace in ns, the way installing
// it does: helm install -n puts the chart's objects in the release's
// namespace (review #84 r3).
func place(objs []map[string]any, ns string) []map[string]any {
	for _, o := range objs {
		m, _ := o["metadata"].(map[string]any)
		if m == nil {
			m = map[string]any{}
			o["metadata"] = m
		}
		if s, _ := m["namespace"].(string); s == "" {
			m["namespace"] = ns
		}
	}
	return objs
}

// clusterScoped are the kinds that live in no namespace.
var clusterScoped = map[string]bool{
	"Namespace": true, "Node": true, "PersistentVolume": true, "StorageClass": true,
	"RuntimeClass": true, "PriorityClass": true, "IngressClass": true, "CSIDriver": true,
	"ClusterRole": true, "ClusterRoleBinding": true, "CustomResourceDefinition": true,
	"APIService": true, "ValidatingWebhookConfiguration": true, "MutatingWebhookConfiguration": true,
}

// opensKeys are the fields that open a port past the cluster's own network.
var opensKeys = []string{"hostPort", "hostNetwork", "nodePort", "externalIPs"}

// opens lists, at any depth of v, every field of opensKeys and every value
// NodePort or LoadBalancer, by path. It reads the decoded values, not the
// text: a quoted "Node\u0050ort" is a NodePort too, and a comment is not.
func opens(v any, path string) []string {
	var out []string
	switch v := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if slices.Contains(opensKeys, k) {
				out = append(out, path+"."+k)
			}
			out = append(out, opens(v[k], path+"."+k)...)
		}
	case map[any]any:
		out = append(out, path+": a key that is not a string")
	case []any:
		for i, e := range v {
			out = append(out, opens(e, fmt.Sprintf("%s[%d]", path, i))...)
		}
	case string:
		if v == "NodePort" || v == "LoadBalancer" {
			out = append(out, path+"="+v)
		}
	}
	return out
}

// renderOpens: check 4(가), the chart. Nothing it renders opens a port past
// the cluster: that is left to an Ingress and to the environment.
func renderOpens(render []map[string]any) []string {
	var out []string
	for _, o := range render {
		for _, p := range opens(o, "") {
			out = append(out, name(o)+": "+p)
		}
	}
	return out
}

// podTemplates are the pod specs of the render in namespace ns, by object:
// every pod a Service there could select. An object of another kind that
// holds containers makes pods this does not know how to read, which is an
// error, not a pod the less (review #88 r2).
func podTemplates(render []map[string]any, ns string) (map[string]map[string]any, error) {
	out := map[string]map[string]any{}
	for _, o := range render {
		if namespace(o) != ns {
			continue
		}
		var pod any
		switch str(o, "kind") {
		case "StatefulSet", "Deployment", "DaemonSet", "ReplicaSet", "ReplicationController", "Job":
			pod = at(o, "spec", "template")
		case "CronJob":
			pod = at(o, "spec", "jobTemplate", "spec", "template")
		case "Pod":
			pod = o
		default:
			if holdsContainers(o) {
				return nil, fmt.Errorf("%s holds containers: a kind this check does not read", name(o))
			}
			continue
		}
		m, ok := pod.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s has no pod template", name(o))
		}
		out[name(o)] = m
	}
	return out, nil
}

// holdsContainers: a key containers at any depth of v.
func holdsContainers(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			if k == "containers" || holdsContainers(e) {
				return true
			}
		}
	case []any:
		for _, e := range v {
			if holdsContainers(e) {
				return true
			}
		}
	}
	return false
}

// selects: every key of the selector is a label of the pod, with that value.
func selects(selector, labels map[string]any) bool {
	if len(selector) == 0 {
		return false
	}
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// targetPort follows a Service port to the container port it leads to on a
// pod: a name is looked up among the pod's container ports, a number must be
// one of them, none is the Service port.
func targetPort(pod map[string]any, port map[string]any) (int, error) {
	t := at(port, "targetPort")
	if t == nil {
		t = at(port, "port")
	}
	for _, c := range list(pod, "spec", "containers") {
		for _, p := range list(c, "ports") {
			cp, _ := at(p, "containerPort").(int)
			switch t := t.(type) {
			case string:
				if str(p, "name") == t {
					return cp, nil
				}
			case int:
				if cp == t {
					return cp, nil
				}
			}
		}
	}
	return 0, fmt.Errorf("targetPort %v is no container port of the pod", t)
}

// leadsTo follows one port of a Service to the container port it reaches in
// the render: the Service must select the pods of exactly one object, in its
// own namespace (a Service selects no pod of another). By what it points
// at, not by its name: a port named api that leads to 8081 is 8081.
func leadsTo(svc, port map[string]any, render []map[string]any) (int, error) {
	sel, _ := at(svc, "spec", "selector").(map[string]any)
	pods, err := podTemplates(render, namespace(svc))
	if err != nil {
		return 0, err
	}
	var to []string
	got := 0
	for n, pod := range pods {
		labels, _ := at(pod, "metadata", "labels").(map[string]any)
		if selects(sel, labels) {
			to = append(to, n)
			got, err = targetPort(pod, port)
		}
	}
	if len(to) != 1 {
		return 0, fmt.Errorf("selects %v in the render, want the pods of one object", to)
	}
	return got, err
}

// servicePort is the port of the Service called svc in namespace ns of the
// render that a reference (a name or a number) names. An Ingress backend is
// a Service of the Ingress's own namespace: one of the same name elsewhere
// is not it (review #84 r3).
func servicePort(render []map[string]any, ns, svc string, ref any) (map[string]any, map[string]any, error) {
	var found []map[string]any
	for _, o := range render {
		if str(o, "kind") == "Service" && namespace(o) == ns && str(o, "metadata", "name") == svc {
			found = append(found, o)
		}
	}
	if len(found) != 1 {
		return nil, nil, fmt.Errorf("%d Services %s/%s in the render, want 1", len(found), ns, svc)
	}
	o := found[0]
	for _, p := range list(o, "spec", "ports") {
		p, _ := p.(map[string]any)
		if (ref != nil && (ref == at(p, "name") || ref == at(p, "port"))) || (ref == nil && len(list(o, "spec", "ports")) == 1) {
			return o, p, nil
		}
	}
	return nil, nil, fmt.Errorf("Service %s/%s has no port %v", ns, svc, ref)
}

// ingressBackends: checks 3 and 4(가). The render has one Ingress, and
// ingressesLead holds for it.
func ingressBackends(render []map[string]any) []string {
	n := 0
	for _, o := range render {
		if str(o, "kind") == "Ingress" {
			n++
		}
	}
	out := ingressesLead(render, render)
	if n != 1 {
		out = append(out, fmt.Sprintf("%d Ingress objects, want 1", n))
	}
	return out
}

// ingressesLead: every Ingress among objs has a backend, and every backend
// is the Service factory-api of the render in the Ingress's namespace on a
// port that leads to the server's API port: by the Service's port and on to
// the pod of that namespace, not by names.
// Any Ingress: the chart's, one the environment's values make the chart
// render, one the environment applies beside it (review #84 r2).
func ingressesLead(objs, render []map[string]any) []string {
	var out []string
	for _, o := range objs {
		if str(o, "kind") != "Ingress" {
			continue
		}
		var backends []any
		if b := at(o, "spec", "defaultBackend"); b != nil {
			backends = append(backends, b)
		}
		for _, r := range list(o, "spec", "rules") {
			for _, p := range list(r, "http", "paths") {
				backends = append(backends, at(p, "backend"))
			}
		}
		if len(backends) == 0 {
			out = append(out, name(o)+": no backend")
		}
		for _, b := range backends {
			s := str(b, "service", "name")
			if s != "factory-api" {
				out = append(out, fmt.Sprintf("%s: a backend is %q, not factory-api", name(o), s))
				continue
			}
			ref := at(b, "service", "port", "name")
			if ref == nil {
				ref = at(b, "service", "port", "number")
			}
			svc, port, err := servicePort(render, namespace(o), s, ref)
			if err == nil {
				var got int
				got, err = leadsTo(svc, port, render)
				if err == nil && got != apiPort {
					err = fmt.Errorf("leads to port %d", got)
				}
			}
			if err != nil {
				out = append(out, fmt.Sprintf("%s: backend %s %v: %v, want the server's port %d", name(o), s, ref, err, apiPort))
			}
		}
	}
	return out
}

// exposeOpens: check 4(가), the manifests the environment applies beside
// the chart. A Service of type NodePort or LoadBalancer has one port and it
// leads to the server's API port in the render (with the environment's
// values); it may name its nodePort. An Ingress among them leads to the
// API port (ingressesLead). Nothing else opens a port past the cluster.
// What is installed together is looked at together: a Service and the pods
// it selects may be in the render or among the manifests (review #88 r1).
// A namespaced object names its namespace: kubectl apply -f puts one that
// does not in the kubeconfig context's namespace, which this cannot see.
func exposeOpens(expose, render []map[string]any) []string {
	var out []string
	for _, o := range expose {
		if !clusterScoped[str(o, "kind")] && namespace(o) == "" {
			out = append(out, name(o)+": no namespace (kubectl apply would put it in the context's)")
		}
	}
	all := append(slices.Clone(render), expose...)
	out = append(out, ingressesLead(expose, all)...)
	for _, o := range expose {
		found := opens(o, "")
		typ := str(o, "spec", "type")
		if str(o, "kind") != "Service" || (typ != "NodePort" && typ != "LoadBalancer") {
			for _, p := range found {
				out = append(out, name(o)+": "+p)
			}
			continue
		}
		ports := list(o, "spec", "ports")
		for _, p := range found {
			if p != ".spec.type="+typ && p != ".spec.ports[0].nodePort" {
				out = append(out, name(o)+": "+p)
			}
		}
		if len(ports) != 1 {
			out = append(out, fmt.Sprintf("%s: %d ports, want 1", name(o), len(ports)))
			continue
		}
		port, _ := ports[0].(map[string]any)
		if got, err := leadsTo(o, port, all); err != nil || got != apiPort {
			out = append(out, fmt.Sprintf("%s: leads to port %d (%v), want %d", name(o), got, err, apiPort))
		}
	}
	return out
}

func mustObjects(t *testing.T, s string) []map[string]any {
	t.Helper()
	o, err := objects([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// rendered is a render installed in namespace factory.
func rendered(t *testing.T, s string) []map[string]any {
	t.Helper()
	return place(mustObjects(t, s), "factory")
}

// render is the shape of the chart's: two ClusterIP Services and the server.
const render = `
# a comment may say NodePort and hostNetwork
---
apiVersion: v1
kind: Service
metadata: {name: factory-api}
spec:
  selector: {app.kubernetes.io/name: factory, app.kubernetes.io/component: server}
  ports: [{name: api, port: 8080, targetPort: api}]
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
      containers:
        - name: factoryd
          ports:
            - {name: api, containerPort: 8080}
            - {name: runner, containerPort: 8081}
`

const ingress = `
kind: Ingress
metadata: {name: factory-api}
spec:
  tls: [{hosts: [a.example.com], secretName: factory-tls}]
  rules:
    - host: a.example.com
      http:
        paths:
          - path: /
            backend: {service: {name: factory-api, port: {name: api}}}
`

// lan is an environment's Service for the home network; %s is its port.
// The addresses here are examples (RFC 5737), not a real network's.
const lan = `
apiVersion: v1
kind: Service
metadata: {name: api-on-the-lan, namespace: factory}
spec:
  type: NodePort
  selector: {app.kubernetes.io/name: factory, app.kubernetes.io/component: server}
  ports:
%s`

const lanPort = "    - {name: api, port: 8080, targetPort: api, nodePort: 30999}\n"

func TestRenderOpens(t *testing.T) {
	if got := renderOpens(mustObjects(t, render)); len(got) != 0 {
		t.Errorf("the chart's shape: %v", got)
	}
	for bad, want := range map[string]string{
		"kind: Service\nmetadata: {name: s}\nspec: {type: NodePort}\n":                                          "spec.type=NodePort",
		"kind: Service\nmetadata: {name: s}\nspec: {type: LoadBalancer}\n":                                      "spec.type=LoadBalancer",
		"kind: Service\nmetadata: {name: s}\nspec: {type: \"Node\\u0050ort\"}\n":                                "spec.type=NodePort",
		"kind: Service\nmetadata: {name: s}\nspec: {ports: [{port: 1, nodePort: 30001}]}\n":                     "spec.ports[0].nodePort",
		"kind: Service\nmetadata: {name: s}\nspec: {externalIPs: [192.0.2.10]}\n":                               "spec.externalIPs",
		"kind: Pod\nmetadata: {name: p}\nspec: {hostNetwork: true}\n":                                           "spec.hostNetwork",
		"kind: Pod\nmetadata: {name: p}\nspec: {containers: [{ports: [{containerPort: 1, hostPort: 8081}]}]}\n": "spec.containers[0].ports[0].hostPort",
		"kind: Pod\nmetadata: {name: p}\nspec: {true: x}\n":                                                     "not a string",
	} {
		got := renderOpens(mustObjects(t, render+"---\n"+bad))
		if len(got) != 1 || !strings.Contains(got[0], want) {
			t.Errorf("%q: %v, want one with %q", bad, got, want)
		}
	}
	if _, err := objects([]byte("kind: Pod\nspec: {hostNetwork: false}\nspec: {}\n")); err == nil {
		t.Error("a key twice was read (Kubernetes takes the last one, this check might see the first)")
	}
}

func TestIngressBackends(t *testing.T) {
	if got := ingressBackends(rendered(t, render+"---\n"+ingress)); len(got) != 0 {
		t.Errorf("the chart's shape: %v", got)
	}
	byNumber := strings.Replace(ingress, "port: {name: api}", "port: {number: 8080}", 1)
	if got := ingressBackends(rendered(t, render+"---\n"+byNumber)); len(got) != 0 {
		t.Errorf("a backend port by number: %v", got)
	}
	for _, c := range []struct{ doc, want string }{
		{render, "0 Ingress objects"},
		{render + "---\n" + ingress + "---\n" + ingress, "2 Ingress objects"},
		{render + "---\n" + strings.Replace(ingress, "name: factory-api, port", "name: factory-runner, port", 1), `"factory-runner", not factory-api`},
		{render + "---\n" + ingress + "  defaultBackend: {service: {name: factory-runner}}\n", `"factory-runner", not factory-api`},
		{"kind: Ingress\nmetadata: {name: i}\nspec: {}\n", "no backend"},
		// review #84 r1: the name is right, the port is the runner's
		{strings.Replace(render, "port: 8080, targetPort: api", "port: 8080, targetPort: runner", 1) + "---\n" + ingress, "leads to port 8081"},
		{strings.Replace(render, "port: 8080, targetPort: api", "port: 8080, targetPort: 8081", 1) + "---\n" + ingress, "leads to port 8081"},
		{render + "---\n" + strings.Replace(ingress, "port: {name: api}", "port: {name: runner}", 1), "has no port runner"},
		{render + "---\n" + strings.Replace(ingress, "port: {name: api}", "port: {number: 8081}", 1), "has no port 8081"},
		{ingress, "0 Services factory/factory-api"},
		// review #84 r3: a Service of the same name in another namespace,
		// first in the render, is not the backend; nor are pods there.
		{strings.Replace(strings.Replace(render, "metadata: {name: factory-api}", "metadata: {name: factory-api, namespace: other}", 1), "kind: StatefulSet\nmetadata: {name: factory-server}", "kind: StatefulSet\nmetadata: {name: factory-server, namespace: other}", 1) +
			"---\n" + strings.Replace(strings.Replace(render, "port: 8080, targetPort: api", "port: 8080, targetPort: runner", 1), "kind: Service\nmetadata: {name: factory-runner}", "kind: ConfigMap\nmetadata: {name: r}", 1) + "---\n" + ingress, "leads to port 8081"},
		{strings.Replace(render, "kind: StatefulSet\nmetadata: {name: factory-server}", "kind: StatefulSet\nmetadata: {name: factory-server, namespace: other}", 1) + "---\n" + ingress, "selects [] in the render"},
		{render + "---\n" + strings.Replace(ingress, "metadata: {name: factory-api}", "metadata: {name: factory-api, namespace: other}", 1), "0 Services other/factory-api"},
	} {
		got := strings.Join(ingressBackends(rendered(t, c.doc)), "; ")
		if !strings.Contains(got, c.want) {
			t.Errorf("%q:\n%q, want %q", c.doc, got, c.want)
		}
	}
}

// An Ingress the environment's values make the chart render, or one it
// applies beside the chart, is followed like the chart's (review #84 r2).
func TestIngressesLead(t *testing.T) {
	runnerRender := strings.Replace(render, "port: 8080, targetPort: api", "port: 8080, targetPort: runner", 1)
	ingressIn := strings.Replace(ingress, "metadata: {name: factory-api}", "metadata: {name: factory-api, namespace: factory}", 1)
	if got := ingressesLead(rendered(t, render), rendered(t, render)); len(got) != 0 {
		t.Errorf("no Ingress: %v", got)
	}
	if got := strings.Join(ingressesLead(rendered(t, runnerRender+"---\n"+ingress), rendered(t, runnerRender)), "; "); !strings.Contains(got, "leads to port 8081") {
		t.Errorf("the values' render: %q", got)
	}
	if got := strings.Join(exposeOpens(mustObjects(t, ingressIn), rendered(t, runnerRender)), "; "); !strings.Contains(got, "leads to port 8081") {
		t.Errorf("an Ingress beside the chart: %q", got)
	}
	if got := exposeOpens(mustObjects(t, ingressIn), rendered(t, render)); len(got) != 0 {
		t.Errorf("an Ingress beside the chart to the API: %v", got)
	}
	// One that names no namespace goes wherever the kubeconfig points.
	if got := strings.Join(exposeOpens(mustObjects(t, ingress), rendered(t, render)), "; "); !strings.Contains(got, "no namespace") {
		t.Errorf("an Ingress beside the chart without a namespace: %q", got)
	}
}

// serverPod is a pod template with the server's labels whose port api is
// 8081.
const serverPod = "{metadata: {labels: {app.kubernetes.io/name: factory, app.kubernetes.io/component: server}}, spec: {containers: [{name: c, ports: [{name: api, containerPort: 8081}]}]}}"

func TestExposeOpens(t *testing.T) {
	r := rendered(t, render)
	for _, good := range []string{
		fmt.Sprintf(lan, lanPort),
		fmt.Sprintf(lan, "    - {name: api, port: 8080, targetPort: 8080}\n"),
		strings.Replace(fmt.Sprintf(lan, lanPort), "NodePort", "LoadBalancer", 1),
		"kind: Namespace\nmetadata: {name: factory}\n",
	} {
		if got := exposeOpens(mustObjects(t, good), r); len(got) != 0 {
			t.Errorf("%q: %v", good, got)
		}
	}
	for _, c := range []struct{ expose, want string }{
		{fmt.Sprintf(lan, "    - {name: api, port: 8080, targetPort: runner, nodePort: 30999}\n"), "port 8081"},
		{fmt.Sprintf(lan, "    - {name: api, port: 8080, targetPort: 8081, nodePort: 30999}\n"), "port 8081"},
		{fmt.Sprintf(lan, "    - {name: api, port: 8081, nodePort: 30999}\n"), "port 8081"},
		{fmt.Sprintf(lan, "    - {name: api, port: 8080, targetPort: 9999, nodePort: 30999}\n"), "no container port"},
		{fmt.Sprintf(lan, lanPort+"    - {name: runner, port: 8081, targetPort: runner, nodePort: 30998}\n"), "2 ports, want 1"},
		{strings.Replace(fmt.Sprintf(lan, lanPort), "component: server", "component: other", 1), "selects [] in the render"},
		{strings.Replace(fmt.Sprintf(lan, lanPort), "  type: NodePort\n", "  type: NodePort\n  externalIPs: [192.0.2.10]\n", 1), ".spec.externalIPs"},
		{"kind: Service\nmetadata: {name: s}\nspec: {ports: [{port: 8081, nodePort: 30998}]}\n", "Service /s: .spec.ports[0].nodePort"},
		{strings.Replace(fmt.Sprintf(lan, lanPort), ", namespace: factory}", "}", 1), "Service /api-on-the-lan: no namespace"},
		// review #84 r3: the pods it selects are in another namespace.
		{strings.Replace(fmt.Sprintf(lan, lanPort), "namespace: factory}", "namespace: other}", 1), "selects [] in the render"},
		// review #88 r1: a pod beside the chart with the server's labels,
		// its port api on 8081, is selected too.
		{fmt.Sprintf(lan, lanPort) + "---\nkind: Pod\nmetadata: {name: p, namespace: factory, labels: {app.kubernetes.io/name: factory, app.kubernetes.io/component: server}}\nspec: {containers: [{name: c, ports: [{name: api, containerPort: 8081}]}]}\n", "Pod factory/p"},
		{"kind: ConfigMap\nmetadata: {name: c}\n", "ConfigMap /c: no namespace"},
		// review #88 r2: the same pod template in a Job and in a CronJob
		// is selected the same; a kind not read is an error.
		{fmt.Sprintf(lan, lanPort) + "---\nkind: Job\nmetadata: {name: j, namespace: factory}\nspec: {template: " + serverPod + "}\n", "want the pods of one object"},
		{fmt.Sprintf(lan, lanPort) + "---\nkind: CronJob\nmetadata: {name: j, namespace: factory}\nspec: {schedule: '* * * * *', jobTemplate: {spec: {template: " + serverPod + "}}}\n", "want the pods of one object"},
		{fmt.Sprintf(lan, lanPort) + "---\nkind: Rollout\nmetadata: {name: r, namespace: factory}\nspec: {template: " + serverPod + "}\n", "Rollout factory/r holds containers"},
		{fmt.Sprintf(lan, lanPort) + "---\nkind: CronJob\nmetadata: {name: j, namespace: factory}\nspec: {}\n", "CronJob factory/j has no pod template"},
		{"kind: Deployment\nmetadata: {name: d}\nspec: {template: {spec: {hostNetwork: true}}}\n", "Deployment /d: .spec.template.spec.hostNetwork"},
	} {
		got := strings.Join(exposeOpens(mustObjects(t, c.expose), r), "; ")
		if !strings.Contains(got, c.want) {
			t.Errorf("%q:\n%q, want %q", c.expose, got, c.want)
		}
	}
}

// A list is its items, and a .json file is read like a .yaml one, the way
// kubectl apply -f takes them (review #88 r1).
func TestListsAndJSON(t *testing.T) {
	r := rendered(t, render)
	runnerLan := fmt.Sprintf(lan, "    - {name: api, port: 8080, targetPort: runner, nodePort: 30999}\n")
	var items []any
	for _, o := range mustObjects(t, runnerLan) {
		items = append(items, o)
	}
	for kind, doc := range map[string]map[string]any{
		"List":        {"apiVersion": "v1", "kind": "List", "items": items},
		"ServiceList": {"apiVersion": "v1", "kind": "ServiceList", "items": items},
		"nested":      {"apiVersion": "v1", "kind": "List", "items": []any{map[string]any{"kind": "List", "items": items}}},
	} {
		b, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(exposeOpens(mustObjects(t, string(b)), r), "; "); !strings.Contains(got, "port 8081") {
			t.Errorf("%s: %q, want the item's port 8081", kind, got)
		}
	}
	if _, err := objects([]byte("kind: List\nitems: [3]\n")); err == nil {
		t.Error("a list item that is no object was read")
	}
	dir := t.TempDir()
	j := `{"apiVersion": "v1", "kind": "Service", "metadata": {"name": "lan", "namespace": "factory"},
	 "spec": {"type": "NodePort", "selector": {"app.kubernetes.io/name": "factory", "app.kubernetes.io/component": "server"},
	          "ports": [{"name": "api", "port": 8080, "targetPort": "runner"}]}}`
	if err := os.WriteFile(filepath.Join(dir, "lan.json"), []byte(j), 0o600); err != nil {
		t.Fatal(err)
	}
	eo, err := readObjects([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(exposeOpens(eo, r), "; "); !strings.Contains(got, "port 8081") {
		t.Errorf("a .json manifest: %q, want its port 8081", got)
	}
}

// helm runs helm template on the chart in namespace ns with args.
func helm(t *testing.T, bin, chart, ns string, args ...string) (stdout []byte, stderr string, err error) {
	t.Helper()
	var o, e bytes.Buffer
	cmd := exec.Command(bin, append([]string{"template", "f", chart, "--namespace", ns}, args...)...)
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return o.Bytes(), e.String(), err
}

// readObjects reads every file under each path (a file or a directory)
// that kubectl apply -f reads: .yaml, .yml and .json.
func readObjects(paths []string) ([]map[string]any, error) {
	var out []map[string]any
	for _, root := range paths {
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !slices.Contains([]string{".yaml", ".yml", ".json"}, filepath.Ext(p)) {
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			o, err := objects(b)
			if err != nil {
				return fmt.Errorf("%s: %v", p, err)
			}
			out = append(out, o...)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// TestChart is checks 3 and 4(가) on a chart: FACTORY_CHART, by default the
// repository's charts/factory. FACTORY_VALUES is the environment's values
// file and FACTORY_EXPOSE the manifests it applies beside the chart (paths,
// ':' between them); both are optional and live outside the repository.
// FACTORY_NAMESPACE is the namespace it is installed in (helm install -n),
// by default factory. helm is FACTORY_HELM, by default helm on PATH. Without a chart it is
// skipped (stage 0 R2 adds it); without helm it fails under CI and is
// skipped elsewhere.
func TestChart(t *testing.T) {
	chart := os.Getenv("FACTORY_CHART")
	if chart == "" {
		if _, err := os.Stat(filepath.Join("..", "..", "charts", "factory")); err == nil {
			chart = filepath.Join("..", "..", "charts", "factory")
		}
	}
	if chart == "" {
		t.Skip("no charts/factory yet (stage 0 R2), and no FACTORY_CHART")
	}
	bin := os.Getenv("FACTORY_HELM")
	if bin == "" {
		bin = "helm"
	}
	if _, err := exec.LookPath(bin); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("no helm (%v): checks 3 and 4(가) of stage 0 need it in CI", err)
		}
		t.Skipf("no helm (%v)", err)
	}
	ns := os.Getenv("FACTORY_NAMESPACE")
	if ns == "" {
		ns = "factory"
	}
	t.Logf("chart %s, namespace %s", chart, ns)

	// The chart's defaults need an image and stage 3's values: the made-up
	// ones of charts/factory/ci give them. The environment's values are
	// rendered as they are installed, nothing set over them (review #88 r1).
	image := []string{"-f", filepath.Join("..", "..", "charts", "factory", "ci", "example-values.yaml")}
	renders := [][]string{image}
	if v := os.Getenv("FACTORY_VALUES"); v != "" {
		renders = append(renders, []string{"-f", v})
	}
	var withValues []map[string]any
	for _, args := range renders {
		out, stderr, err := helm(t, bin, chart, ns, args...)
		if err != nil {
			t.Fatalf("the render %v failed: %v\n%s", args, err, stderr)
		}
		r, err := objects(out)
		if err != nil {
			t.Fatalf("the render %v: %v", args, err)
		}
		r = place(r, ns)
		if got := renderOpens(r); len(got) != 0 {
			t.Errorf("4(가) the render %v opens a port past the cluster: %v", args, got)
		}
		if got := ingressesLead(r, r); len(got) != 0 {
			t.Errorf("4(가) the render %v: %v", args, got)
		}
		withValues = r
	}

	// 3: an Ingress without TLS does not render; a blank name is none.
	ing := slices.Concat(image, []string{"--set", "server.ingress.enabled=true", "--set", "server.ingress.host=factory.example.com"})
	for _, extra := range [][]string{nil, {"--set", "server.ingress.tlsSecretName= "}} {
		_, stderr, err := helm(t, bin, chart, ns, append(ing, extra...)...)
		if err == nil || !strings.Contains(stderr, "tlsSecretName") {
			t.Errorf("3 the Ingress without TLS %v: exit %v, stderr %q, want a failure that names tlsSecretName", extra, err, stderr)
		}
	}
	// 3, the contrast: with a certificate it renders, one Ingress that leads
	// to the server's API port, and still nothing else opens.
	out, stderr, err := helm(t, bin, chart, ns, append(ing, "--set", "server.ingress.tlsSecretName=factory-tls")...)
	if err != nil {
		t.Fatalf("3 the Ingress with TLS did not render: %v\n%s", err, stderr)
	}
	ri, err := objects(out)
	if err != nil {
		t.Fatalf("the Ingress render: %v", err)
	}
	ri = place(ri, ns)
	if got := ingressBackends(ri); len(got) != 0 {
		t.Errorf("3/4(가) the Ingress: %v", got)
	}
	if got := renderOpens(ri); len(got) != 0 {
		t.Errorf("4(가) the render with the Ingress opens a port past the cluster: %v", got)
	}

	if e := os.Getenv("FACTORY_EXPOSE"); e != "" {
		t.Logf("expose %s", e)
		eo, err := readObjects(strings.Split(e, ":"))
		if err != nil {
			t.Fatal(err)
		}
		if got := exposeOpens(eo, withValues); len(got) != 0 {
			t.Errorf("4(가) the environment's manifests: %v", got)
		}
		// The chart's own Ingress, with the manifests' pods beside it.
		if got := ingressesLead(withValues, append(slices.Clone(withValues), eo...)); len(got) != 0 {
			t.Errorf("4(가) the render with the environment's manifests: %v", got)
		}
	}
}
