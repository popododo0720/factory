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
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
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
type ResourcePair struct {
	CPU    string
	Memory string
}

func (r ResourcePair) zero() bool { return r.CPU == "" && r.Memory == "" }

type PodResources struct {
	Requests         ResourcePair
	Limits           ResourcePair
	RuntimeOverhead  ResourcePair
	NodeReserve      ResourcePair
	AlwaysOnHeadroom ResourcePair
}

func (p PodResources) Zero() bool {
	return p.Requests.zero() && p.Limits.zero() && p.RuntimeOverhead.zero() && p.NodeReserve.zero() && p.AlwaysOnHeadroom.zero()
}

type PriorityClasses struct {
	AlwaysOn string
	OnDemand string
}

type Config struct {
	Namespace       string // of the agent pods; the chart makes it
	RuntimeClass    string // on every pod the server makes
	RunnerImage     string // carries /factory-runner and a cp
	RunnerURL       string // ws:// or wss://: the server's runner port as an agent pod reaches it
	Workspace       Workspace
	Resources       PodResources
	PriorityClasses PriorityClasses
	Harnesses       map[domain.HarnessName]Harness
}

// Workspace is the claim each agent gets once and keeps across pod runs.
type Workspace struct {
	Size         string // a Kubernetes quantity, e.g. "20Gi": 0 < size <= 4Ei (maxSize), at most maxSizeLen characters, exponent within ±maxSizeExponent
	StorageClass string // "" = the cluster default. All the server knows of storage: another kind (Ceph, a NAS) is this value and nothing in the code
}

// Harness is the part of a harness registration that a pod needs.
type Harness struct {
	Image   string
	Adapter []string // the command that speaks the adapter protocol
	Keeper  []string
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
	if !runnerURL(c.RunnerURL) {
		return errors.New("cluster.runnerURL: want ws://HOST[:PORT][/PATH] or wss://…")
	}
	if _, err := size(c.Workspace.Size); err != nil {
		return err
	}
	if c.Workspace.StorageClass != "" {
		if errs := validation.IsDNS1123Subdomain(c.Workspace.StorageClass); len(errs) > 0 {
			return errors.New(`cluster.workspace.storageClass: want a StorageClass name, or "" for the cluster's default`)
		}
	}
	if len(c.Harnesses) == 0 {
		return errors.New("harnesses: want at least one")
	}
	if _, _, err := c.Resources.podResourceSpecs(); err != nil {
		return err
	}
	if c.PriorityClasses.AlwaysOn != "" {
		if errs := validation.IsDNS1123Subdomain(c.PriorityClasses.AlwaysOn); len(errs) > 0 {
			return errors.New("cluster.priorityClasses.alwaysOn: want a PriorityClass name")
		}
	}
	if c.PriorityClasses.OnDemand != "" {
		if errs := validation.IsDNS1123Subdomain(c.PriorityClasses.OnDemand); len(errs) > 0 {
			return errors.New("cluster.priorityClasses.onDemand: want a PriorityClass name")
		}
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
		if len(h.Keeper) > 0 && (h.Keeper[0] == "" || strings.ContainsRune(strings.Join(h.Keeper, ""), 0)) {
			return errors.New("harnesses: a harness's keeper: want a command, a list of strings without NUL, the first not empty")
		}
	}
	return nil
}

// runnerURL: ws or wss, a host, a port from 1 to 65535 if one is given, no
// user, query (not even an empty "?") or fragment (not even an empty "#",
// review #97 r1). An IPv6 host is an
// address in brackets: unbracketed, "2001:db8::1" splits into a host and a
// port (review #94 r2).
func runnerURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(s, "#") {
		return false
	}
	if h := u.Hostname(); strings.Contains(h, ":") {
		// netip takes a zone too: [fe80::1%25eth0] (review #94 r3). url.Parse
		// already refuses an IPv4 address in brackets.
		if _, err := netip.ParseAddr(h); err != nil || !strings.HasPrefix(u.Host, "[") {
			return false
		}
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		return err == nil && n >= 1 && n <= 65535
	}
	return !strings.HasSuffix(u.Host, ":") // "h:" names no port
}

// The bounds size checks before the parser, which does not read past them as
// written or does not end soon: it keeps only the low 32 bits of an exponent
// (1e4294967297 is read as 10, 1e2147483648 as 1e-2147483648, which never
// ends rounding) and takes seconds to read a number of a million digits.
// Writing the quantity back (the claim Start sends) grows with the exponent
// times the digits: 1.99…9e100000 (50 digits) takes seconds, at 1000 under a
// millisecond (TestTheLargestSizesAreWrittenSoon). The chart's values-check
// holds the same bounds; both judge
// internal/deploycheck/testdata/workspace-sizes.txt.
const (
	maxSizeLen      = 64   // bytes of the whole size
	maxSizeExponent = 1000 // of an exponent suffix, either sign (1e1000, 1e-1000)
)

// size is the workspace size, a quantity above zero: Validate and BuildClaim
// read it the same way.
func size(s string) (resource.Quantity, error) {
	if len(s) > maxSizeLen {
		return resource.Quantity{}, fmt.Errorf("cluster.workspace.size: at most %d characters", maxSizeLen)
	}
	if !exponentInRange(s) {
		return resource.Quantity{}, fmt.Errorf("cluster.workspace.size: an exponent between -%d and %d", maxSizeExponent, maxSizeExponent)
	}
	q, err := resource.ParseQuantity(s)
	if err != nil || q.Sign() <= 0 {
		return resource.Quantity{}, errors.New(`cluster.workspace.size: want a size above zero such as "20Gi"`)
	}
	if q.Cmp(maxSize) > 0 {
		return resource.Quantity{}, errors.New("cluster.workspace.size: at most 4Ei (2^62 bytes)")
	}
	return q, nil
}

// maxSize is the largest workspace size, 4Ei (2^62 bytes): below both places
// where a quantity stops being what was written. The parser reads a binary
// size (Ki…Ei) past 2^63-1 bytes as 2^63-1 (8Ei and 100Ei alike), so the
// limit sits below that cap and every capped size is refused; and a decimal
// size from 10^21 bytes on is written back wrong (1000E as "1"), far above.
// A power of two keeps the chart's check exact: per binary suffix the limit
// is a whole number (4Ei, 4096Pi, …, 4503599627370496Ki).
var maxSize = *resource.NewQuantity(1<<62, resource.BinarySI)

// exponentInRange: s has no exponent suffix (e or E, a sign or none, digits,
// at the end: a number has no letters, so that is the suffix), or one of at
// most maxSizeExponent, leading zeros aside. Anything else after an e is the
// parser's to refuse.
func exponentInRange(s string) bool {
	i := strings.LastIndexAny(s, "eE")
	if i < 0 {
		return true
	}
	e := s[i+1:]
	if e != "" && (e[0] == '+' || e[0] == '-') {
		e = e[1:]
	}
	if e == "" || strings.Trim(e, "0123456789") != "" {
		return true
	}
	n, err := strconv.ParseUint(strings.TrimLeft(e, "0"), 10, 32)
	return e == strings.Repeat("0", len(e)) || err == nil && n <= maxSizeExponent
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

func parseQty(key, s string, allowZero bool) (resource.Quantity, error) {
	if len(s) > maxSizeLen {
		return resource.Quantity{}, fmt.Errorf("%s: at most %d characters", key, maxSizeLen)
	}
	if !exponentInRange(s) {
		return resource.Quantity{}, fmt.Errorf("%s: an exponent between -%d and %d", key, maxSizeExponent, maxSizeExponent)
	}
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return resource.Quantity{}, fmt.Errorf("%s: want a Kubernetes quantity", key)
	}
	if allowZero {
		if q.Sign() < 0 {
			return resource.Quantity{}, fmt.Errorf("%s: must not be negative", key)
		}
	} else if q.Sign() <= 0 {
		return resource.Quantity{}, fmt.Errorf("%s: must be above zero", key)
	}
	if q.Cmp(maxSize) > 0 {
		return resource.Quantity{}, fmt.Errorf("%s: at most 4Ei (2^62)", key)
	}
	return q, nil
}

func parsePair(prefix string, p ResourcePair, allowZero bool) (cpu, mem resource.Quantity, err error) {
	if allowZero && p.zero() {
		return resource.Quantity{}, resource.Quantity{}, nil
	}
	if cpu, err = parseQty(prefix+".cpu", p.CPU, allowZero); err != nil {
		return resource.Quantity{}, resource.Quantity{}, err
	}
	if mem, err = parseQty(prefix+".memory", p.Memory, allowZero); err != nil {
		return resource.Quantity{}, resource.Quantity{}, err
	}
	return cpu, mem, nil
}

func (p PodResources) podResourceSpecs() (req, lim map[string]resource.Quantity, err error) {
	if p.Zero() {
		return nil, nil, nil
	}
	reqCPU, reqMem, err := parsePair("cluster.resources.requests", p.Requests, false)
	if err != nil {
		return nil, nil, err
	}
	limCPU, limMem, err := parsePair("cluster.resources.limits", p.Limits, false)
	if err != nil {
		return nil, nil, err
	}
	if limCPU.Cmp(reqCPU) < 0 {
		return nil, nil, errors.New("cluster.resources.limits.cpu: must be at least requests.cpu")
	}
	if limMem.Cmp(reqMem) < 0 {
		return nil, nil, errors.New("cluster.resources.limits.memory: must be at least requests.memory")
	}
	if _, _, err := parsePair("cluster.resources.runtimeOverhead", p.RuntimeOverhead, true); err != nil {
		return nil, nil, err
	}
	if _, _, err := parsePair("cluster.resources.nodeReserve", p.NodeReserve, true); err != nil {
		return nil, nil, err
	}
	if _, _, err := parsePair("cluster.resources.alwaysOnHeadroom", p.AlwaysOnHeadroom, true); err != nil {
		return nil, nil, err
	}
	return map[string]resource.Quantity{"cpu": reqCPU, "memory": reqMem},
		map[string]resource.Quantity{"cpu": limCPU, "memory": limMem}, nil
}

func (p PodResources) podCost() (cost, reserve, headroom domain.Resources, err error) {
	reqCPU, reqMem, err := parsePair("cluster.resources.requests", p.Requests, false)
	if err != nil {
		return domain.Resources{}, domain.Resources{}, domain.Resources{}, err
	}
	ohCPU, ohMem, err := parsePair("cluster.resources.runtimeOverhead", p.RuntimeOverhead, true)
	if err != nil {
		return domain.Resources{}, domain.Resources{}, domain.Resources{}, err
	}
	resCPU, resMem, err := parsePair("cluster.resources.nodeReserve", p.NodeReserve, true)
	if err != nil {
		return domain.Resources{}, domain.Resources{}, domain.Resources{}, err
	}
	hdCPU, hdMem, err := parsePair("cluster.resources.alwaysOnHeadroom", p.AlwaysOnHeadroom, true)
	if err != nil {
		return domain.Resources{}, domain.Resources{}, domain.Resources{}, err
	}
	req := domain.Resources{CPUMilli: reqCPU.MilliValue(), MemoryBytes: reqMem.Value()}
	oh := domain.Resources{CPUMilli: ohCPU.MilliValue(), MemoryBytes: ohMem.Value()}
	cost = req.Add(oh)
	reserve = domain.Resources{CPUMilli: resCPU.MilliValue(), MemoryBytes: resMem.Value()}
	headroom = domain.Resources{CPUMilli: hdCPU.MilliValue(), MemoryBytes: hdMem.Value()}
	return cost, reserve, headroom, nil
}
