package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arunav25/scheduler-agent/internal/clock"
	"github.com/arunav25/scheduler-agent/internal/store/db"
)

// Typed errors. Callers match them with errors.Is. Messages carry ids at most,
// never payloads or draft details.
var (
	ErrNotFound        = errors.New("store: not found")
	ErrConflict        = errors.New("store: state conflict")
	ErrHashMismatch    = errors.New("store: draft hash does not match")
	ErrActiveRunExists = errors.New("store: thread already has an active run")
	ErrInvalid         = errors.New("store: invalid input")
	ErrUnsettled       = errors.New("store: draft approved, not settled")
)

// RunStatus is the state of a run.
type RunStatus string

const (
	RunRunning         RunStatus = "running"
	RunWaitingApproval RunStatus = "waiting_approval"
	RunCompleted       RunStatus = "completed"
	RunFailed          RunStatus = "failed"
)

// Active reports whether the run is running or waiting for approval.
func (s RunStatus) Active() bool { return s == RunRunning || s == RunWaitingApproval }

// StepKind says what a run step records. User and assistant messages are steps.
type StepKind string

const (
	StepUserMessage      StepKind = "user_message"
	StepAssistantMessage StepKind = "assistant_message"
	StepModelReply       StepKind = "model_reply"
	StepToolCall         StepKind = "tool_call"
	StepToolResult       StepKind = "tool_result"
)

func (k StepKind) valid() bool {
	switch k {
	case StepUserMessage, StepAssistantMessage, StepModelReply, StepToolCall, StepToolResult:
		return true
	}
	return false
}

// Run is one pass of the agent over a thread.
type Run struct {
	ID, ThreadID         string
	Status               RunStatus
	Error                string
	CreatedAt, UpdatedAt time.Time
}

// Step is one saved item of a run. ID is global and increases with insertion.
type Step struct {
	ID        int64
	RunID     string
	Seq       int32
	Kind      StepKind
	Payload   json.RawMessage
	CreatedAt time.Time
}

// Store is the persistence API. Postgres enforces the invariants.
type Store struct {
	pool   *pgxpool.Pool
	q      *db.Queries
	clk    clock.Clock
	newKey func() (string, error) // replaced in tests only

	// OnChange, if set before first use, is called after every committed step
	// or run-state write. It must not block.
	OnChange func()
}

func (s *Store) changed() {
	if s.OnChange != nil {
		s.OnChange()
	}
}

// New returns a Store on an open pool. The caller closes the pool.
func New(pool *pgxpool.Pool, clk clock.Clock) *Store {
	return &Store{pool: pool, q: db.New(pool), clk: clk, newKey: randomKey}
}

// inTx runs fn in a transaction. It rolls back on error and on panic.
func (s *Store) inTx(ctx context.Context, fn func(*db.Queries) error) (err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()
	if err = fn(s.q.WithTx(tx)); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return mapErr("commit", err)
	}
	s.changed()
	return nil
}

// mapErr turns driver errors into typed errors.
func mapErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("store: %s: %w", op, ErrNotFound)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "23505" && pgErr.ConstraintName == "runs_one_active_per_thread":
			return fmt.Errorf("store: %s: %w", op, ErrActiveRunExists)
		case pgErr.Code == "23505":
			return fmt.Errorf("store: %s: %w", op, ErrConflict)
		case pgErr.Code == "23503":
			return fmt.Errorf("store: %s: %w", op, ErrNotFound)
		case pgErr.Code == "22P02": // malformed uuid
			return fmt.Errorf("store: %s: %w", op, ErrNotFound)
		}
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalid) ||
		errors.Is(err, ErrHashMismatch) || errors.Is(err, ErrActiveRunExists) {
		return err
	}
	return fmt.Errorf("store: %s: %w", op, err)
}

func toRun(r db.Run) Run {
	return Run{ID: r.ID, ThreadID: r.ThreadID, Status: RunStatus(r.Status), Error: r.Error,
		CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC()}
}

func toStep(r db.RunStep) Step {
	return Step{ID: r.ID.Int64, RunID: r.RunID, Seq: r.Seq, Kind: StepKind(r.Kind),
		Payload: json.RawMessage(r.Payload), CreatedAt: r.CreatedAt.UTC()}
}

// CreateThread inserts a thread and returns its id.
func (s *Store) CreateThread(ctx context.Context) (string, error) {
	id, err := s.q.CreateThread(ctx, s.clk.Now())
	return id, mapErr("create thread", err)
}

// DeleteThread removes a thread and everything under it. It returns
// ErrConflict while the thread has an active run.
func (s *Store) DeleteThread(ctx context.Context, id string) error {
	n, err := s.q.DeleteThreadIfIdle(ctx, id)
	if err != nil {
		return mapErr("delete thread", err)
	}
	if n == 1 {
		return nil
	}
	ok, err := s.q.ThreadExists(ctx, id)
	if err != nil {
		return mapErr("delete thread", err)
	}
	if !ok {
		return fmt.Errorf("store: delete thread %s: %w", id, ErrNotFound)
	}
	return fmt.Errorf("store: delete thread %s: active run: %w", id, ErrConflict)
}

// CreateRun starts a run on a thread. It returns ErrActiveRunExists when the
// thread already has an active run.
func (s *Store) CreateRun(ctx context.Context, threadID string) (Run, error) {
	r, err := s.q.InsertRun(ctx, db.InsertRunParams{ThreadID: threadID, CreatedAt: s.clk.Now()})
	if err != nil {
		return Run{}, mapErr("create run", err)
	}
	return toRun(r), nil
}

// CreateRunWithMessage starts a run and saves its first step in one
// transaction, so a crash never leaves an active run with no steps. It
// returns ErrActiveRunExists when the thread already has an active run.
//
// A thread whose run waits on a pending draft is not busy: the draft is
// superseded, its tool result is saved, and the old run is completed, all in
// the same transaction. superseded builds that tool result from the draft. If
// the draft is approved and not settled, it returns ErrUnsettled.
func (s *Store) CreateRunWithMessage(ctx context.Context, threadID string, kind StepKind, payload json.RawMessage, superseded func(Draft) json.RawMessage) (Run, Step, error) {
	if !kind.valid() || !json.Valid(payload) {
		return Run{}, Step{}, fmt.Errorf("store: create run: %w", ErrInvalid)
	}
	var run Run
	var step Step
	err := s.inTx(ctx, func(q *db.Queries) error {
		now := s.clk.Now()
		if old, err := q.GetActiveRun(ctx, threadID); err == nil && RunStatus(old.Status) == RunWaitingApproval {
			if err := s.supersedeOpen(ctx, q, now, old, superseded); err != nil {
				return err
			}
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return mapErr("create run", err)
		}
		r, err := q.InsertRun(ctx, db.InsertRunParams{ThreadID: threadID, CreatedAt: now})
		if err != nil {
			return mapErr("create run", err)
		}
		row, err := q.InsertStep(ctx, db.InsertStepParams{RunID: r.ID, Seq: 1, Kind: string(kind), Payload: payload, CreatedAt: now})
		if err != nil {
			return mapErr("create run", err)
		}
		run, step = toRun(r), toStep(row)
		return nil
	})
	return run, step, err
}

// supersedeOpen settles the pending draft of a waiting run and completes it.
func (s *Store) supersedeOpen(ctx context.Context, q *db.Queries, now time.Time, old db.Run, superseded func(Draft) json.RawMessage) error {
	d, err := q.GetOpenApproval(ctx, old.ID)
	if err != nil {
		return mapErr("create run", err)
	}
	if ApprovalStatus(d.Status) == ApprovalApproved {
		return fmt.Errorf("store: run %s: %w", old.ID, ErrUnsettled)
	}
	if superseded == nil {
		return fmt.Errorf("store: create run: %w", ErrInvalid)
	}
	if err := settle(ctx, q, now, d, ApprovalPending, ApprovalSuperseded, "", "", superseded(toDraft(d))); err != nil {
		// An approval that landed after the read above is not a conflict.
		if cur, gerr := q.GetApproval(ctx, d.ID); errors.Is(err, ErrConflict) && gerr == nil && ApprovalStatus(cur.Status) == ApprovalApproved {
			return fmt.Errorf("store: run %s: %w", old.ID, ErrUnsettled)
		}
		return err
	}
	return mapErr("create run", q.SetRunStatus(ctx, db.SetRunStatusParams{ID: old.ID, Status: string(RunCompleted), UpdatedAt: now}))
}

// Run returns one run, or ErrNotFound.
func (s *Store) Run(ctx context.Context, id string) (Run, error) {
	r, err := s.q.GetRun(ctx, id)
	if err != nil {
		return Run{}, mapErr("run", err)
	}
	return toRun(r), nil
}

// ActiveRun returns the thread's running or waiting run, or ErrNotFound.
func (s *Store) ActiveRun(ctx context.Context, threadID string) (Run, error) {
	r, err := s.q.GetActiveRun(ctx, threadID)
	if err != nil {
		return Run{}, mapErr("active run", err)
	}
	return toRun(r), nil
}

// lockActive locks the run row and requires it to be active.
func lockActive(ctx context.Context, q *db.Queries, runID string) (db.Run, error) {
	r, err := q.GetRunForUpdate(ctx, runID)
	if err != nil {
		return db.Run{}, mapErr("lock run", err)
	}
	if !RunStatus(r.Status).Active() {
		return db.Run{}, fmt.Errorf("store: run %s is %s: %w", runID, r.Status, ErrConflict)
	}
	return r, nil
}

// AppendStep saves the next step of an active run and sets the run's status to
// next in the same transaction. next must be running or waiting_approval and
// must agree with the drafts: waiting_approval needs an open draft (pending or
// approved), running needs none. Use CompleteRun or FailRun to end a run.
func (s *Store) AppendStep(ctx context.Context, runID string, kind StepKind, payload json.RawMessage, next RunStatus) (Step, error) {
	if !kind.valid() || !next.Active() || !json.Valid(payload) {
		return Step{}, fmt.Errorf("store: append step: %w", ErrInvalid)
	}
	var out Step
	err := s.inTx(ctx, func(q *db.Queries) error {
		r, err := lockActive(ctx, q, runID)
		if err != nil {
			return err
		}
		_, perr := q.GetOpenApproval(ctx, runID)
		if perr != nil && !errors.Is(perr, pgx.ErrNoRows) {
			return mapErr("append step", perr)
		}
		hasOpen := perr == nil
		if hasOpen != (next == RunWaitingApproval) {
			return fmt.Errorf("store: run %s: status %s does not match its drafts: %w", runID, next, ErrConflict)
		}
		seq, err := q.NextStepSeq(ctx, runID)
		if err != nil {
			return mapErr("append step", err)
		}
		now := s.clk.Now()
		row, err := q.InsertStep(ctx, db.InsertStepParams{RunID: runID, Seq: seq, Kind: string(kind), Payload: payload, CreatedAt: now})
		if err != nil {
			return mapErr("append step", err)
		}
		if RunStatus(r.Status) != next {
			if err := q.SetRunStatus(ctx, db.SetRunStatusParams{ID: runID, Status: string(next), UpdatedAt: now}); err != nil {
				return mapErr("append step", err)
			}
		}
		out = toStep(row)
		return nil
	})
	return out, err
}

// CompleteRun ends an active run as completed.
func (s *Store) CompleteRun(ctx context.Context, runID string) error {
	return s.endRun(ctx, runID, RunCompleted, "", nil)
}

// FailRun ends an active run as failed and records the reason.
func (s *Store) FailRun(ctx context.Context, runID, reason string) error {
	return s.endRun(ctx, runID, RunFailed, reason, nil)
}

// FinishRun ends an active run like CompleteRun or FailRun and saves note, if
// not nil, as an assistant_message step in the same transaction. The note is
// the fixed text the user must be able to read after the call has returned.
func (s *Store) FinishRun(ctx context.Context, runID string, to RunStatus, reason string, note json.RawMessage) error {
	if to.Active() || (note != nil && !json.Valid(note)) {
		return fmt.Errorf("store: finish run: %w", ErrInvalid)
	}
	return s.endRun(ctx, runID, to, reason, note)
}

// endRun closes a pending draft with the run. It refuses while a draft is
// approved and not yet committed or failed.
func (s *Store) endRun(ctx context.Context, runID string, to RunStatus, reason string, note json.RawMessage) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		if _, err := lockActive(ctx, q, runID); err != nil {
			return err
		}
		approved, err := q.HasApprovedApproval(ctx, runID)
		if err != nil {
			return mapErr("end run", err)
		}
		if approved {
			return fmt.Errorf("store: run %s has an approved draft: %w", runID, ErrConflict)
		}
		now := s.clk.Now()
		if _, err := q.SupersedePending(ctx, db.SupersedePendingParams{RunID: runID, DecidedAt: &now}); err != nil {
			return mapErr("end run", err)
		}
		if note != nil {
			seq, err := q.NextStepSeq(ctx, runID)
			if err != nil {
				return mapErr("end run", err)
			}
			if _, err := q.InsertStep(ctx, db.InsertStepParams{RunID: runID, Seq: seq, Kind: string(StepAssistantMessage), Payload: note, CreatedAt: now}); err != nil {
				return mapErr("end run", err)
			}
		}
		return mapErr("end run", q.SetRunStatus(ctx, db.SetRunStatusParams{ID: runID, Status: string(to), Error: reason, UpdatedAt: now}))
	})
}

// Steps returns a run's steps in seq order. Payloads read back byte for byte.
func (s *Store) Steps(ctx context.Context, runID string) ([]Step, error) {
	rows, err := s.q.ListSteps(ctx, runID)
	if err != nil {
		return nil, mapErr("steps", err)
	}
	return toSteps(rows), nil
}

// ThreadSteps returns the steps of all runs of a thread in insertion order.
func (s *Store) ThreadSteps(ctx context.Context, threadID string) ([]Step, error) {
	rows, err := s.q.ListThreadSteps(ctx, threadID)
	if err != nil {
		return nil, mapErr("thread steps", err)
	}
	return toSteps(rows), nil
}

func toSteps(rows []db.RunStep) []Step {
	out := make([]Step, len(rows))
	for i, r := range rows {
		out[i] = toStep(r)
	}
	return out
}

// lockKeyspace is the first key of the two-int advisory lock. Single-bigint
// locks, such as the migration lock, live in a separate key space.
const lockKeyspace int32 = 0x5c4ed

// LockRun takes a session lock so that one process drives a run. A second
// caller gets ok=false. A crash releases the lock, because it is tied to a
// dedicated connection. Two run ids may share a hash and then exclude each
// other, which is safe. Call unlock when done.
func (s *Store) LockRun(ctx context.Context, runID string) (unlock func(), ok bool, err error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, false, mapErr("lock run", err)
	}
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1, hashtext($2))`, lockKeyspace, runID).Scan(&got); err != nil {
		conn.Release()
		return nil, false, mapErr("lock run", err)
	}
	if !got {
		conn.Release()
		return func() {}, false, nil
	}
	return func() {
		bg := context.WithoutCancel(ctx)
		var released bool
		if err := conn.QueryRow(bg, `SELECT pg_advisory_unlock($1, hashtext($2))`, lockKeyspace, runID).Scan(&released); err != nil || !released {
			// Closing the connection drops the lock.
			_ = conn.Hijack().Close(bg)
			return
		}
		conn.Release()
	}, true, nil
}

// RunningRuns lists the runs in status running, oldest first. After a restart
// these are the runs nobody drives.
func (s *Store) RunningRuns(ctx context.Context) ([]Run, error) {
	rows, err := s.q.ListRunningRuns(ctx)
	if err != nil {
		return nil, mapErr("running runs", err)
	}
	out := make([]Run, len(rows))
	for i, r := range rows {
		out[i] = toRun(r)
	}
	return out, nil
}

// LastRun returns the run of a thread that saved the newest step, or
// ErrNotFound. Every run saves a first step when it is created.
func (s *Store) LastRun(ctx context.Context, threadID string) (Run, error) {
	r, err := s.q.GetLastRun(ctx, threadID)
	if err != nil {
		return Run{}, mapErr("last run", err)
	}
	return toRun(r), nil
}

// Thread returns ErrNotFound unless the thread exists.
func (s *Store) Thread(ctx context.Context, id string) error {
	ok, err := s.q.ThreadExists(ctx, id)
	if err != nil {
		return mapErr("thread", err)
	}
	if !ok {
		return fmt.Errorf("store: thread %s: %w", id, ErrNotFound)
	}
	return nil
}

// StepsAfter returns the thread's steps with an id above afterID, in id order.
func (s *Store) StepsAfter(ctx context.Context, threadID string, afterID int64) ([]Step, error) {
	rows, err := s.q.ListThreadStepsAfter(ctx, db.ListThreadStepsAfterParams{ThreadID: threadID, ID: pgtype.Int8{Int64: afterID, Valid: true}})
	if err != nil {
		return nil, mapErr("steps after", err)
	}
	return toSteps(rows), nil
}
