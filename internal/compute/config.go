// Package compute is the only package that imports a Kubernetes client
// (internal/archtest). Of this module it imports internal/domain only: not
// store, api, control or gateway. cmd/factoryd wires it into the control loop
// (stage 3, S4).
//
// It holds no state of its own. The database says which pod runs are live;
// the cluster is made to follow. Nothing here decides that a pod should start
// or stop. This file and build.go, judge.go are the pure part: what the
// objects look like, and which of them a listing says to delete or to end.
package compute

import (
	"errors"
	"net/url"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/popododo0720/factory/internal/domain"
)

// Config is the "cluster" object of factoryd's --config file, with the image
// and adapter command of each harness. Without a "cluster" object there is
// no Config: pods are started by hand (`factoryd pod-run`), as in stage 2.
// No field has a default in the code: the chart fills them in, the
// environment's values give the ones that differ per cluster.
type Config struct {
	Namespace    string // of the agent pods; the chart makes it
	RuntimeClass string // on every pod the server makes
	RunnerImage  string // carries /factory-runner and a cp
	RunnerURL    string // ws:// or wss://: the server's runner port as an agent pod reaches it
	Workspace    Workspace
	Harnesses    map[domain.HarnessName]Harness
}

// Workspace is the claim each agent gets once and keeps across pod runs.
type Workspace struct {
	Size         string // a Kubernetes quantity, e.g. "20Gi"
	StorageClass string // "" = the cluster default. All the server knows of storage: another kind (Ceph, a NAS) is this value and nothing in the code
}

// Harness is the part of a harness registration that a pod needs.
type Harness struct {
	Image   string
	Adapter []string // the command that speaks the adapter protocol
}

// Validate says what is wrong with the first bad field, by its config key;
// never a value from the file. A bad file stops the server at start.
func (c Config) Validate() error {
	if errs := validation.IsDNS1123Label(c.Namespace); len(errs) > 0 {
		return errors.New("cluster.namespace: want a namespace name")
	}
	if errs := validation.IsDNS1123Subdomain(c.RuntimeClass); len(errs) > 0 {
		return errors.New("cluster.runtimeClass: want a RuntimeClass name")
	}
	if !image(c.RunnerImage) {
		return errors.New("cluster.runnerImage: want an image")
	}
	u, err := url.Parse(c.RunnerURL)
	if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("cluster.runnerURL: want ws://HOST[:PORT][/PATH] or wss://…")
	}
	q, err := resource.ParseQuantity(c.Workspace.Size)
	if err != nil || q.Sign() <= 0 {
		return errors.New(`cluster.workspace.size: want a size such as "10Gi"`)
	}
	if c.Workspace.StorageClass != "" {
		if errs := validation.IsDNS1123Subdomain(c.Workspace.StorageClass); len(errs) > 0 {
			return errors.New(`cluster.workspace.storageClass: want a StorageClass name, or "" for the cluster's default`)
		}
	}
	if len(c.Harnesses) == 0 {
		return errors.New("harnesses: want at least one")
	}
	for name, h := range c.Harnesses {
		if name == "" {
			return errors.New("harnesses: a harness without a name")
		}
		if !image(h.Image) {
			return errors.New("harnesses: a harness's image: want an image")
		}
		if len(h.Adapter) == 0 || h.Adapter[0] == "" || strings.ContainsRune(strings.Join(h.Adapter, ""), 0) {
			return errors.New("harnesses: a harness's adapter: want a command, a list of strings without NUL, the first not empty")
		}
	}
	return nil
}

// image: not empty, and nothing a reference never holds (space, control
// characters). The registry is the judge of the rest.
func image(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	return true
}
