package domain

// Action is what a caller wants to do to an agent.
type Action int

const (
	ActRead   Action = iota // see config, turns, records
	ActSend                 // send a turn
	ActManage               // update, restart, abort, delete
	ActReport               // upward async report to direct parent
)

// CanAct is the single authorization rule for every agent-scoped call.
//   - nobody may ActSend to a OneTask agent: its one turn is created with it;
//   - a deleted agent can still be read, and nothing else;
//   - human and system: everything else except ActReport;
//   - agent: ActRead on itself and its descendants; ActSend and ActManage on
//     strict descendants only; ActReport on its direct non-OneTask parent only.
func CanAct(by Principal, target Agent, act Action, tree Tree) bool {
	switch act {
	case ActRead:
	case ActSend, ActReport:
		if isOneTask(target.Lifetime) {
			return false
		}
		fallthrough
	case ActManage:
		if target.deleted() {
			return false
		}
	default:
		return false
	}
	if act == ActReport {
		if by.kind != principalAgent {
			return false
		}
		p, ok := tree.Parent(by.agent)
		return ok && p == target.ID
	}
	switch by.kind {
	case principalUser, principalSystem:
		return true
	case principalAgent:
		if act == ActRead && by.agent == target.ID {
			return true
		}
		return tree.IsDescendant(target.ID, by.agent)
	}
	return false
}

// CanSeeRecord is the one read rule for records, used by Follow, Audit and
// Stream alike: a record of an agent needs ActRead on that agent (a deleted
// agent stays readable by whoever could read it); a server-level record is
// for the human only.
func CanSeeRecord(by Principal, e Event, w World) bool {
	if e.Agent == "" {
		return by.IsUser()
	}
	if by.IsUser() {
		return true
	}
	a, ok := w.Agents[e.Agent]
	if !ok {
		return false
	}
	return by.kind == principalAgent && CanAct(by, a, ActRead, w.Tree)
}

// DeleteEffects is everything that must happen when an agent is deleted, so
// nothing is left behind. Applied in one transaction.
type DeleteEffects struct {
	Agents          []AgentID    // the agent and its whole live subtree, root first
	EndTurns        []TurnID     // their Queued and Running turns -> Done{Aborted}
	CancelApprovals []ApprovalID // pending requests made by them, or addressed to them
}

// OnDelete lists what deleting root takes with it. turns and approvals may
// hold any rows; only open turns and pending approvals are picked.
func OnDelete(root AgentID, w World, turns []Turn, approvals []Approval) DeleteEffects {
	var fx DeleteEffects
	gone := map[AgentID]bool{}
	queue := []AgentID{root}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if gone[id] {
			continue
		}
		if a, ok := w.Agents[id]; !ok || a.deleted() {
			continue
		}
		gone[id] = true
		fx.Agents = append(fx.Agents, id)
		queue = append(queue, w.Tree.Children(id)...)
	}
	for _, t := range turns {
		if !gone[t.Agent] {
			continue
		}
		if st := stateValue(t.State); st != nil && !isDone(st) {
			fx.EndTurns = append(fx.EndTurns, t.ID)
		}
	}
	for _, a := range approvals {
		if a.State != ApprovalPending {
			continue
		}
		approver, isAgent := a.Approver.Agent()
		if gone[a.By] || (isAgent && gone[approver]) {
			fx.CancelApprovals = append(fx.CancelApprovals, a.ID)
		}
	}
	return fx
}
