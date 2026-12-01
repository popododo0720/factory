// Package deploycheck checks the files that put factory on a cluster
// (charts/factory, clusters/factory/flux) the way stage 0's CI checks say:
// checks 3 and 4(가) of Shared 2026-12-01-stage0-omni verify.md. It reads
// YAML, so it is tests only (rationale 4-9: the YAML parser stays out of
// every binary). The rules are proved on small manifests here and run on the
// real chart by TestChart, through helm.
package deploycheck

import (
	"bytes"
	"encoding/json"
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

// apiPort is the server container's API port: the only one a Service that
// reaches past the cluster may lead to.
const apiPort = 8080

// lanService is the one Service of the cluster that is not ClusterIP: the
// API on a NodePort for the home network (release.yaml).
const lanService = "factory-api-lan"

// objects reads a stream of YAML documents, as helm template and the flux
// files are, and drops the empty ones (a document of comments only).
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
		if o != nil {
			out = append(out, o)
		}
	}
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
	return fmt.Sprintf("%s %s/%s", str(o, "kind"), str(o, "metadata", "namespace"), str(o, "metadata", "name"))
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
// the cluster.
func renderOpens(render []map[string]any) []string {
	var out []string
	for _, o := range render {
		for _, p := range opens(o, "") {
			out = append(out, name(o)+": "+p)
		}
	}
	return out
}

// ingressBackends: checks 3 and 4(가). The render has one Ingress and every
// backend of it is the Service factory-api.
func ingressBackends(render []map[string]any) []string {
	var out []string
	n := 0
	for _, o := range render {
		if str(o, "kind") != "Ingress" {
			continue
		}
		n++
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
			if s := str(b, "service", "name"); s != "factory-api" {
				out = append(out, fmt.Sprintf("%s: a backend is %q, not factory-api", name(o), s))
			}
		}
	}
	if n != 1 {
		out = append(out, fmt.Sprintf("%d Ingress objects, want 1", n))
	}
	return out
}

// podTemplates are the pod specs of the render with their labels, by object.
func podTemplates(render []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, o := range render {
		switch str(o, "kind") {
		case "StatefulSet", "Deployment", "DaemonSet", "ReplicaSet", "Job":
			out[name(o)], _ = at(o, "spec", "template").(map[string]any)
		case "Pod":
			out[name(o)] = o
		}
	}
	return out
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

// fluxOpens: check 4(가), the files Flux applies. The one Service that is
// not ClusterIP is factory-api-lan, a NodePort with one port, and that port
// leads to the server container's API port in the chart's render (by what
// it points at, not by its name: a port named api that leads to 8081 is
// caught). Nothing else opens a port past the cluster.
func fluxOpens(flux, render []map[string]any) []string {
	var out []string
	pods := podTemplates(render)
	lan := 0
	for _, o := range flux {
		found := opens(o, "")
		if str(o, "kind") != "Service" || str(o, "metadata", "name") != lanService {
			for _, p := range found {
				out = append(out, name(o)+": "+p)
			}
			continue
		}
		lan++
		ports := list(o, "spec", "ports")
		want := []string{".spec.ports[0].nodePort", ".spec.type=NodePort"}
		if !slices.Equal(found, want) || len(ports) != 1 {
			out = append(out, fmt.Sprintf("%s: opens %v with %d ports, want %v and one port", name(o), found, len(ports), want))
			continue
		}
		sel, _ := at(o, "spec", "selector").(map[string]any)
		var to []string
		for n, pod := range pods {
			labels, _ := at(pod, "metadata", "labels").(map[string]any)
			if !selects(sel, labels) {
				continue
			}
			to = append(to, n)
			port, _ := ports[0].(map[string]any)
			if got, err := targetPort(pod, port); err != nil || got != apiPort {
				out = append(out, fmt.Sprintf("%s: leads to %s port %d (%v), want %d", name(o), n, got, err, apiPort))
			}
		}
		if len(to) != 1 {
			out = append(out, fmt.Sprintf("%s: selects %v in the chart's render, want the server's pods only", name(o), to))
		}
	}
	if lan != 1 {
		out = append(out, fmt.Sprintf("%d Services %s, want 1", lan, lanService))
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

// lan is release.yaml's Service; %s is its port.
const lan = `
apiVersion: v1
kind: Service
metadata: {name: factory-api-lan, namespace: factory}
spec:
  type: NodePort
  selector: {app.kubernetes.io/name: factory, app.kubernetes.io/component: server}
  ports:
%s`

const lanPort = "    - {name: api, port: 8080, targetPort: api, nodePort: 30080}\n"

func TestRenderOpens(t *testing.T) {
	if got := renderOpens(mustObjects(t, render)); len(got) != 0 {
		t.Errorf("the chart's shape: %v", got)
	}
	for bad, want := range map[string]string{
		"kind: Service\nmetadata: {name: s}\nspec: {type: NodePort}\n":                                          "spec.type=NodePort",
		"kind: Service\nmetadata: {name: s}\nspec: {type: LoadBalancer}\n":                                      "spec.type=LoadBalancer",
		"kind: Service\nmetadata: {name: s}\nspec: {type: \"Node\\u0050ort\"}\n":                                "spec.type=NodePort",
		"kind: Service\nmetadata: {name: s}\nspec: {ports: [{port: 1, nodePort: 30001}]}\n":                     "spec.ports[0].nodePort",
		"kind: Service\nmetadata: {name: s}\nspec: {externalIPs: [192.168.200.230]}\n":                          "spec.externalIPs",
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
	if got := ingressBackends(mustObjects(t, render+"---\n"+ingress)); len(got) != 0 {
		t.Errorf("the chart's shape: %v", got)
	}
	for _, c := range []struct{ doc, want string }{
		{render, "0 Ingress objects"},
		{render + "---\n" + ingress + "---\n" + ingress, "2 Ingress objects"},
		{strings.Replace(ingress, "name: factory-api, port", "name: factory-runner, port", 1), `"factory-runner", not factory-api`},
		{ingress + "  defaultBackend: {service: {name: factory-runner}}\n", `"factory-runner", not factory-api`},
		{"kind: Ingress\nmetadata: {name: i}\nspec: {}\n", "no backend"},
	} {
		got := strings.Join(ingressBackends(mustObjects(t, c.doc)), "; ")
		if !strings.Contains(got, c.want) {
			t.Errorf("%q: %q, want %q", c.doc, got, c.want)
		}
	}
}

func TestFluxOpens(t *testing.T) {
	r := mustObjects(t, render)
	if got := fluxOpens(mustObjects(t, fmt.Sprintf(lan, lanPort)), r); len(got) != 0 {
		t.Errorf("release.yaml's shape: %v", got)
	}
	for _, c := range []struct{ flux, want string }{
		{"kind: Namespace\nmetadata: {name: factory}\n", "0 Services factory-api-lan"},
		{fmt.Sprintf(lan, "    - {name: api, port: 8080, targetPort: runner, nodePort: 30080}\n"), "port 8081"},
		{fmt.Sprintf(lan, "    - {name: api, port: 8080, targetPort: 8081, nodePort: 30080}\n"), "port 8081"},
		{fmt.Sprintf(lan, "    - {name: api, port: 8081, nodePort: 30080}\n"), "port 8081"},
		{fmt.Sprintf(lan, "    - {name: api, port: 8080, targetPort: 9999, nodePort: 30080}\n"), "no container port"},
		{fmt.Sprintf(lan, lanPort+"    - {name: runner, port: 8081, targetPort: runner, nodePort: 30081}\n"), "want [.spec.ports[0].nodePort .spec.type=NodePort] and one port"},
		{strings.Replace(fmt.Sprintf(lan, lanPort), "NodePort", "LoadBalancer", 1), "spec.type=LoadBalancer"},
		{strings.Replace(fmt.Sprintf(lan, lanPort), "component: server", "component: other", 1), "selects [] in the chart's render"},
		{fmt.Sprintf(lan, lanPort) + "---\n" + strings.Replace(fmt.Sprintf(lan, lanPort), "factory-api-lan", "more", 1), "Service factory/more: .spec.ports[0].nodePort"},
		{fmt.Sprintf(lan, lanPort) + "---\nkind: Deployment\nmetadata: {name: d}\nspec: {template: {spec: {hostNetwork: true}}}\n", "Deployment /d: .spec.template.spec.hostNetwork"},
	} {
		got := strings.Join(fluxOpens(mustObjects(t, c.flux), r), "; ")
		if !strings.Contains(got, c.want) {
			t.Errorf("%q:\n%q, want %q", c.flux, got, c.want)
		}
	}
}

// helm runs helm template on the chart with --set server.image=x and args.
func helm(t *testing.T, bin, chart string, args ...string) (stdout []byte, stderr string, err error) {
	t.Helper()
	var o, e bytes.Buffer
	cmd := exec.Command(bin, append([]string{"template", "f", chart, "--set", "server.image=x"}, args...)...)
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return o.Bytes(), e.String(), err
}

// repoDir is a directory of this repository, or "" if it is not there.
func repoDir(t *testing.T, rel string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", rel))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

// TestChart is checks 3 and 4(가) on a chart and, if there is one, the flux
// tree: FACTORY_CHART and FACTORY_FLUX, by default the repository's
// charts/factory and clusters/factory/flux. helm is FACTORY_HELM, by
// default helm on PATH. Without a chart it is skipped (stage 0 R2 adds it);
// without helm it fails under CI and is skipped elsewhere.
func TestChart(t *testing.T) {
	chart := os.Getenv("FACTORY_CHART")
	if chart == "" {
		chart = repoDir(t, "charts/factory")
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
	t.Logf("chart %s", chart)

	// 4(가): the default render opens nothing.
	out, stderr, err := helm(t, bin, chart)
	if err != nil {
		t.Fatalf("the default render failed: %v\n%s", err, stderr)
	}
	r, err := objects(out)
	if err != nil {
		t.Fatalf("the default render: %v", err)
	}
	if got := renderOpens(r); len(got) != 0 {
		t.Errorf("4(가) the render opens a port past the cluster: %v", got)
	}

	// 3: an Ingress without TLS does not render; a blank name is none.
	ing := []string{"--set", "server.ingress.enabled=true", "--set", "server.ingress.host=factory.example.com"}
	for _, extra := range [][]string{nil, {"--set", "server.ingress.tlsSecretName= "}} {
		_, stderr, err := helm(t, bin, chart, append(ing, extra...)...)
		if err == nil || !strings.Contains(stderr, "tlsSecretName") {
			t.Errorf("3 the Ingress without TLS %v: exit %v, stderr %q, want a failure that names tlsSecretName", extra, err, stderr)
		}
	}
	// 3, the contrast: with a certificate it renders, one Ingress to
	// factory-api, and still nothing else opens.
	out, stderr, err = helm(t, bin, chart, append(ing, "--set", "server.ingress.tlsSecretName=factory-tls")...)
	if err != nil {
		t.Fatalf("3 the Ingress with TLS did not render: %v\n%s", err, stderr)
	}
	ri, err := objects(out)
	if err != nil {
		t.Fatalf("the Ingress render: %v", err)
	}
	if got := ingressBackends(ri); len(got) != 0 {
		t.Errorf("3/4(가) the Ingress: %v", got)
	}
	if got := renderOpens(ri); len(got) != 0 {
		t.Errorf("4(가) the render with the Ingress opens a port past the cluster: %v", got)
	}

	flux := os.Getenv("FACTORY_FLUX")
	if flux == "" {
		flux = repoDir(t, "clusters/factory/flux")
	}
	if flux == "" {
		t.Log("no clusters/factory/flux yet (stage 0 R3, R4), and no FACTORY_FLUX: its part of 4(가) not checked")
		return
	}
	t.Logf("flux %s", flux)
	var fo []map[string]any
	err = filepath.WalkDir(flux, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || (!strings.HasSuffix(p, ".yaml") && !strings.HasSuffix(p, ".yml")) {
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
		fo = append(fo, o...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The render that counts is the one with the HelmRelease's values.
	var values []string
	for _, o := range fo {
		if str(o, "kind") == "HelmRelease" {
			b, err := json.Marshal(at(o, "spec", "values"))
			if err != nil {
				t.Fatalf("%s values: %v", name(o), err)
			}
			f := filepath.Join(t.TempDir(), "values.json")
			if err := os.WriteFile(f, b, 0o600); err != nil {
				t.Fatal(err)
			}
			values = append(values, f)
		}
	}
	if len(values) != 1 {
		t.Fatalf("%d HelmReleases under %s, want 1", len(values), flux)
	}
	out, stderr, err = helm(t, bin, chart, "-f", values[0])
	if err != nil {
		t.Fatalf("the render with the HelmRelease's values failed: %v\n%s", err, stderr)
	}
	rr, err := objects(out)
	if err != nil {
		t.Fatalf("the render with the HelmRelease's values: %v", err)
	}
	if got := renderOpens(rr); len(got) != 0 {
		t.Errorf("4(가) the render with the HelmRelease's values opens a port past the cluster: %v", got)
	}
	if got := fluxOpens(fo, rr); len(got) != 0 {
		t.Errorf("4(가) the flux files: %v", got)
	}
}
