package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/arunav25/scheduler-agent/internal/store"
)

const (
	maxViewText = 4000
	maxViewTool = 64
)

// State says what is true about a thread now.
type State struct {
	Status string    `json:"status"` // running, waiting_approval, not_confirmed or idle
	Draft  *Proposal `json:"draft,omitempty"`
	RunID  string    `json:"run_id,omitempty"`
	Last   *Last     `json:"last,omitempty"` // idle only
	Hint   string    `json:"hint,omitempty"` // not_confirmed only: what the user can do
}

// Last is how the newest finished run ended.
type Last struct {
	Status string `json:"status"` // completed or failed
	Text   string `json:"text,omitempty"`
}

// ThreadState derives the state from saved rows. A pending draft is
// waiting_approval. An approved draft is running while its write is tried, and
// not_confirmed after every try has failed in this process.
func (a *Agent) ThreadState(ctx context.Context, threadID string) (State, error) {
	run, err := a.Store.ActiveRun(ctx, threadID)
	switch {
	case err == nil:
		return a.activeState(ctx, run)
	case !errors.Is(err, store.ErrNotFound):
		return State{}, fmt.Errorf("agent: state: %w", err)
	}
	run, err = a.Store.LastRun(ctx, threadID)
	if errors.Is(err, store.ErrNotFound) {
		return State{Status: "idle"}, nil
	}
	if err != nil {
		return State{}, fmt.Errorf("agent: state: %w", err)
	}
	steps, err := a.Store.Steps(ctx, run.ID)
	if err != nil {
		return State{}, fmt.Errorf("agent: state: %w", err)
	}
	last := &Last{Status: string(run.Status)}
	for i := len(steps) - 1; i >= 0; i-- {
		if v, ok := ViewStep(steps[i]); ok && v.Kind == "assistant" {
			last.Text = v.Text
			break
		}
	}
	return State{Status: "idle", RunID: run.ID, Last: last}, nil
}

func (a *Agent) activeState(ctx context.Context, run store.Run) (State, error) {
	st := State{Status: "running", RunID: run.ID}
	if run.Status != store.RunWaitingApproval {
		return st, nil
	}
	d, err := a.Store.OpenDraft(ctx, run.ID)
	if errors.Is(err, store.ErrNotFound) {
		return st, nil // settled between the two reads
	}
	if err != nil {
		return State{}, fmt.Errorf("agent: state: %w", err)
	}
	switch {
	case d.Status == store.ApprovalPending:
		st.Status, st.Draft = "waiting_approval", a.proposal(d)
	default:
		if signIn, bad := a.unconfirmed.Load(run.ID); bad {
			st.Status = "not_confirmed"
			st.Draft = a.proposal(d)
			if signIn == true {
				st.Hint = "Run make google-login."
			}
		}
	}
	return st, nil
}

// StepView is a saved step as a client sees it. It never carries a raw tool
// result: a tool step has the tool name and a status or error code only.
type StepView struct {
	ID     int64  `json:"id"`
	Run    string `json:"run"`
	Kind   string `json:"kind"` // user, assistant or tool
	Text   string `json:"text,omitempty"`
	Tool   string `json:"tool,omitempty"`
	Status string `json:"status,omitempty"`
}

// ViewStep converts a step. It returns false for a step with nothing to show.
func ViewStep(st store.Step) (StepView, bool) {
	v := StepView{ID: st.ID, Run: st.RunID}
	switch st.Kind {
	case store.StepUserMessage, store.StepAssistantMessage, store.StepModelReply:
		var p struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(st.Payload, &p) != nil || p.Text == "" {
			return v, false
		}
		v.Kind, v.Text = "assistant", cleanLines(p.Text, maxViewText)
		if st.Kind == store.StepUserMessage {
			v.Kind = "user"
		}
	case store.StepToolResult:
		var p resultPayload
		if json.Unmarshal(st.Payload, &p) != nil {
			return v, false
		}
		v.Kind, v.Tool, v.Status = "tool", clean(p.Name, maxViewTool), contentStatus(p.Content)
	default:
		return v, false
	}
	return v, true
}

// cleanLines is clean for text with line breaks: each line is cleaned and the
// breaks stay.
func cleanLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = clean(l, n)
	}
	return cut(strings.Join(lines, "\n"), n)
}

// contentStatus is the error code of a tool result, or its draft status, or ok.
func contentStatus(content string) string {
	var r struct {
		Error  *toolError `json:"error"`
		Status string     `json:"status"`
	}
	switch {
	case json.Unmarshal([]byte(content), &r) != nil:
		return "ok"
	case r.Error != nil:
		return clean(r.Error.Code, maxViewTool)
	case r.Status != "":
		return clean(r.Status, maxViewTool)
	}
	return "ok"
}
