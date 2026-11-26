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
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/jsonin"
)

// The --config file of `factoryd serve`: the part of the chart values the
// server reads, rendered by the chart with toJson, so no YAML here.
//
//	{
//	  "harnesses": {"pi": {...}},                         the names are what counts
//	  "limits": {"maxRunningPods": 6, "maxAlwaysOnPods": 3,
//	             "maxDepth": 3, "maxChildren": 8, "sleepAfterIdle": "10m"}
//	}
//
// Read strictly (jsonin): keys spelled exactly, each once, at every depth;
// both keys and every limit are required and any other key is refused, so a
// typo stops the start instead of leaving a limit at 0. The errors name the
// key, never a value from the file.

var limitKeys = []string{"maxRunningPods", "maxAlwaysOnPods", "maxDepth", "maxChildren", "sleepAfterIdle"}

// loadRules reads the --config file into the creation rules.
func loadRules(path string) (api.Rules, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return api.Rules{}, errors.New("cannot read the file")
	}
	top, err := jsonin.Object(b)
	if err != nil {
		return api.Rules{}, fmt.Errorf("want one JSON object: %v", err)
	}
	if err := onlyKeys(top, "", "harnesses", "limits"); err != nil {
		return api.Rules{}, err
	}
	hs, err := jsonin.Object(top["harnesses"])
	if err != nil || len(hs) == 0 {
		return api.Rules{}, errors.New("harnesses: want an object with at least one harness")
	}
	r := api.Rules{Harnesses: map[domain.HarnessName]bool{}}
	for name := range hs {
		if name == "" {
			return api.Rules{}, errors.New("harnesses: a harness without a name")
		}
		r.Harnesses[domain.HarnessName(name)] = true
	}
	lim, err := jsonin.Object(top["limits"])
	if err != nil {
		return api.Rules{}, errors.New("limits: want an object")
	}
	if err := onlyKeys(lim, "limits.", limitKeys...); err != nil {
		return api.Rules{}, err
	}
	ints := map[string]int{}
	for _, k := range limitKeys[:4] {
		if ints[k], err = wholeNumber(lim[k]); err != nil {
			return api.Rules{}, fmt.Errorf("limits.%s: want a whole number", k)
		}
	}
	var idle string
	if json.Unmarshal(lim["sleepAfterIdle"], &idle) != nil || lim["sleepAfterIdle"][0] != '"' {
		return api.Rules{}, errors.New(`limits.sleepAfterIdle: want a duration such as "10m"`)
	}
	d, err := time.ParseDuration(idle)
	if err != nil {
		return api.Rules{}, errors.New(`limits.sleepAfterIdle: want a duration such as "10m"`)
	}
	r.Limits = domain.Limits{MaxRunningPods: ints["maxRunningPods"], MaxAlwaysOnPods: ints["maxAlwaysOnPods"],
		MaxDepth: ints["maxDepth"], MaxChildren: ints["maxChildren"], SleepAfterIdle: d}
	if err := r.Limits.Validate(); err != nil {
		return api.Rules{}, err
	}
	return r, nil
}

// onlyKeys: every key in want is there, and no other.
func onlyKeys(f map[string]json.RawMessage, prefix string, want ...string) error { // prefix "" or "limits."
	for _, k := range want {
		if _, ok := f[k]; !ok {
			return fmt.Errorf("%s%s: required", prefix, k)
		}
	}
	for k := range f {
		if !slices.Contains(want, k) {
			return fmt.Errorf("%sa key other than %v", prefix, want) // not k: it is from the file
		}
	}
	return nil
}

// wholeNumber reads a JSON integer literal: a fraction, an exponent or a
// string is not one. (jsonin has already refused what is not JSON, such as
// "+8" or "08".)
func wholeNumber(raw json.RawMessage) (int, error) { return strconv.Atoi(string(raw)) }
