// Package agent runs the tool-calling loop. The model decides what to do;
// the tools decide what is true. Every model reply and every tool result is
// saved as a step as soon as it exists, so an interrupted run resumes
// without repeating a saved step.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/arunav25/scheduler-agent/internal/calendar"
	"github.com/arunav25/scheduler-agent/internal/clock"
	"github.com/arunav25/scheduler-agent/internal/llm"
	"github.com/arunav25/scheduler-agent/internal/store"
)

// ErrRunBusy means another caller is driving the run.
var ErrRunBusy = errors.New("agent: run is busy")

// Limits bound one run. Zero fields take the defaults. Steps and tokens are
// counted from saved steps, so a resume does not reset them.
type Limits struct {
	MaxSteps     int           // model calls per run; default 12
	MaxTokens    int           // input plus output tokens per run; default 60,000
	MaxOutput    int           // output tokens per model call; default 2048
	ModelTimeout time.Duration // per model call; default 60s
	ToolTimeout  time.Duration // per tool call; default 10s
}

// Status tells how a run ended.
type Status string

const (
	StatusDone    Status = "done"    // the model answered, or asked the user a question
	StatusLimit   Status = "limit"   // the step or token limit was reached
	StatusTimeout Status = "timeout" // a model call timed out
	StatusError   Status = "error"   // a model call failed
)

// Outcome is the result of a run. Answer is the model's text, or a fixed
// message that says why the run stopped.
type Outcome struct {
	RunID  string
	Status Status
	Answer string
}

// Agent runs scheduling conversations. Build it with New.
type Agent struct {
	Model    llm.Model
	Calendar calendar.Calendar
	Clock    clock.Clock
	Store    *store.Store
	Log      *slog.Logger // nil discards logs
	Limits   Limits

	// Settings. Empty or invalid values fall back to the defaults, with one
	// warning that does not name the value.
	Zone      string // IANA name
	WorkHours string // HH:MM-HH:MM
	WorkDays  string // for example mon-fri

	zone      string
	loc       *time.Location
	workStart int
	workEnd   int
	workDays  []time.Weekday
	tools     map[string]tool
}

// New fills defaults and registers the tools.
func New(a Agent) *Agent {
	if a.Log == nil {
		a.Log = slog.New(slog.DiscardHandler)
	}
	def := func(p *int, v int) {
		if *p <= 0 {
			*p = v
		}
	}
	def(&a.Limits.MaxSteps, 12)
	def(&a.Limits.MaxTokens, 60000)
	def(&a.Limits.MaxOutput, 2048)
	if a.Limits.ModelTimeout <= 0 {
		a.Limits.ModelTimeout = 60 * time.Second
	}
	if a.Limits.ToolTimeout <= 0 {
		a.Limits.ToolTimeout = 10 * time.Second
	}

	var err error
	if a.loc, err = LoadZone(a.Zone); err != nil {
		a.Log.Warn("invalid time zone setting, using UTC")
		a.Zone = DefaultZone
		a.loc = time.UTC
	}
	a.zone = a.Zone
	if a.workStart, a.workEnd, err = ParseWorkHours(a.WorkHours); err != nil {
		a.Log.Warn("invalid work hours setting, using the default")
		a.WorkHours = DefaultWorkHours
		a.workStart, a.workEnd, _ = ParseWorkHours(a.WorkHours)
	}
	if a.workDays, err = ParseWorkDays(a.WorkDays); err != nil {
		a.Log.Warn("invalid work days setting, using the default")
		a.WorkDays = DefaultWorkDays
		a.workDays, _ = ParseWorkDays(a.WorkDays)
	}
	a.registerTools()
	return &a
}

// Step payloads. They are the JSON saved in store.Step.Payload.
type (
	userPayload struct {
		Text string `json:"text"`
	}
	replyPayload struct {
		Text      string         `json:"text,omitempty"`
		ToolCalls []llm.ToolCall `json:"tool_calls,omitempty"`
		Usage     llm.Usage      `json:"usage"`
		Stop      llm.StopReason `json:"stop,omitempty"`
	}
	resultPayload struct {
		CallID  string `json:"call_id"`
		Name    string `json:"name"`
		Content string `json:"content"`
	}
)

// Run starts a run for one user message on a thread and drives it to the end.
// A question to the user is an ordinary answer: the reply starts the next run.
func (a *Agent) Run(ctx context.Context, threadID, text string) (Outcome, error) {
	b, err := json.Marshal(userPayload{Text: text})
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: encode step: %w", err)
	}
	run, _, err := a.Store.CreateRunWithMessage(ctx, threadID, store.StepUserMessage, b)
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: create run: %w", err)
	}
	return a.drive(ctx, run)
}

// Resume continues an interrupted run. It sends no saved reply to the model
// again and runs no tool whose result is saved.
func (a *Agent) Resume(ctx context.Context, run store.Run) (Outcome, error) {
	return a.drive(ctx, run)
}

// loop holds the saved steps of the thread while a run is driven.
type loop struct {
	a      *Agent
	run    store.Run
	thread []store.Step
}

func (a *Agent) drive(ctx context.Context, run store.Run) (Outcome, error) {
	if run.Status != store.RunRunning {
		return Outcome{}, fmt.Errorf("agent: run %s is %s: %w", run.ID, run.Status, store.ErrConflict)
	}
	unlock, ok, err := a.Store.LockRun(ctx, run.ID)
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: lock run: %w", err)
	}
	if !ok {
		return Outcome{}, ErrRunBusy
	}
	defer unlock()

	l := &loop{a: a, run: run}
	steps, err := a.Store.ThreadSteps(ctx, run.ThreadID)
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: load steps: %w", err)
	}
	l.thread = steps
	return l.run1(ctx)
}

// save appends one step. The loop saves right after each model reply and each
// tool result.
func (l *loop) save(ctx context.Context, kind store.StepKind, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("agent: encode step: %w", err)
	}
	st, err := l.a.Store.AppendStep(ctx, l.run.ID, kind, b, store.RunRunning)
	if err != nil {
		return fmt.Errorf("agent: save step: %w", err)
	}
	l.thread = append(l.thread, st)
	return nil
}

func (l *loop) run1(ctx context.Context) (Outcome, error) {
	a := l.a
	for {
		own, err := l.ownSteps()
		if err != nil || len(own.steps) == 0 {
			// A run that cannot be read must not block its thread.
			a.Log.Warn("run cannot be read", "run", l.run.ID)
			return l.stop(ctx, StatusError, "I stopped because the saved conversation could not be read. Please start again.")
		}
		if r := own.reply; r != nil && len(own.pending()) == len(r.ToolCalls) {
			switch {
			case r.Stop == llm.StopMaxTokens:
				return l.stop(ctx, StatusError, "I stopped because my reply was cut off by the output limit. Please try a simpler request.")
			case r.Text == "" && len(r.ToolCalls) == 0:
				return l.stop(ctx, StatusError, "I stopped because the model gave an empty reply. Please try again.")
			}
		}

		if own.reply != nil && len(own.reply.ToolCalls) == 0 { // the answer is saved
			if err := a.Store.CompleteRun(ctx, l.run.ID); err != nil && !errors.Is(err, store.ErrConflict) {
				return Outcome{}, fmt.Errorf("agent: complete run: %w", err)
			}
			return Outcome{RunID: l.run.ID, Status: StatusDone, Answer: own.reply.Text}, nil
		}
		if pending := own.pending(); len(pending) > 0 {
			if err := l.runTools(ctx, own, pending); err != nil {
				return Outcome{}, err
			}
			continue
		}

		switch {
		case own.modelCalls >= a.Limits.MaxSteps:
			return l.stop(ctx, StatusLimit, "I stopped because the request took too many steps. Please try a simpler request.")
		case own.tokens >= a.Limits.MaxTokens:
			return l.stop(ctx, StatusLimit, "I stopped because the request used too many tokens. Please try a simpler request.")
		}
		if out, done, err := l.callModel(ctx); done || err != nil {
			return out, err
		}
	}
}

// stop ends the run as failed with a message for the user. The run never
// stays active, so it cannot block its thread.
func (l *loop) stop(ctx context.Context, st Status, msg string) (Outcome, error) {
	if err := l.a.Store.FailRun(ctx, l.run.ID, msg); err != nil {
		return Outcome{}, fmt.Errorf("agent: fail run: %w", err)
	}
	l.a.Log.Info("run stopped", "run", l.run.ID, "status", string(st))
	return Outcome{RunID: l.run.ID, Status: st, Answer: msg}, nil
}

// callModel sends the history to the model and saves the reply. done is true
// when the run ended.
func (l *loop) callModel(ctx context.Context) (out Outcome, done bool, err error) {
	a := l.a
	msgs, err := buildMessages(l.thread)
	if err != nil {
		out, err = l.stop(ctx, StatusError, "I stopped because the saved conversation could not be read. Please start again.")
		return out, true, err
	}
	mctx, cancel := context.WithTimeout(ctx, a.Limits.ModelTimeout)
	defer cancel()
	began := a.Clock.Now()
	resp, merr := a.Model.Complete(mctx, llm.Request{
		System: a.systemPrompt(), Messages: msgs, Tools: a.toolDefs(), MaxTokens: a.Limits.MaxOutput,
	})
	if merr != nil {
		if ctx.Err() != nil { // shutdown: leave the run for Resume
			return Outcome{}, true, fmt.Errorf("agent: model call: %w", ctx.Err())
		}
		a.Log.Info("model call failed", "run", l.run.ID, "model", true, "status", "error", "ms", a.Clock.Now().Sub(began).Milliseconds())
		if errors.Is(merr, context.DeadlineExceeded) {
			out, err = l.stop(ctx, StatusTimeout, "I stopped because the model took too long to answer. Please try again.")
		} else {
			out, err = l.stop(ctx, StatusError, "I stopped because the model call failed. Please try again.")
		}
		return out, true, err
	}
	reply := resp.Message
	if err := l.save(ctx, store.StepModelReply, replyPayload{Text: reply.Text, ToolCalls: reply.ToolCalls, Usage: resp.Usage, Stop: resp.Stop}); err != nil {
		return Outcome{}, true, err
	}
	a.Log.Info("model step", "run", l.run.ID, "step", len(l.thread), "model", true, "status", "ok",
		"ms", a.Clock.Now().Sub(began).Milliseconds(), "tokens", resp.Usage.Total())
	return Outcome{}, false, nil
}

// runTools runs the calls that have no saved result and saves each result at
// once. Calls beyond the per-reply cap get an error result.
func (l *loop) runTools(ctx context.Context, own ownSteps, pending []indexedCall) error {
	a := l.a
	env := toolEnv{resolved: resolvedRanges(l.thread)}
	for _, p := range pending {
		began := a.Clock.Now()
		var content string
		if p.index >= maxToolCalls {
			content = errorResult(fail("invalid_input", "Too many tool calls in one reply.", "Make at most 4 calls per reply."))
		} else {
			var err error
			if content, err = a.runTool(ctx, env, p.call); err != nil {
				return err
			}
		}
		if err := l.save(ctx, store.StepToolResult, resultPayload{CallID: p.call.ID, Name: p.call.Name, Content: content}); err != nil {
			return err
		}
		a.Log.Info("tool step", "run", l.run.ID, "step", len(l.thread), "tool", p.call.Name,
			"status", resultStatus(content), "ms", a.Clock.Now().Sub(began).Milliseconds())
		if p.call.Name == "resolve_time" {
			env.resolved = resolvedRanges(l.thread)
		}
	}
	return nil
}

// resultStatus is "ok" or the error code of a tool result. It logs no content.
func resultStatus(content string) string {
	var r struct {
		Error *toolError `json:"error"`
	}
	if json.Unmarshal([]byte(content), &r) == nil && r.Error != nil {
		return r.Error.Code
	}
	return "ok"
}
