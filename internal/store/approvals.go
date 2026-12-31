package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/arunav25/scheduler-agent/internal/store/db"
)

// Action is the calendar change a draft asks for.
type Action string

const (
	ActionCreate Action = "create"
	ActionMove   Action = "move"
	ActionCancel Action = "cancel"
)

// ApprovalStatus is the state of a draft. Legal moves: pending to approved,
// rejected or superseded; approved to committed or failed.
type ApprovalStatus string

const (
	ApprovalPending    ApprovalStatus = "pending"
	ApprovalApproved   ApprovalStatus = "approved"
	ApprovalRejected   ApprovalStatus = "rejected"
	ApprovalSuperseded ApprovalStatus = "superseded"
	ApprovalCommitted  ApprovalStatus = "committed"
	ApprovalFailed     ApprovalStatus = "failed"
)

// Draft is one exact proposed change. Action, Details and Hash never change
// after insert. Details is the canonical JSON form.
type Draft struct {
	ID, RunID      string
	Action         Action
	Details        json.RawMessage
	Hash           string
	IdempotencyKey string
	Status         ApprovalStatus
	SupersededBy   *string
	CreatedAt      time.Time
	DecidedAt      *time.Time
}

func toDraft(a db.Approval) Draft {
	d := Draft{ID: a.ID, RunID: a.RunID, Action: Action(a.Action), Details: a.Details, Hash: a.DraftHash,
		IdempotencyKey: a.IdempotencyKey, Status: ApprovalStatus(a.Status), SupersededBy: a.SupersededBy,
		CreatedAt: a.CreatedAt.UTC()}
	if a.DecidedAt != nil {
		t := a.DecidedAt.UTC()
		d.DecidedAt = &t
	}
	return d
}

// canonicalDetails is the one canonical form of draft details; later changes
// must reuse it. Details must be a JSON object. The form has sorted keys, no
// insignificant whitespace, numbers kept as written, and no HTML escaping.
// The top-level strings "start" and "end" are RFC 3339 instants and are
// rewritten in UTC. They need an IANA zone name in "tz", which is kept as is.
// Whether a local time is ambiguous in that zone is for internal/when, not here.
func canonicalDetails(details json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(details))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil || dec.More() {
		return nil, fmt.Errorf("store: details must be one JSON object: %w", ErrInvalid)
	}
	if hasNUL(m) {
		return nil, fmt.Errorf("store: details contain a NUL character: %w", ErrInvalid)
	}
	_, hasStart := m["start"]
	_, hasEnd := m["end"]
	if hasStart || hasEnd {
		tz, _ := m["tz"].(string)
		if _, err := time.LoadLocation(tz); tz == "" || tz == "Local" || err != nil {
			return nil, fmt.Errorf("store: details need a valid IANA tz: %w", ErrInvalid)
		}
	}
	for _, k := range []string{"start", "end"} {
		v, ok := m[k]
		if !ok {
			continue
		}
		str, _ := v.(string)
		t, err := time.Parse(time.RFC3339Nano, str)
		if err != nil {
			return nil, fmt.Errorf("store: details %q is not an RFC 3339 instant: %w", k, ErrInvalid)
		}
		m[k] = t.UTC().Format(time.RFC3339Nano)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil { // map keys are sorted
		return nil, fmt.Errorf("store: details: %w", ErrInvalid)
	}
	return json.RawMessage(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

func hasNUL(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.ContainsRune(x, 0)
	case []any:
		for _, e := range x {
			if hasNUL(e) {
				return true
			}
		}
	case map[string]any:
		for k, e := range x {
			if strings.ContainsRune(k, 0) || hasNUL(e) {
				return true
			}
		}
	}
	return false
}

// draftHash returns "v1:" + hex SHA-256 of the action, a newline and the canonical details.
func draftHash(a Action, canonical json.RawMessage) string {
	sum := sha256.Sum256([]byte(string(a) + "\n" + string(canonical)))
	return "v1:" + hex.EncodeToString(sum[:])
}

func randomKey() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func validAction(a Action) bool { return a == ActionCreate || a == ActionMove || a == ActionCancel }

// prepare validates a draft and builds its insert parameters.
func (s *Store) prepare(runID string, a Action, details json.RawMessage) (db.InsertApprovalParams, error) {
	if !validAction(a) {
		return db.InsertApprovalParams{}, fmt.Errorf("store: unknown action: %w", ErrInvalid)
	}
	canon, err := canonicalDetails(details)
	if err != nil {
		return db.InsertApprovalParams{}, err
	}
	key, err := s.newKey()
	if err != nil {
		return db.InsertApprovalParams{}, fmt.Errorf("store: idempotency key: %w", err)
	}
	return db.InsertApprovalParams{RunID: runID, Action: string(a), Details: canon,
		DraftHash: draftHash(a, canon), IdempotencyKey: key, CreatedAt: s.clk.Now()}, nil
}

// CreateDraft saves a pending draft and sets the run to waiting_approval in one
// transaction. The run must be running. A run has at most one pending draft.
func (s *Store) CreateDraft(ctx context.Context, runID string, a Action, details json.RawMessage) (Draft, error) {
	p, err := s.prepare(runID, a, details)
	if err != nil {
		return Draft{}, err
	}
	var out Draft
	err = s.inTx(ctx, func(q *db.Queries) error {
		r, err := lockActive(ctx, q, runID)
		if err != nil {
			return err
		}
		if RunStatus(r.Status) != RunRunning {
			return fmt.Errorf("store: run %s is %s: %w", runID, r.Status, ErrConflict)
		}
		row, err := q.InsertApproval(ctx, p)
		if err != nil {
			return mapErr("create draft", err)
		}
		if err := q.SetRunStatus(ctx, db.SetRunStatusParams{ID: runID, Status: string(RunWaitingApproval), UpdatedAt: p.CreatedAt}); err != nil {
			return mapErr("create draft", err)
		}
		out = toDraft(row)
		return nil
	})
	return out, err
}

// decide moves a pending draft out of pending and the run back to running, in
// one transaction. The run must be waiting_approval. The run row lock
// serialises concurrent decisions on the same run.
func (s *Store) decide(ctx context.Context, id string, to ApprovalStatus, hash *string) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		a, err := q.GetApproval(ctx, id)
		if err != nil {
			return mapErr("decide draft", err)
		}
		r, err := lockActive(ctx, q, a.RunID)
		if err != nil {
			return err
		}
		if RunStatus(r.Status) != RunWaitingApproval {
			return fmt.Errorf("store: run %s is %s: %w", a.RunID, r.Status, ErrConflict)
		}
		now := s.clk.Now()
		var n int64
		if hash != nil {
			n, err = q.ApproveApproval(ctx, db.ApproveApprovalParams{ID: id, DraftHash: *hash, DecidedAt: &now})
		} else {
			n, err = q.DecidePending(ctx, db.DecidePendingParams{ID: id, Status: string(to), DecidedAt: &now})
		}
		if err != nil {
			return mapErr("decide draft", err)
		}
		if n == 0 {
			cur, err := q.GetApproval(ctx, id)
			if err != nil {
				return mapErr("decide draft", err)
			}
			if hash != nil && ApprovalStatus(cur.Status) == ApprovalPending && cur.DraftHash != *hash {
				return fmt.Errorf("store: draft %s: %w", id, ErrHashMismatch)
			}
			return fmt.Errorf("store: draft %s is %s: %w", id, cur.Status, ErrConflict)
		}
		return mapErr("decide draft", q.SetRunStatus(ctx, db.SetRunStatusParams{ID: a.RunID, Status: string(RunRunning), UpdatedAt: now}))
	})
}

// Approve approves a pending draft only if hash equals the stored hash, and
// sets the run back to running. Of concurrent calls, one wins; the rest get
// ErrConflict. A wrong hash returns ErrHashMismatch and changes nothing.
func (s *Store) Approve(ctx context.Context, id, hash string) error {
	return s.decide(ctx, id, ApprovalApproved, &hash)
}

// Reject rejects a pending draft and sets the run back to running.
func (s *Store) Reject(ctx context.Context, id string) error {
	return s.decide(ctx, id, ApprovalRejected, nil)
}

// Withdraw supersedes a pending draft with no replacement, for example when a
// new user message arrives, and sets the run back to running.
func (s *Store) Withdraw(ctx context.Context, id string) error {
	return s.decide(ctx, id, ApprovalSuperseded, nil)
}

// MarkCommitted records that an approved draft was written to the calendar.
func (s *Store) MarkCommitted(ctx context.Context, id string) error {
	return s.finish(ctx, id, ApprovalCommitted)
}

// MarkFailed records that committing an approved draft failed.
func (s *Store) MarkFailed(ctx context.Context, id string) error {
	return s.finish(ctx, id, ApprovalFailed)
}

func (s *Store) finish(ctx context.Context, id string, to ApprovalStatus) error {
	now := s.clk.Now()
	n, err := s.q.FinishApproved(ctx, db.FinishApprovedParams{ID: id, Status: string(to), DecidedAt: &now})
	if err != nil {
		return mapErr("finish draft", err)
	}
	if n == 1 {
		return nil
	}
	if _, err := s.q.GetApproval(ctx, id); err != nil {
		return mapErr("finish draft", err)
	}
	return fmt.Errorf("store: draft %s is not approved: %w", id, ErrConflict)
}

// Supersede marks a pending draft superseded and inserts its replacement, in
// one transaction. The run stays waiting_approval. The replacement gets a new
// hash and a new idempotency key. On any failure the old draft stays pending.
func (s *Store) Supersede(ctx context.Context, oldID string, a Action, details json.RawMessage) (Draft, error) {
	var out Draft
	err := s.inTx(ctx, func(q *db.Queries) error {
		old, err := q.GetApproval(ctx, oldID)
		if err != nil {
			return mapErr("supersede draft", err)
		}
		p, err := s.prepare(old.RunID, a, details)
		if err != nil {
			return err
		}
		r, err := lockActive(ctx, q, old.RunID)
		if err != nil {
			return err
		}
		if RunStatus(r.Status) != RunWaitingApproval {
			return fmt.Errorf("store: run %s is %s: %w", old.RunID, r.Status, ErrConflict)
		}
		n, err := q.DecidePending(ctx, db.DecidePendingParams{ID: oldID, Status: string(ApprovalSuperseded), DecidedAt: &p.CreatedAt})
		if err != nil {
			return mapErr("supersede draft", err)
		}
		if n == 0 {
			return fmt.Errorf("store: draft %s is not pending: %w", oldID, ErrConflict)
		}
		row, err := q.InsertApproval(ctx, p)
		if err != nil {
			return mapErr("supersede draft", err)
		}
		if err := q.LinkSuperseded(ctx, db.LinkSupersededParams{ID: oldID, SupersededBy: &row.ID}); err != nil {
			return mapErr("supersede draft", err)
		}
		out = toDraft(row)
		return nil
	})
	return out, err
}

// Pending returns the run's pending draft, or ErrNotFound.
func (s *Store) Pending(ctx context.Context, runID string) (Draft, error) {
	a, err := s.q.GetPendingApproval(ctx, runID)
	if err != nil {
		return Draft{}, mapErr("pending draft", err)
	}
	return toDraft(a), nil
}

// ApprovedUncommitted lists approved drafts that are not yet committed or
// failed, oldest decision first. Use it after a restart.
func (s *Store) ApprovedUncommitted(ctx context.Context) ([]Draft, error) {
	rows, err := s.q.ListApprovedApprovals(ctx)
	if err != nil {
		return nil, mapErr("approved drafts", err)
	}
	out := make([]Draft, len(rows))
	for i, r := range rows {
		out[i] = toDraft(r)
	}
	return out, nil
}
