package api

import (
	"context"
	"errors"
	"strings"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/store"
	"github.com/popododo0720/factory/internal/towire"
	wire "github.com/popododo0720/factory/proto/api"
)

// Pod tokens. Each start of an agent's pod (a pod run) gets a new token; only
// its hash is stored, and only the agent's live run has one that works. The
// API reads it as the agent (Authenticate); the runner port reads the same
// token as (agent, pod run) (PodOf).

// podTokenPrefix marks a pod token. A device token is base64url, which has no
// '.', so no device token starts with it: the kind of a token is read from
// the token, and each kind is looked up in its own table only. A device token
// and a pod token are never the same string; what keeps the kinds apart is
// that lookup, not the hashes.
const podTokenPrefix = "pod."

func isPodToken(bearer string) bool { return strings.HasPrefix(bearer, podTokenPrefix) }

// NewPodRun mints a run id and a pod token for the agent, stores the hash
// with the pod_started record, and returns the token once. Not an HTTP call:
// `factoryd pod-run` calls it by hand in step 2, the control loop's pod start
// later. image goes into the record ("" while the runner is started by hand).
// The agent's live run, if any, must be ended first (store.ErrRunLive).
func (s *Service) NewPodRun(ctx context.Context, agent domain.AgentID, image string) (domain.PodRunID, string, error) {
	return s.newPodRun(ctx, agent, image, "")
}

// ReplacePodRun is NewPodRun for `factoryd pod-run`: the agent's live run,
// if any, ends with pod_stopped reason, its Running turn with it, in the
// same transaction as the new run starts. If the new run is not stored, the
// old one lives on.
func (s *Service) ReplacePodRun(ctx context.Context, agent domain.AgentID, image, reason string) (domain.PodRunID, string, error) {
	return s.newPodRun(ctx, agent, image, reason)
}

func (s *Service) newPodRun(ctx context.Context, agent domain.AgentID, image, replace string) (domain.PodRunID, string, error) {
	a, err := s.st.Agent(ctx, agent)
	if errors.Is(err, store.ErrNotFound) {
		return "", "", refuse(wire.ErrNotFound, "no such agent")
	}
	if err != nil {
		return "", "", err
	}
	id, err := s.randomText(10)
	if err != nil {
		return "", "", err
	}
	secret, err := s.randomText(32)
	if err != nil {
		return "", "", err
	}
	token := podTokenPrefix + secret
	run := domain.PodRunID("pr_" + id)
	payload, err := towire.JSON(wire.PodStartedPayload{PodRun: string(run), Harness: string(a.Harness), Image: image})
	if err != nil {
		return "", "", err
	}
	if replace == "" {
		err = s.st.StartPodRun(ctx, agent, run, hashOf(token), s.now(), payload)
	} else {
		_, err = s.st.ReplacePodRun(ctx, agent, run, hashOf(token), s.now(), payload, replace)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) { // deleted
			return "", "", refuse(wire.ErrNotFound, "no such agent")
		}
		return "", "", err
	}
	return run, token, nil
}

// PodOf is the runner port's view of a pod token: the agent and the live pod
// run it was minted for. An empty, unknown or ended token, a device token, or
// one of a deleted agent is ErrUnauthenticated. cmd/factoryd wraps it into a
// gateway.PodAuth, so this package and the gateway do not import each other.
func (s *Service) PodOf(ctx context.Context, bearer string) (domain.AgentID, domain.PodRunID, error) {
	if !isPodToken(bearer) {
		return "", "", refuse(wire.ErrUnauthenticated, "no valid pod token")
	}
	agent, run, err := s.st.PodRunByTokenHash(ctx, hashOf(bearer))
	if errors.Is(err, store.ErrNotFound) {
		return "", "", refuse(wire.ErrUnauthenticated, "no valid pod token")
	}
	return agent, run, err
}

// EndPodRun ends a pod run and the agent's Running turn with it, writing
// pod_stopped with the reason. With a turn, only while that turn is the
// run's Running turn and its abort was asked for (the abort deadline: a
// turn_end that commits first wins); otherwise nothing changes. Ending a run
// that has ended does nothing; an unknown run is ErrNotFound. The control
// loop's deadlines call it, and `factoryd pod-run` before it starts the
// agent's next run.
func (s *Service) EndPodRun(ctx context.Context, run domain.PodRunID, turn domain.TurnID, reason string) error {
	payload, err := towire.JSON(wire.PodStoppedPayload{PodRun: string(run), Reason: reason})
	if err != nil {
		return err
	}
	if turn == "" {
		err = s.st.EndPodRun(ctx, run, s.now(), payload)
	} else {
		err = s.st.EndAbortedPodRun(ctx, run, turn, s.now(), payload)
	}
	if errors.Is(err, store.ErrNotFound) {
		return refuse(wire.ErrNotFound, "no such pod run")
	}
	return err
}
