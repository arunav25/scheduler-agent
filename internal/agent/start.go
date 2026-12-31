package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/arunav25/scheduler-agent/internal/store"
)

// Typed refusals of StartRun and Decide. ErrRunBusy and ErrAlreadyHandled are
// declared next to the code that first used them.
var (
	// ErrUnconfirmed means the thread's approved change is not written yet.
	// Nothing was changed. Call Recover or Run to finish it.
	ErrUnconfirmed = errors.New("agent: approved change is not confirmed yet")
	// ErrDraftSuperseded means a newer message replaced the draft.
	ErrDraftSuperseded = errors.New("agent: draft was superseded")
)

// Started is a run, or a settled decision, that is ready to be driven. It holds
// the run lock until Drive or Release.
type Started struct {
	RunID string

	a      *Agent
	run    store.Run
	unlock func() // nil: another caller already drives the run
}

// Decision is the user's answer to a draft.
type Decision struct {
	Approve bool
	Hash    string // required to approve
	Reason  string // optional, for a rejection
}

// StartRun does the part of Run that can be refused: it saves the message and
// creates the run. It never writes to the calendar. If another caller takes
// the run lock first, the run is already driven and Drive returns ErrRunBusy.
func (a *Agent) StartRun(ctx context.Context, threadID, text string) (*Started, error) {
	b, err := json.Marshal(userPayload{Text: text})
	if err != nil {
		return nil, fmt.Errorf("agent: encode step: %w", err)
	}
	superseded := func(d store.Draft) json.RawMessage {
		return resultStep(d.CallID, map[string]string{"status": "superseded"})
	}
	run, _, err := a.Store.CreateRunWithMessage(ctx, threadID, store.StepUserMessage, b, superseded)
	if errors.Is(err, store.ErrUnsettled) {
		return nil, ErrUnconfirmed
	}
	if err != nil {
		return nil, fmt.Errorf("agent: create run: %w", err)
	}
	return a.hold(ctx, run)
}

func (a *Agent) hold(ctx context.Context, run store.Run) (*Started, error) {
	unlock, ok, err := a.Store.LockRun(ctx, run.ID)
	if err != nil {
		return nil, fmt.Errorf("agent: lock run: %w", err)
	}
	if !ok {
		unlock = nil
	}
	return &Started{RunID: run.ID, a: a, run: run, unlock: unlock}, nil
}

// Decide settles the user's decision on a draft and returns with the run lock
// held, so no message can supersede the draft before Drive continues the run.
// Of concurrent decisions one wins; the others get ErrAlreadyHandled or
// ErrDraftSuperseded. A wrong hash returns store.ErrHashMismatch.
func (a *Agent) Decide(ctx context.Context, draftID string, d Decision) (*Started, error) {
	dr, err := a.Store.Draft(ctx, draftID)
	if err != nil {
		return nil, fmt.Errorf("agent: decide: %w", err)
	}
	unlock, ok, err := a.Store.LockRun(ctx, dr.RunID)
	if err != nil {
		return nil, fmt.Errorf("agent: lock run: %w", err)
	}
	if !ok {
		if cur, err := a.Store.Draft(ctx, draftID); err == nil && cur.Status != store.ApprovalPending {
			return nil, handled(cur.Status)
		}
		return nil, ErrRunBusy
	}
	release := unlock
	defer func() {
		if release != nil {
			release()
		}
	}()

	if d.Approve {
		err = a.Store.Approve(ctx, draftID, d.Hash)
	} else {
		reason := clean(d.Reason, maxReason)
		err = a.Store.Settle(ctx, draftID, store.ApprovalRejected, "", reason,
			resultStep(dr.CallID, map[string]string{"status": "rejected", "reason": reason}))
	}
	if errors.Is(err, store.ErrConflict) {
		if cur, gerr := a.Store.Draft(ctx, draftID); gerr == nil {
			err = handled(cur.Status)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("agent: decide: %w", err)
	}
	a.Log.Info("draft decided", "run", dr.RunID, "draft", draftID, "approved", d.Approve)
	run, err := a.Store.Run(ctx, dr.RunID)
	if err != nil {
		return nil, fmt.Errorf("agent: load run: %w", err)
	}
	release = nil
	return &Started{RunID: run.ID, a: a, run: run, unlock: unlock}, nil
}

func handled(s store.ApprovalStatus) error {
	if s == store.ApprovalSuperseded {
		return ErrDraftSuperseded
	}
	return fmt.Errorf("%w: draft is %s", ErrAlreadyHandled, s)
}

// Drive runs the loop to its end and releases the lock. After Release it
// returns ErrRunBusy.
func (s *Started) Drive(ctx context.Context) (Outcome, error) {
	if s.unlock == nil {
		return Outcome{}, ErrRunBusy
	}
	defer s.Release()
	return s.a.driveLocked(ctx, s.run, "")
}

// Release gives up the run lock without driving. It is safe to call twice.
func (s *Started) Release() {
	if s.unlock != nil {
		s.unlock()
		s.unlock = nil
	}
}
