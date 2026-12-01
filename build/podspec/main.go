// Command podspec prints the pod compute.BuildPod makes for one agent, as
// JSON, so build/image-test.sh can run that pod's containers with docker:
// the init container's command, the harness container's command, its
// environment, mounts and working directory come from the code, not from a
// copy in the script. The values are the caller's; none is an
// environment's (the test passes its own).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/popododo0720/factory/internal/compute"
	"github.com/popododo0720/factory/internal/domain"
)

func main() {
	runnerImage := flag.String("runner-image", "", "the runner image")
	harnessImage := flag.String("harness-image", "", "the harness image")
	adapter := flag.String("adapter", "", "the adapter command, a JSON array of strings")
	runnerURL := flag.String("runner-url", "", "FACTORY_RUNNER_URL")
	agent := flag.String("agent", "", "the agent id")
	run := flag.String("pod-run", "", "the pod run id")
	flag.Parse()
	var cmd []string
	if err := json.Unmarshal([]byte(*adapter), &cmd); err != nil {
		fail(fmt.Errorf("-adapter: %v", err))
	}
	const harness = "h"
	cfg := compute.Config{
		Namespace: "agents", RuntimeClass: "runtime", RunnerImage: *runnerImage, RunnerURL: *runnerURL,
		Workspace: compute.Workspace{Size: "1Gi"},
		Harnesses: map[domain.HarnessName]compute.Harness{harness: {Image: *harnessImage, Adapter: cmd}},
	}
	if err := cfg.Validate(); err != nil {
		fail(err)
	}
	p, err := compute.BuildPod(domain.Agent{ID: domain.AgentID(*agent), Name: "image-test", Harness: harness}, domain.PodRunID(*run), cfg)
	if err != nil {
		fail(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(p); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "podspec:", err)
	os.Exit(2)
}
