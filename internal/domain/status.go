package domain

// AgentStatus is the one computed value a client shows for an agent. It is
// never stored; it changes only on pod_started, pod_stopped and turn_state.
type AgentStatus string

const (
	Asleep   AgentStatus = "asleep"   // OnDemand with no pod, or deleted
	Starting AgentStatus = "starting" // pod created but runner not connected, or AlwaysOn waiting for its pod
	Idle     AgentStatus = "idle"     // pod up, no turn
	Working  AgentStatus = "working"  // turn running
	Waiting  AgentStatus = "waiting"  // turn queued; see the turn's WaitReason
)

// StatusOf computes an agent's status from its pod (nil when it has none) and
// its turns (any states; only open ones count). Current is the turn it is
// running, or else the oldest one it has queued; nil when it has none.
func StatusOf(a Agent, pod *PodInfo, turns []Turn) (AgentStatus, *Turn) {
	if a.deleted() {
		return Asleep, nil
	}
	var running, oldest *Turn
	for i := range turns {
		t := &turns[i]
		if t.Agent != a.ID {
			continue
		}
		switch stateValue(t.State).(type) {
		case Running:
			running = t
		case Queued:
			if oldest == nil || t.CreatedAt.Before(oldest.CreatedAt) ||
				(t.CreatedAt.Equal(oldest.CreatedAt) && t.ID < oldest.ID) {
				oldest = t
			}
		}
	}
	switch {
	case running != nil:
		c := *running
		return Working, &c
	case oldest != nil:
		c := *oldest
		return Waiting, &c
	case pod == nil:
		if m, ok := podMode(a.Lifetime); ok && m == AlwaysOn {
			return Starting, nil // waiting for room; never "asleep"
		}
		return Asleep, nil
	case !pod.Connected:
		return Starting, nil
	}
	return Idle, nil
}
