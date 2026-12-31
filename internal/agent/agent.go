// Package agent runs the tool-calling loop. The model decides what to do;
// the tools decide what is true. Every model reply and every tool result is
// saved as a step as soon as it exists, so an interrupted run resumes
// without repeating a saved step.
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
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
	MaxTokens    int           // input plus output tokens per run; default 200,000
	MaxOutput    int           // output tokens per model call; default 16,000 (thinking counts)
	ModelTimeout time.Duration // per model call; default 120s
	ToolTimeout  time.Duration // per tool call; default 10s

	CommitAttempts int           // tries to write one approved draft; default 3
	CommitTimeout  time.Duration // per try; default 10s
}

// Status tells how a run ended.
type Status string

const (
	StatusDone    Status = "done"             // the model answered, or asked the user a question
	StatusLimit   Status = "limit"            // the step or token limit was reached
	StatusTimeout Status = "timeout"          // a model call timed out
	StatusError   Status = "error"            // a model call failed
	StatusWaiting Status = "waiting_approval" // a draft waits for the user; see Outcome.Draft
	StatusPending Status = "not_confirmed"    // approved, but the calendar did not confirm the write yet
)

// Outcome is the result of a run. Answer is the model's text, or a fixed
// message that says why the run stopped.
type Outcome struct {
	RunID  string
	Status Status
	Answer string
	Draft  *Proposal // set when Status is StatusWaiting
}

// Agent runs scheduling conversations. Build it with New.
type Agent struct {
	Model    llm.Model
	Calendar calendar.Calendar
	Clock    clock.Clock
	Store    *store.Store
	Log      *slog.Logger // nil discards logs
	Limits   Limits
	// Sleep waits between commit tries. Nil waits on a timer. Tests set it.
	Sleep func(ctx context.Context, d time.Duration) error

	// Settings. Empty or invalid values fall back to the defaults, with one
	// warning that does not name the value.
	Zone      string // IANA name
	WorkHours string // HH:MM-HH:MM
	WorkDays  string // for example mon-fri

	zone        string
	loc         *time.Location
	workStart   int
	workEnd     int
	workDays    []time.Weekday
	tools       map[string]tool
	commitMu    *sync.Mutex // one commit at a time, from the recheck to the write
	unconfirmed *sync.Map   // run ids whose approved draft failed every try; see ThreadState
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
	def(&a.Limits.MaxTokens, 200000)
	def(&a.Limits.MaxOutput, 16000)
	if a.Limits.ModelTimeout <= 0 {
		a.Limits.ModelTimeout = 120 * time.Second
	}
	if a.Limits.ToolTimeout <= 0 {
		a.Limits.ToolTimeout = 10 * time.Second
	}
	def(&a.Limits.CommitAttempts, 3)
	if a.Limits.CommitTimeout <= 0 {
		a.Limits.CommitTimeout = 10 * time.Second
	}
	if a.Sleep == nil {
		a.Sleep = sleep
	}
	a.commitMu = &sync.Mutex{}
	a.unconfirmed = &sync.Map{}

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
		// Raw is opaque provider data, replayed only within the run. It is never
		// shown or logged. Key says which prompt and tools it belongs to.
		Raw json.RawMessage `json:"raw,omitempty"`
		Key string          `json:"key,omitempty"`
	}
	resultPayload struct {
		CallID  string `json:"call_id"`
		Name    string `json:"name"`
		Content string `json:"content"`
	}
)

// Run starts a run for one user message on a thread and drives it to the end.
// A question to the user is an ordinary answer: the reply starts the next run.
// A draft that waits for approval is superseded by the new message. A draft
// that is approved and not yet written is finished first.
func (a *Agent) Run(ctx context.Context, threadID, text string) (Outcome, error) {
	st, err := a.StartRun(ctx, threadID, text)
	if errors.Is(err, ErrUnconfirmed) {
		if err := a.finishApproved(ctx, threadID); err != nil {
			return Outcome{}, err
		}
		if st, err = a.StartRun(ctx, threadID, text); errors.Is(err, ErrUnconfirmed) {
			return Outcome{Status: StatusPending, Answer: notConfirmed + " Please send your message again later."}, nil
		}
	}
	if err != nil {
		return Outcome{}, err
	}
	return st.Drive(ctx)
}

// finishApproved writes the thread's approved draft and ends its run, so a new
// run can start. If the write is still unconfirmed, the draft stays approved.
func (a *Agent) finishApproved(ctx context.Context, threadID string) error {
	run, err := a.Store.ActiveRun(ctx, threadID)
	if err != nil {
		return fmt.Errorf("agent: active run: %w", err)
	}
	unlock, ok, err := a.Store.LockRun(ctx, run.ID)
	if err != nil {
		return fmt.Errorf("agent: lock run: %w", err)
	}
	if !ok {
		return ErrRunBusy
	}
	defer unlock()
	d, err := a.Store.OpenDraft(ctx, run.ID)
	if err != nil || d.Status != store.ApprovalApproved {
		return nil // settled by someone else; the caller tries again
	}
	res, err := a.commit(ctx, d)
	if err != nil || res == nil {
		return err
	}
	if err := a.Store.CompleteRun(ctx, run.ID); err != nil && !errors.Is(err, store.ErrConflict) {
		return fmt.Errorf("agent: complete run: %w", err)
	}
	return nil
}

// Resume continues an interrupted run. It sends no saved reply to the model
// again and runs no tool whose result is saved. A run that waits for approval
// returns its draft again, or finishes the approved write first.
func (a *Agent) Resume(ctx context.Context, run store.Run) (Outcome, error) {
	return a.drive(ctx, run)
}

// loop holds the saved steps of the thread while a run is driven.
type loop struct {
	a      *Agent
	run    store.Run
	thread []store.Step
	note   string // fixed text about a change settled just before this drive
}

func (a *Agent) drive(ctx context.Context, run store.Run) (Outcome, error) {
	if !run.Status.Active() {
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
	return a.driveLocked(ctx, run, "")
}

// replyFailed follows a note about a settled change. It must not invite a
// retry, which would book the change twice.
const replyFailed = "That change is finished. Only my reply failed, so do not ask for it again."

// driveLocked drives a run whose lock the caller holds. note is a fixed text
// about a change that was just settled. If the run then ends with no answer
// from the model, the user still gets the note.
func (a *Agent) driveLocked(ctx context.Context, run store.Run, note string) (Outcome, error) {
	out, err := a.driveRun(ctx, run, note)
	if note != "" && err != nil && ctx.Err() == nil {
		a.Log.Warn("run failed after a settled change", "run", run.ID)
		return Outcome{RunID: run.ID, Status: StatusError, Answer: note + " " + replyFailed}, nil
	}
	return out, err
}

// withNote puts the note about a settled change in front of a fixed stop text.
func withNote(st Status, note, msg string) string {
	switch {
	case note == "":
		return msg
	case st == StatusError || st == StatusTimeout:
		return note + " " + replyFailed
	}
	return note + " " + msg
}

func (a *Agent) driveRun(ctx context.Context, run store.Run, note string) (Outcome, error) {
	if run.Status == store.RunWaitingApproval {
		d, err := a.Store.OpenDraft(ctx, run.ID)
		if err != nil {
			return Outcome{}, fmt.Errorf("agent: open draft: %w", err)
		}
		if d.Status == store.ApprovalPending {
			return Outcome{RunID: run.ID, Status: StatusWaiting, Draft: a.proposal(d)}, nil
		}
		res, err := a.commit(ctx, d)
		if err != nil {
			return Outcome{}, err
		}
		if res == nil {
			return Outcome{RunID: run.ID, Status: StatusPending, Answer: notConfirmed}, nil
		}
		if run, err = a.Store.Run(ctx, run.ID); err != nil { // settling set it running
			return Outcome{}, fmt.Errorf("agent: load run: %w", err)
		}
		return a.driveLocked(ctx, run, res.note())
	}
	if run.Status != store.RunRunning {
		return Outcome{}, fmt.Errorf("agent: run %s is %s: %w", run.ID, run.Status, store.ErrConflict)
	}
	steps, err := a.Store.ThreadSteps(ctx, run.ThreadID)
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: load steps: %w", err)
	}
	l := &loop{a: a, run: run, thread: steps, note: note}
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
		if r := own.reply; r != nil {
			stop := effectiveStop(r)
			switch {
			case stop == llm.StopMaxTokens:
				return l.stop(ctx, StatusError, "I stopped because my reply was cut off by the output limit. Please try a simpler request.")
			case stop == llm.StopRefusal:
				return l.stop(ctx, StatusError, "I stopped because the model declined to answer this request. Please rephrase or try something else.")
			case stop == llm.StopUnknown:
				return l.stop(ctx, StatusError, "I stopped because the model ended its reply in a way I do not handle. Please try again.")
			case strings.TrimSpace(r.Text) == "" && (len(r.ToolCalls) == 0 || stop == llm.StopEndTurn):
				return l.stop(ctx, StatusError, "I stopped because the model gave an empty reply. Please try again.")
			case len(r.ToolCalls) == 0 || stop == llm.StopEndTurn: // the answer is saved; no tool runs
				if err := a.Store.CompleteRun(ctx, l.run.ID); err != nil && !errors.Is(err, store.ErrConflict) {
					return Outcome{}, fmt.Errorf("agent: complete run: %w", err)
				}
				return Outcome{RunID: l.run.ID, Status: StatusDone, Answer: r.Text}, nil
			}
		}
		if pending := own.pending(); len(pending) > 0 {
			paused, err := l.runTools(ctx, pending)
			if err != nil {
				return Outcome{}, err
			}
			if paused {
				d, err := a.Store.OpenDraft(ctx, l.run.ID)
				if err != nil {
					return Outcome{}, fmt.Errorf("agent: open draft: %w", err)
				}
				return Outcome{RunID: l.run.ID, Status: StatusWaiting, Answer: own.reply.Text, Draft: a.proposal(d)}, nil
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
	msg = withNote(st, l.note, msg)
	note, _ := json.Marshal(struct {
		Text  string `json:"text"`
		Fixed bool   `json:"fixed"`
	}{msg, true})
	if err := l.a.Store.FinishRun(ctx, l.run.ID, store.RunFailed, msg, note); err != nil {
		return Outcome{}, fmt.Errorf("agent: fail run: %w", err)
	}
	l.a.Log.Info("run stopped", "run", l.run.ID, "status", string(st))
	return Outcome{RunID: l.run.ID, Status: st, Answer: msg}, nil
}

// callModel sends the history to the model and saves the reply. done is true
// when the run ended.
func (l *loop) callModel(ctx context.Context) (out Outcome, done bool, err error) {
	a := l.a
	system, tools := a.systemPrompt(), a.toolDefs()
	key := replayKey(a.Model.Name(), system, tools)
	msgs, err := buildMessages(l.thread, l.run.ID, a.loc, key)
	if err != nil {
		out, err = l.stop(ctx, StatusError, "I stopped because the saved conversation could not be read. Please start again.")
		return out, true, err
	}
	mctx, cancel := context.WithTimeout(ctx, a.Limits.ModelTimeout)
	defer cancel()
	began := a.Clock.Now()
	resp, merr := a.Model.Complete(mctx, llm.Request{
		System: system, Messages: msgs, Tools: tools, MaxTokens: a.Limits.MaxOutput,
	})
	if merr != nil {
		if ctx.Err() != nil { // shutdown: leave the run for Resume
			return Outcome{}, true, fmt.Errorf("agent: model call: %w", ctx.Err())
		}
		a.Log.Info("model call failed", "run", l.run.ID, "model", true, "status", "error", "ms", a.Clock.Now().Sub(began).Milliseconds())
		var le *llm.Error
		switch {
		case errors.Is(merr, context.DeadlineExceeded):
			out, err = l.stop(ctx, StatusTimeout, "I stopped because the model took too long to answer. Please try again.")
		case errors.As(merr, &le): // kind, status and request id only: never a body
			a.Log.Info("model call error", "run", l.run.ID, "kind", string(le.Kind), "status", le.Status, "request_id", le.RequestID)
			out, err = l.stop(ctx, StatusError, le.UserMessage())
		default:
			out, err = l.stop(ctx, StatusError, "I stopped because the model call failed. Please try again.")
		}
		return out, true, err
	}
	reply := resp.Message
	if err := l.save(ctx, store.StepModelReply, replyPayload{Text: reply.Text, ToolCalls: reply.ToolCalls, Usage: resp.Usage, Stop: resp.Stop,
		Raw: reply.Raw, Key: key}); err != nil {
		return Outcome{}, true, err
	}
	if resp.Stop == llm.StopUnknown {
		a.Log.Warn("model stop reason not handled", "run", l.run.ID, "stop_raw", resp.StopRaw)
	}
	a.Log.Info("model step", "run", l.run.ID, "step", len(l.thread), "model", true, "status", "ok",
		"ms", a.Clock.Now().Sub(began).Milliseconds(), "tokens", resp.Usage.Total())
	return Outcome{}, false, nil
}

// runTools runs the calls that have no saved result and saves each result at
// once. Calls beyond the per-reply cap get an error result. A propose_change
// call runs last: its draft pauses the run, and its result is saved when the
// draft is settled. paused is true when a draft was saved.
func (l *loop) runTools(ctx context.Context, pending []indexedCall) (paused bool, err error) {
	a := l.a
	resolved, proposable, _ := threadFacts(l.thread, l.run.ID)
	env := toolEnv{resolved: resolved, proposable: proposable}
	var proposals []indexedCall
	for _, p := range pending {
		began := a.Clock.Now()
		var content string
		switch {
		case p.index >= maxToolCalls:
			content = errorResult(fail("invalid_input", "Too many tool calls in one reply.", "Make at most 4 calls per reply."))
		case p.call.Name == "propose_change":
			proposals = append(proposals, p)
			continue
		default:
			if content, err = a.runTool(ctx, env, p.call); err != nil {
				return false, err
			}
		}
		if err := l.saveResult(ctx, p.call, content, began); err != nil {
			return false, err
		}
		if p.call.Name == "resolve_time" {
			env.resolved, env.proposable, _ = threadFacts(l.thread, l.run.ID)
		}
	}
	if len(proposals) == 0 {
		return false, nil
	}
	// The first proposal in the reply wins. The others are answered now,
	// because the run cannot save a result while its draft waits.
	for _, p := range proposals[1:] {
		content := errorResult(fail("one_change_at_a_time", "Only one change can wait for approval.", "Propose the other change after this one is settled."))
		if err := l.saveResult(ctx, p.call, content, a.Clock.Now()); err != nil {
			return false, err
		}
	}
	return l.propose(ctx, proposals[0])
}

func (l *loop) saveResult(ctx context.Context, c llm.ToolCall, content string, began time.Time) error {
	if err := l.save(ctx, store.StepToolResult, resultPayload{CallID: c.ID, Name: c.Name, Content: content}); err != nil {
		return err
	}
	l.a.Log.Info("tool step", "run", l.run.ID, "step", len(l.thread), "tool", c.Name,
		"status", resultStatus(content), "ms", l.a.Clock.Now().Sub(began).Milliseconds())
	return nil
}

// propose validates one propose_change call. A valid call saves a draft and
// pauses the run; an invalid one gets an error result and the run goes on.
func (l *loop) propose(ctx context.Context, p indexedCall) (bool, error) {
	a := l.a
	began := a.Clock.Now()
	resolved, proposable, starts := threadFacts(l.thread, l.run.ID)
	env := toolEnv{resolved: resolved, proposable: proposable, slotStarts: starts}
	tctx, cancel := context.WithTimeout(ctx, a.Limits.ToolTimeout)
	defer cancel()
	out, terr := a.tools[p.call.Name].handle(tctx, env, p.call.Input)
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("agent: tool %s: %w", p.call.Name, err)
	}
	var content string
	switch {
	case tctx.Err() != nil:
		content = errorResult(fail("tool_timeout", "The tool took too long.", "Try once more, or tell the user it is not available now."))
	case terr != nil:
		content = errorResult(terr)
	default:
		spec := out.(draftSpec)
		raw, err := json.Marshal(spec.details)
		if err != nil {
			return false, fmt.Errorf("agent: encode draft: %w", err)
		}
		d, err := a.Store.CreateDraft(ctx, l.run.ID, p.call.ID, spec.action, raw)
		if err != nil {
			return false, fmt.Errorf("agent: save draft: %w", err)
		}
		a.Log.Info("draft saved", "run", l.run.ID, "draft", d.ID, "action", string(d.Action),
			"ms", a.Clock.Now().Sub(began).Milliseconds())
		return true, nil
	}
	return false, l.saveResult(ctx, p.call, content, began)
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

// effectiveStop is the stop reason of a saved reply. Rows saved before the
// field existed have none.
func effectiveStop(r *replyPayload) llm.StopReason {
	switch {
	case r.Stop != "":
		return r.Stop
	case len(r.ToolCalls) > 0:
		return llm.StopToolUse
	}
	return llm.StopEndTurn
}

// replayKey names the model, system prompt and tools a reply was made with.
// A provider rejects replayed reasoning when any of them changed.
func replayKey(model, system string, tools []llm.ToolDef) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	_ = enc.Encode(model)
	_ = enc.Encode(system)
	for _, t := range tools {
		_ = enc.Encode(t.Name)
		_ = enc.Encode(t.Description)
		_, _ = h.Write(t.Schema)
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}
