package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/popododo0720/factory/internal/api"
	"github.com/popododo0720/factory/internal/compute"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/jsonin"
)

// The --config file of `factoryd serve`: the part of the chart values the
// server reads, rendered by the chart with toJson, so no YAML here.
//
//	{
//	  "harnesses": {"NAME": {"image": "…", "adapter": ["…"]}},
//	  "limits": {"maxRunningPods": 6, "maxAlwaysOnPods": 3,
//	             "maxDepth": 3, "maxChildren": 8, "sleepAfterIdle": "10m"},
//	  "cluster": {"namespace": "…", "runtimeClass": "…", "runnerImage": "…",
//	              "runnerURL": "ws://…", "workspace": {"size": "10Gi", "storageClass": ""}}
//	}
//
// "cluster" is optional and is the one switch: with it the server makes the
// agent pods (stage 3), and every harness needs its image and adapter
// command; without it pods are started by hand (`factoryd pod-run`) and only
// the harness names count, as before.
//
// Read strictly (jsonin): keys spelled exactly, each once, at every depth;
// every key shown is required (cluster aside) and any other key is refused,
// so a typo stops the start instead of leaving a limit at 0. The errors name
// the key, never a value from the file.

var (
	limitKeys        = []string{"maxRunningPods", "maxAlwaysOnPods", "maxDepth", "maxChildren", "sleepAfterIdle"}
	clusterKeys      = []string{"namespace", "runtimeClass", "runnerImage", "runnerURL", "workspace"}
	clusterOptKeys   = []string{"namespace", "runtimeClass", "runnerImage", "runnerURL", "workspace", "resources", "priorityClasses"}
	workspaceKeys    = []string{"size", "storageClass"}
	resourcePairKeys = []string{"cpu", "memory"}
	resourcesKeys    = []string{"requests", "limits", "runtimeOverhead", "nodeReserve", "alwaysOnHeadroom"}
	priorityKeys     = []string{"alwaysOn", "onDemand"}
	harnessKeys      = []string{"image", "adapter"}
	harnessOptKeys   = []string{"image", "adapter", "keeper"}
)

// loadConfig reads the --config file into the creation rules and, when the
// file has "cluster", the cluster settings (nil otherwise).
func loadConfig(path string) (api.Rules, *compute.Config, error) {
	r, top, err := loadRules(path)
	if err != nil {
		return api.Rules{}, nil, err
	}
	if _, ok := top["cluster"]; !ok {
		return r, nil, nil
	}
	c, err := loadCluster(top)
	if err != nil {
		return api.Rules{}, nil, err
	}
	return r, c, nil
}

// loadRules reads the creation rules; top is the whole file.
func loadRules(path string) (r api.Rules, top map[string]json.RawMessage, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return api.Rules{}, nil, errors.New("cannot read the file")
	}
	top, err = jsonin.Object(b)
	if err != nil {
		return api.Rules{}, nil, fmt.Errorf("want one JSON object: %v", err)
	}
	want := []string{"harnesses", "limits"}
	if _, ok := top["cluster"]; ok {
		want = append(want, "cluster")
	}
	if err := onlyKeys(top, "", want...); err != nil {
		return api.Rules{}, nil, err
	}
	hs, err := jsonin.Object(top["harnesses"])
	if err != nil || len(hs) == 0 {
		return api.Rules{}, nil, errors.New("harnesses: want an object with at least one harness")
	}
	r = api.Rules{Harnesses: map[domain.HarnessName]bool{}}
	for name := range hs {
		if name == "" {
			return api.Rules{}, nil, errors.New("harnesses: a harness without a name")
		}
		r.Harnesses[domain.HarnessName(name)] = true
	}
	lim, err := jsonin.Object(top["limits"])
	if err != nil {
		return api.Rules{}, nil, errors.New("limits: want an object")
	}
	if err := onlyKeys(lim, "limits.", limitKeys...); err != nil {
		return api.Rules{}, nil, err
	}
	ints := map[string]int{}
	for _, k := range limitKeys[:4] {
		if ints[k], err = wholeNumber(lim[k]); err != nil {
			return api.Rules{}, nil, fmt.Errorf("limits.%s: want a whole number", k)
		}
	}
	var idle string
	if json.Unmarshal(lim["sleepAfterIdle"], &idle) != nil || lim["sleepAfterIdle"][0] != '"' {
		return api.Rules{}, nil, errors.New(`limits.sleepAfterIdle: want a duration such as "10m"`)
	}
	d, err := time.ParseDuration(idle)
	if err != nil {
		return api.Rules{}, nil, errors.New(`limits.sleepAfterIdle: want a duration such as "10m"`)
	}
	r.Limits = domain.Limits{MaxRunningPods: ints["maxRunningPods"], MaxAlwaysOnPods: ints["maxAlwaysOnPods"],
		MaxDepth: ints["maxDepth"], MaxChildren: ints["maxChildren"], SleepAfterIdle: d}
	if err := r.Limits.Validate(); err != nil {
		return api.Rules{}, nil, err
	}
	return r, top, nil
}

// loadCluster reads "cluster" and each harness's image and adapter into a
// checked compute.Config. A harness is named in no error: its name is from
// the file.
func loadCluster(top map[string]json.RawMessage) (*compute.Config, error) {
	cl, err := jsonin.Object(top["cluster"])
	if err != nil {
		return nil, errors.New("cluster: want an object")
	}
	if err := onlyKeysOpt(cl, "cluster.", clusterKeys, clusterOptKeys); err != nil {
		return nil, err
	}
	ws, err := jsonin.Object(cl["workspace"])
	if err != nil {
		return nil, errors.New("cluster.workspace: want an object")
	}
	if err := onlyKeys(ws, "cluster.workspace.", workspaceKeys...); err != nil {
		return nil, err
	}
	c := compute.Config{Harnesses: map[domain.HarnessName]compute.Harness{}}
	for _, f := range []struct {
		key string
		raw json.RawMessage
		to  *string
	}{
		{"cluster.namespace", cl["namespace"], &c.Namespace},
		{"cluster.runtimeClass", cl["runtimeClass"], &c.RuntimeClass},
		{"cluster.runnerImage", cl["runnerImage"], &c.RunnerImage},
		{"cluster.runnerURL", cl["runnerURL"], &c.RunnerURL},
		{"cluster.workspace.size", ws["size"], &c.Workspace.Size},
		{"cluster.workspace.storageClass", ws["storageClass"], &c.Workspace.StorageClass},
	} {
		if *f.to, err = text(f.raw); err != nil {
			return nil, fmt.Errorf("%s: want a string", f.key)
		}
	}
	if rawRes, ok := cl["resources"]; ok {
		res, err := loadPodResources(rawRes)
		if err != nil {
			return nil, err
		}
		c.Resources = res
	}
	if rawPC, ok := cl["priorityClasses"]; ok {
		pc, err := jsonin.Object(rawPC)
		if err != nil {
			return nil, errors.New("cluster.priorityClasses: want an object")
		}
		if err := onlyKeys(pc, "cluster.priorityClasses.", priorityKeys...); err != nil {
			return nil, err
		}
		if c.PriorityClasses.AlwaysOn, err = text(pc["alwaysOn"]); err != nil {
			return nil, errors.New("cluster.priorityClasses.alwaysOn: want a string")
		}
		if c.PriorityClasses.OnDemand, err = text(pc["onDemand"]); err != nil {
			return nil, errors.New("cluster.priorityClasses.onDemand: want a string")
		}
	}
	hs, _ := jsonin.Object(top["harnesses"]) // loadRules read it
	for name, raw := range hs {
		h, err := jsonin.Object(raw)
		if err != nil {
			return nil, errors.New("harnesses: a harness: want an object, as cluster is set")
		}
		if err := onlyKeysOpt(h, "harnesses.<a harness>.", harnessKeys, harnessOptKeys); err != nil {
			return nil, err
		}
		var v compute.Harness
		if v.Image, err = text(h["image"]); err != nil {
			return nil, errors.New("harnesses.<a harness>.image: want a string")
		}
		if v.Adapter, err = textList(h["adapter"], "harnesses.<a harness>.adapter: want a list of strings"); err != nil {
			return nil, err
		}
		if rawKeeper, ok := h["keeper"]; ok {
			if v.Keeper, err = textList(rawKeeper, "harnesses.<a harness>.keeper: want a list of strings"); err != nil {
				return nil, err
			}
			if len(v.Keeper) == 0 {
				return nil, errors.New("harnesses.<a harness>.keeper: want a non-empty list of strings")
			}
		}
		c.Harnesses[domain.HarnessName(name)] = v
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func textList(raw json.RawMessage, errMsg string) ([]string, error) {
	var items []json.RawMessage
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &items) != nil {
		return nil, errors.New(errMsg)
	}
	out := make([]string, 0, len(items))
	for _, a := range items {
		s, err := text(a)
		if err != nil {
			return nil, errors.New(errMsg)
		}
		out = append(out, s)
	}
	return out, nil
}

// text reads a JSON string, and nothing else (not null, not a number).
func text(raw json.RawMessage) (string, error) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", errors.New("not a string")
	}
	return s, nil
}

func loadPodResources(raw json.RawMessage) (compute.PodResources, error) {
	m, err := jsonin.Object(raw)
	if err != nil {
		return compute.PodResources{}, errors.New("cluster.resources: want an object")
	}
	if err := onlyKeys(m, "cluster.resources.", resourcesKeys...); err != nil {
		return compute.PodResources{}, err
	}
	var out compute.PodResources
	for _, f := range []struct {
		key string
		raw json.RawMessage
		to  *compute.ResourcePair
	}{
		{"requests", m["requests"], &out.Requests},
		{"limits", m["limits"], &out.Limits},
		{"runtimeOverhead", m["runtimeOverhead"], &out.RuntimeOverhead},
		{"nodeReserve", m["nodeReserve"], &out.NodeReserve},
		{"alwaysOnHeadroom", m["alwaysOnHeadroom"], &out.AlwaysOnHeadroom},
	} {
		p, err := jsonin.Object(f.raw)
		if err != nil {
			return compute.PodResources{}, fmt.Errorf("cluster.resources.%s: want an object", f.key)
		}
		if err := onlyKeys(p, "cluster.resources."+f.key+".", resourcePairKeys...); err != nil {
			return compute.PodResources{}, err
		}
		if f.to.CPU, err = text(p["cpu"]); err != nil {
			return compute.PodResources{}, fmt.Errorf("cluster.resources.%s.cpu: want a string", f.key)
		}
		if f.to.Memory, err = text(p["memory"]); err != nil {
			return compute.PodResources{}, fmt.Errorf("cluster.resources.%s.memory: want a string", f.key)
		}
	}
	return out, nil
}

// onlyKeys: every key in want is there, and no other.
func onlyKeys(f map[string]json.RawMessage, prefix string, want ...string) error { // prefix "" or "limits."
	return onlyKeysOpt(f, prefix, want, want)
}

func onlyKeysOpt(f map[string]json.RawMessage, prefix string, required, allowed []string) error {
	for _, k := range required {
		if _, ok := f[k]; !ok {
			return fmt.Errorf("%s%s: required", prefix, k)
		}
	}
	for k := range f {
		if !slices.Contains(allowed, k) {
			return fmt.Errorf("%sa key other than %v", prefix, allowed) // not k: it is from the file
		}
	}
	return nil
}

// wholeNumber reads a JSON integer literal: a fraction, an exponent or a
// string is not one. (jsonin has already refused what is not JSON, such as
// "+8" or "08".)
func wholeNumber(raw json.RawMessage) (int, error) { return strconv.Atoi(string(raw)) }
