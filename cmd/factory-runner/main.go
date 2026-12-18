//go:build unix

// Command factory-runner is the process in an agent pod (internal/runner):
//
//	factory-runner -- <adapter command> [args]
//
// It reads its settings from the environment; the adapter gets the whole
// environment and the working directory:
//
//	FACTORY_RUNNER_URL       ws:// or wss:// address of the server's runner port
//	FACTORY_TOKEN            the pod or keeper token
//	FACTORY_POD_RUN          the pod run the token belongs to (agent mode)
//	FACTORY_SPOOL_DIR        the runner's own directory for records (agent mode)
//	FACTORY_BLOB_DIR         where the adapter writes blob files (agent mode)
//	FACTORY_CREDENTIAL_FILE  optional path where pushed credentials are written
//	FACTORY_LOGIN_ID         the login id (keeper mode)
//
// Exit status: 0 after SIGTERM or SIGINT; 1 an error (a spool it cannot
// open, lock or write, or a SpoolDir not its own); 2 bad settings, or a
// token of another pod run; 3 the server does not know the pod
// run any more; 4 the spool is not the one this pod run has been writing.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/popododo0720/factory/internal/runner"
	"github.com/popododo0720/factory/proto/adapter"
)

const (
	envRunnerURL = "FACTORY_RUNNER_URL"
	envPodRun    = "FACTORY_POD_RUN"
	envSpoolDir  = "FACTORY_SPOOL_DIR"
	envLoginID   = "FACTORY_LOGIN_ID"
)

func main() {
	args := os.Args[1:]
	if len(args) >= 3 && args[0] == "keeper" && args[1] == "--" {
		runKeeperMain(args[2:])
		return
	}
	if len(args) < 2 || args[0] != "--" {
		fmt.Fprintln(os.Stderr, "usage: factory-runner -- <adapter command> [args]")
		fmt.Fprintln(os.Stderr, "       factory-runner keeper -- <keeper command> [args]")
		os.Exit(2)
	}
	cfg := runner.Config{
		RunnerURL:      os.Getenv(envRunnerURL),
		Token:          os.Getenv(adapter.EnvToken),
		PodRun:         os.Getenv(envPodRun),
		SpoolDir:       os.Getenv(envSpoolDir),
		BlobDir:        os.Getenv(adapter.EnvBlobDir),
		CredentialFile: os.Getenv(adapter.EnvCredentialFile),
		Workspace:      os.Getenv(adapter.EnvWorkspace),
		SessionDir:     os.Getenv(adapter.EnvSessionDir),
		ContextScope:   os.Getenv(runner.EnvContextPath),
		Adapter:        args[1:],
	}
	for _, v := range []struct{ name, value string }{
		{envRunnerURL, cfg.RunnerURL}, {adapter.EnvToken, cfg.Token}, {envPodRun, cfg.PodRun}, {envSpoolDir, cfg.SpoolDir},
		{adapter.EnvBlobDir, cfg.BlobDir},
	} {
		if v.value == "" {
			fmt.Fprintf(os.Stderr, "factory-runner: %s is not set\n", v.name)
			os.Exit(2)
		}
	}
	if !adapter.ValidID(cfg.PodRun) {
		fmt.Fprintf(os.Stderr, "factory-runner: %s is not an id\n", envPodRun)
		os.Exit(2)
	}
	if !filepath.IsAbs(cfg.BlobDir) {
		fmt.Fprintf(os.Stderr, "factory-runner: %s is not an absolute path\n", adapter.EnvBlobDir)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	err := runner.RunAgent(ctx, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "factory-runner:", err)
	}
	switch {
	case err == nil:
	case errors.Is(err, runner.ErrWrongPodRun):
		os.Exit(2)
	case errors.Is(err, runner.ErrRunEnded):
		os.Exit(3)
	case errors.Is(err, runner.ErrSpoolMismatch):
		os.Exit(4)
	default:
		os.Exit(1)
	}
}

func runKeeperMain(cmd []string) {
	cfg := runner.KeeperConfig{
		RunnerURL: os.Getenv(envRunnerURL),
		Token:     os.Getenv(adapter.EnvToken),
		LoginID:   os.Getenv(envLoginID),
		Keeper:    cmd,
	}
	for _, v := range []struct{ name, value string }{
		{envRunnerURL, cfg.RunnerURL}, {adapter.EnvToken, cfg.Token}, {envLoginID, cfg.LoginID},
	} {
		if v.value == "" {
			fmt.Fprintf(os.Stderr, "factory-runner: %s is not set\n", v.name)
			os.Exit(2)
		}
	}
	if !adapter.ValidID(cfg.LoginID) {
		fmt.Fprintf(os.Stderr, "factory-runner: %s is not an id\n", envLoginID)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	err := runner.RunKeeper(ctx, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "factory-runner:", err)
	}
	switch {
	case err == nil:
	case errors.Is(err, runner.ErrRunEnded):
		os.Exit(3)
	default:
		os.Exit(1)
	}
}
