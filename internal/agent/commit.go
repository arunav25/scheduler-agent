package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/arunav25/scheduler-agent/internal/calendar"
	"github.com/arunav25/scheduler-agent/internal/store"
	"github.com/arunav25/scheduler-agent/internal/when"
)

// ErrAlreadyHandled means the draft was approved, rejected or settled by an
// earlier or a concurrent call. Nothing was changed by this one.
var ErrAlreadyHandled = errors.New("agent: draft already handled")

const notConfirmed = "Your change is approved, but the calendar has not confirmed it yet. I will finish it when the calendar can be reached."

// Failure codes of a draft. They go to the model as fixed texts.
var failMessages = map[string]string{
	"slot_taken":     "The time is no longer free.",
	"event_changed":  "The event changed after the draft was made.",
	"event_gone":     "The event no longer exists.",
	"in_the_past":    "The start time has passed.",
	"calendar_error": "The calendar refused the change.",
}

// commitResult is a settled draft.
type commitResult struct {
	status  store.ApprovalStatus // committed or failed
	code    string               // failure code
	eventID string
}

// note is the fixed text that tells the user about a settled change, in case
// the model cannot.
func (r commitResult) note() string {
	if r.status == store.ApprovalCommitted {
		return "The change was made."
	}
	return "The change was not made: " + failMessages[r.code]
}

func (r commitResult) content() map[string]string {
	if r.status == store.ApprovalCommitted {
		return map[string]string{"status": "committed", "event_id": r.eventID}
	}
	return map[string]string{"status": "failed", "code": r.code, "message": failMessages[r.code],
		"try_instead": "Tell the user and offer other options. A new draft needs a new approval."}
}

func resultStep(callID string, content any) json.RawMessage {
	b, _ := json.Marshal(resultPayload{CallID: callID, Name: "propose_change", Content: marshal(content)})
	return b
}

// Approve approves one exact draft and writes it. hash must equal the draft's
// hash, so a changed draft needs a new approval. Of concurrent calls, one
// wins; the others return ErrAlreadyHandled. ErrRunBusy means nothing changed. If the calendar does not confirm
// the write, the outcome is StatusPending and the draft is finished by Resume
// or Recover. Otherwise the run continues and its outcome is returned.
func (a *Agent) Approve(ctx context.Context, draftID, hash string) (Outcome, error) {
	d, err := a.Store.Draft(ctx, draftID)
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: approve: %w", err)
	}
	// Take the run lock first: a busy run means nothing was changed.
	unlock, ok, err := a.Store.LockRun(ctx, d.RunID)
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: lock run: %w", err)
	}
	if !ok {
		if cur, err := a.Store.Draft(ctx, draftID); err == nil && cur.Status != store.ApprovalPending {
			return Outcome{}, fmt.Errorf("%w: draft is %s", ErrAlreadyHandled, cur.Status)
		}
		return Outcome{}, ErrRunBusy
	}
	defer unlock()
	if err := a.Store.Approve(ctx, draftID, hash); err != nil {
		if errors.Is(err, store.ErrConflict) {
			err = fmt.Errorf("%w: %w", ErrAlreadyHandled, err)
		}
		return Outcome{}, fmt.Errorf("agent: approve: %w", err)
	}
	a.Log.Info("draft approved", "run", d.RunID, "draft", draftID)
	run, err := a.Store.Run(ctx, d.RunID)
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: load run: %w", err)
	}
	return a.driveLocked(ctx, run, "")
}

// Reject rejects a pending draft. The reason goes back to the model, and the
// run continues.
func (a *Agent) Reject(ctx context.Context, draftID, reason string) (Outcome, error) {
	d, err := a.Store.Draft(ctx, draftID)
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: reject: %w", err)
	}
	unlock, ok, err := a.Store.LockRun(ctx, d.RunID)
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: lock run: %w", err)
	}
	if !ok {
		return Outcome{}, ErrRunBusy
	}
	defer unlock()
	reason = clean(reason, maxReason)
	err = a.Store.Settle(ctx, draftID, store.ApprovalRejected, "", reason,
		resultStep(d.CallID, map[string]string{"status": "rejected", "reason": reason}))
	if errors.Is(err, store.ErrConflict) {
		return Outcome{}, fmt.Errorf("%w: %w", ErrAlreadyHandled, err)
	}
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: reject: %w", err)
	}
	a.Log.Info("draft rejected", "run", d.RunID, "draft", draftID)
	run, err := a.Store.Run(ctx, d.RunID)
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: load run: %w", err)
	}
	return a.driveLocked(ctx, run, "")
}

// Recover finishes every approved draft whose write was interrupted, for
// example by a crash. Call it at startup. It does not drive the runs: Resume
// does. A draft whose run is busy, or whose write is still unconfirmed, is
// left approved for the next call.
func (a *Agent) Recover(ctx context.Context) error {
	drafts, err := a.Store.ApprovedUncommitted(ctx)
	if err != nil {
		return fmt.Errorf("agent: recover: %w", err)
	}
	for _, d := range drafts {
		if err := a.recoverOne(ctx, d); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) recoverOne(ctx context.Context, d store.Draft) error {
	unlock, ok, err := a.Store.LockRun(ctx, d.RunID)
	if err != nil {
		return fmt.Errorf("agent: recover: lock run: %w", err)
	}
	if !ok {
		return nil
	}
	defer unlock()
	if _, err := a.commit(ctx, d); err != nil {
		return fmt.Errorf("agent: recover draft %s: %w", d.ID, err)
	}
	return nil
}

// commit writes an approved draft to the calendar. Only code calls it, and
// only for an approved draft: it is not a tool. The caller holds the run lock.
//
// It returns the settled result, or nil if the outcome is unknown: the
// calendar timed out or could not be reached on every try. The draft then
// stays approved. Every try starts with the key check, because a write that
// timed out may have been applied.
func (a *Agent) commit(ctx context.Context, d store.Draft) (*commitResult, error) {
	a.commitMu.Lock()
	defer a.commitMu.Unlock()
	var x details
	if err := json.Unmarshal(d.Details, &x); err != nil {
		return a.settle(ctx, d, commitResult{status: store.ApprovalFailed, code: "calendar_error"})
	}
	for try := 0; try < a.Limits.CommitAttempts; try++ {
		if try > 0 {
			if err := a.Sleep(ctx, time.Duration(try)*time.Second); err != nil {
				return nil, fmt.Errorf("agent: commit: %w", err)
			}
		}
		tctx, cancel := context.WithTimeout(ctx, a.Limits.CommitTimeout)
		res, err := a.commitOnce(tctx, d, x)
		cancel()
		if cerr := ctx.Err(); cerr != nil {
			return nil, fmt.Errorf("agent: commit: %w", cerr)
		}
		if err == nil {
			return a.settle(ctx, d, res)
		}
		a.Log.Info("commit not confirmed", "run", d.RunID, "draft", d.ID, "try", try+1)
	}
	return nil, nil
}

func (a *Agent) settle(ctx context.Context, d store.Draft, r commitResult) (*commitResult, error) {
	err := a.Store.Settle(ctx, d.ID, r.status, r.code, "", resultStep(d.CallID, r.content()))
	if err != nil && !errors.Is(err, store.ErrConflict) { // a conflict means it is settled
		return nil, fmt.Errorf("agent: settle draft: %w", err)
	}
	a.Log.Info("draft settled", "run", d.RunID, "draft", d.ID, "status", string(r.status), "code", r.code)
	return &r, nil
}

func failed(code string) commitResult { return commitResult{status: store.ApprovalFailed, code: code} }

// commitOnce is one try: key check, start in the future, event version, free
// time, write. A non-nil error means the outcome is unknown. Anything the
// calendar answers definitely is a result.
func (a *Agent) commitOnce(ctx context.Context, d store.Draft, x details) (commitResult, error) {
	key := d.IdempotencyKey
	if ev, ok, err := a.Calendar.Applied(ctx, key); err != nil {
		return commitResult{}, err
	} else if ok {
		return commitResult{status: store.ApprovalCommitted, eventID: ev.ID}, nil
	}
	start, _ := time.Parse(time.RFC3339, x.Start)
	end, _ := time.Parse(time.RFC3339, x.End)
	if d.Action != store.ActionCancel && !start.After(a.Clock.Now()) {
		return failed("in_the_past"), nil
	}
	if d.Action != store.ActionCreate {
		ev, err := a.Calendar.GetEvent(ctx, x.EventID)
		var nf calendar.NotFoundError
		switch {
		case errors.As(err, &nf):
			return failed("event_gone"), nil
		case err != nil:
			return commitResult{}, err
		case ev.Version != x.Version:
			return failed("event_changed"), nil
		}
	}
	if d.Action != store.ActionCancel {
		fb, err := a.Calendar.FreeBusy(ctx, append([]string{calendar.Me}, x.Attendees...), when.Range{Start: start, End: end, Zone: x.TZ})
		if err != nil {
			return commitResult{}, err
		}
		if busyBesides(fb, x.EventID) {
			return failed("slot_taken"), nil
		}
	}

	var ev calendar.Event
	var err error
	switch d.Action {
	case store.ActionCreate:
		ev, err = a.Calendar.Create(ctx, key, calendar.Event{Title: x.Title, Start: start, End: end, Zone: x.TZ, Attendees: x.Attendees})
	case store.ActionMove:
		ev, err = a.Calendar.Move(ctx, key, x.EventID, x.Version, start, end)
	case store.ActionCancel:
		err = a.Calendar.Cancel(ctx, key, x.EventID, x.Version)
		ev.ID = x.EventID
	}
	var conflict calendar.ConflictError
	var nf calendar.NotFoundError
	var inv calendar.InvalidError
	switch {
	case err == nil:
		return commitResult{status: store.ApprovalCommitted, eventID: ev.ID}, nil
	case errors.As(err, &conflict):
		return failed("event_changed"), nil
	case errors.As(err, &nf):
		return failed("event_gone"), nil
	case errors.As(err, &inv):
		return failed("calendar_error"), nil
	}
	return commitResult{}, err
}

// sleep waits for d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
