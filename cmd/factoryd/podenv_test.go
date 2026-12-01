package main

import (
	"slices"
	"testing"

	"github.com/popododo0720/factory/internal/compute"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/proto/adapter"
)

// The environment of the pod compute builds is the one the adapter
// protocol names (proto/adapter/SPEC.md section 1) and the runner reads
// (cmd/factory-runner). Checked here, where both packages may be imported:
// internal/compute imports internal/domain only (review #94 r1).
func TestPodEnvIsTheProtocols(t *testing.T) {
	// Example data, no environment's values.
	cfg := compute.Config{
		Namespace: "agents-x", RuntimeClass: "rc-x", RunnerImage: "registry.example/runner:1",
		RunnerURL: "ws://factory-runner.factory.svc:8081", Workspace: compute.Workspace{Size: "20Gi"},
		Harnesses: map[domain.HarnessName]compute.Harness{"h": {Image: "registry.example/h:1", Adapter: []string{"a"}}},
	}
	p, err := compute.BuildPod(domain.Agent{ID: "ag_x", Name: "x", Harness: "h"}, "pr_x", cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range p.Spec.Containers[0].Env {
		got = append(got, e.Name)
	}
	for _, want := range []string{
		adapter.EnvAgentID, adapter.EnvAgentName, adapter.EnvWorkspace, adapter.EnvSessionDir, adapter.EnvBlobDir, adapter.EnvToken,
		// cmd/factory-runner's own (unexported there)
		"FACTORY_RUNNER_URL", "FACTORY_POD_RUN", "FACTORY_SPOOL_DIR",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("the pod has no %s: %v", want, got)
		}
	}
}
