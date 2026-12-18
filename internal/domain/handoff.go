package domain

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	DefaultHandoffMaxBytes = 4096
	MinHandoffMaxBytes     = 256
	MaxHandoffMaxBytes     = 32768
)

type HandoffTurn struct {
	TurnID    TurnID
	Input     string
	Outcome   string
	FinalText string
	Error     string
	Tools     []string
}

type SessionHandoff struct {
	Agent     AgentID
	Session   SessionID
	Turns     int
	Completed int
	Failed    int
	Aborted   int
	Items     []HandoffTurn
	Summary   string
}

type turnAccum struct {
	turn      HandoffTurn
	toolsSeen map[string]bool
	stepText  string
}

func SummarizeSession(agent AgentID, session SessionID, events []Event, maxBytes int) SessionHandoff {
	if maxBytes <= 0 {
		maxBytes = DefaultHandoffMaxBytes
	} else if maxBytes < MinHandoffMaxBytes {
		maxBytes = MinHandoffMaxBytes
	} else if maxBytes > MaxHandoffMaxBytes {
		maxBytes = MaxHandoffMaxBytes
	}

	var order []TurnID
	byTurn := map[TurnID]*turnAccum{}
	getTurn := func(id TurnID) *turnAccum {
		if a, ok := byTurn[id]; ok {
			return a
		}
		a := &turnAccum{
			turn:      HandoffTurn{TurnID: id},
			toolsSeen: map[string]bool{},
		}
		byTurn[id] = a
		order = append(order, id)
		return a
	}

	for _, ev := range events {
		if ev.Turn == "" {
			continue
		}
		acc := getTurn(ev.Turn)
		switch ev.Type {
		case ServerTurnInput:
			var p struct {
				Input string `json:"input"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && p.Input != "" {
				acc.turn.Input = clipCollapse(p.Input, 240)
			}
		case adapterToolStart:
			var p struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && p.Name != "" && !acc.toolsSeen[p.Name] {
				acc.toolsSeen[p.Name] = true
				acc.turn.Tools = append(acc.turn.Tools, p.Name)
			}
		case adapterStepEnd:
			var p struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && p.Text != "" {
				acc.stepText = clipCollapse(p.Text, 320)
			}
		case adapterTurnEnd:
			var p struct {
				Outcome   string `json:"outcome"`
				FinalText string `json:"final_text"`
				Error     string `json:"error"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil {
				acc.turn.Outcome = p.Outcome
				if p.FinalText != "" {
					acc.turn.FinalText = clipCollapse(p.FinalText, 320)
				} else if acc.stepText != "" {
					acc.turn.FinalText = acc.stepText
				}
				if p.Error != "" {
					acc.turn.Error = clipCollapse(p.Error, 240)
				}
			}
		}
	}

	out := SessionHandoff{
		Agent:   agent,
		Session: session,
		Turns:   len(order),
		Items:   make([]HandoffTurn, 0, len(order)),
	}
	for _, id := range order {
		t := byTurn[id].turn
		if t.FinalText == "" && byTurn[id].stepText != "" {
			t.FinalText = byTurn[id].stepText
		}
		switch t.Outcome {
		case "completed":
			out.Completed++
		case "failed", "limited", "auth_required":
			out.Failed++
		case "aborted":
			out.Aborted++
		}
		out.Items = append(out.Items, t)
	}
	out.Summary = renderHandoffMarkdown(out, maxBytes)
	return out
}

func renderHandoffMarkdown(h SessionHandoff, maxBytes int) string {
	var b strings.Builder
	sessLabel := string(h.Session)
	if sessLabel == "" {
		sessLabel = "none"
	}
	fmt.Fprintf(&b, "## Session Handoff (%s)\nTurns: %d (completed=%d failed=%d aborted=%d)",
		sessLabel, h.Turns, h.Completed, h.Failed, h.Aborted)
	for _, item := range h.Items {
		status := item.Outcome
		if status == "" {
			status = "in_progress"
		}
		var parts []string
		fmt.Fprintf(&b, "\n- [%s] %s", status, item.TurnID)
		if item.Input != "" {
			parts = append(parts, "in="+item.Input)
		}
		if len(item.Tools) > 0 {
			parts = append(parts, "tools="+strings.Join(slices.Clone(item.Tools), ","))
		}
		if item.FinalText != "" {
			parts = append(parts, "out="+item.FinalText)
		}
		if item.Error != "" {
			parts = append(parts, "err="+item.Error)
		}
		if len(parts) > 0 {
			b.WriteString(": ")
			b.WriteString(strings.Join(parts, " | "))
		}
	}
	return trimUTF8Bytes(b.String(), maxBytes)
}

func clipCollapse(s string, maxBytes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	if len(collapsed) <= maxBytes {
		return collapsed
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return trimUTF8Bytes(collapsed, maxBytes)
	}
	return trimUTF8Bytes(collapsed, maxBytes-len(ellipsis)) + ellipsis
}

func trimUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
