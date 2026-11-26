package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/popododo0720/factory/internal/api"
	"github.com/popododo0720/factory/internal/domain"
)

// The --config file of `factoryd serve`: the part of the chart values the
// server reads, rendered by the chart with toJson, so no YAML here.
//
//	{
//	  "harnesses": {"pi": {...}},                         names are what counts here
//	  "limits": {"maxRunningPods": 6, "maxAlwaysOnPods": 3,
//	             "maxDepth": 3, "maxChildren": 8, "sleepAfterIdle": "10m"}
//	}
//
// Every limit is required and an unknown key is refused, so a typo stops the
// start instead of leaving a limit at 0.
type configFile struct {
	Harnesses map[string]json.RawMessage `json:"harnesses"`
	Limits    *struct {
		MaxRunningPods  *int    `json:"maxRunningPods"`
		MaxAlwaysOnPods *int    `json:"maxAlwaysOnPods"`
		MaxDepth        *int    `json:"maxDepth"`
		MaxChildren     *int    `json:"maxChildren"`
		SleepAfterIdle  *string `json:"sleepAfterIdle"` // a Go duration: "10m"
	} `json:"limits"`
}

// loadRules reads the --config file into the creation rules.
func loadRules(path string) (api.Rules, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return api.Rules{}, errors.New("cannot read the file")
	}
	var c configFile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return api.Rules{}, fmt.Errorf("not the config JSON: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return api.Rules{}, errors.New("data after the JSON object")
	}
	if len(c.Harnesses) == 0 {
		return api.Rules{}, errors.New("harnesses: at least one")
	}
	r := api.Rules{Harnesses: map[domain.HarnessName]bool{}}
	for name := range c.Harnesses {
		if name == "" {
			return api.Rules{}, errors.New("harnesses: a harness without a name")
		}
		r.Harnesses[domain.HarnessName(name)] = true
	}
	l := c.Limits
	if l == nil || l.MaxRunningPods == nil || l.MaxAlwaysOnPods == nil || l.MaxDepth == nil || l.MaxChildren == nil || l.SleepAfterIdle == nil {
		return api.Rules{}, errors.New("limits: maxRunningPods, maxAlwaysOnPods, maxDepth, maxChildren and sleepAfterIdle are all required")
	}
	idle, err := time.ParseDuration(*l.SleepAfterIdle)
	if err != nil {
		return api.Rules{}, errors.New(`limits.sleepAfterIdle: want a duration such as "10m"`)
	}
	r.Limits = domain.Limits{MaxDepth: *l.MaxDepth, MaxChildren: *l.MaxChildren, MaxRunningPods: *l.MaxRunningPods,
		MaxAlwaysOnPods: *l.MaxAlwaysOnPods, SleepAfterIdle: idle}
	if err := r.Limits.Validate(); err != nil {
		return api.Rules{}, err
	}
	return r, nil
}
