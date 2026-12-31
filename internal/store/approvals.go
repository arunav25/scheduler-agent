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
// rejected or superseded; approved to committed or failed. Approve makes the
// first move to approved; Settle makes every other.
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
	CallID         string // the propose_change call the draft answers
	Status         ApprovalStatus
	CreatedAt      time.Time
	DecidedAt      *time.Time // when the decision was made
	SettledAt      *time.Time // when the outcome was saved
	Code, Reason   string     // failure code; the user's reason for a rejection
}

func toDraft(a db.Approval) Draft {
	d := Draft{ID: a.ID, RunID: a.RunID, Action: Action(a.Action), Details: a.Details, Hash: a.DraftHash,
		IdempotencyKey: a.IdempotencyKey, CallID: a.CallID, Status: ApprovalStatus(a.Status),
		CreatedAt: a.CreatedAt.UTC(), Code: a.Code, Reason: a.Reason}
	utc := func(t *time.Time) *time.Time {
		if t == nil {
			return nil
		}
		u := t.UTC()
		return &u
	}
	d.DecidedAt, d.SettledAt = utc(a.DecidedAt), utc(a.SettledAt)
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
func (s *Store) prepare(runID, callID string, a Action, details json.RawMessage) (db.InsertApprovalParams, error) {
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
	return db.InsertApprovalParams{RunID: runID, CallID: callID, Action: string(a), Details: canon,
		DraftHash: draftHash(a, canon), IdempotencyKey: key, CreatedAt: s.clk.Now()}, nil
}

// CreateDraft saves a pending draft and sets the run to waiting_approval in one
// transaction. The run must be running. callID is the propose_change call the
// draft answers. A run has at most one open draft.
func (s *Store) CreateDraft(ctx context.Context, runID, callID string, a Action, details json.RawMessage) (Draft, error) {
	p, err := s.prepare(runID, callID, a, details)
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

// Approve approves a pending draft only if hash equals the stored hash. Of
// concurrent calls, one wins; the rest get ErrConflict. A wrong hash returns
// ErrHashMismatch and changes nothing. The run stays waiting_approval until
// Settle.
func (s *Store) Approve(ctx context.Context, id, hash string) error {
	now := s.clk.Now()
	n, err := s.q.ApproveApproval(ctx, db.ApproveApprovalParams{ID: id, DraftHash: hash, DecidedAt: &now})
	if err != nil {
		return mapErr("approve draft", err)
	}
	if n == 1 {
		s.changed()
		return nil
	}
	cur, err := s.q.GetApproval(ctx, id)
	if err != nil {
		return mapErr("approve draft", err)
	}
	if ApprovalStatus(cur.Status) == ApprovalPending && cur.DraftHash != hash {
		return fmt.Errorf("store: draft %s: %w", id, ErrHashMismatch)
	}
	return fmt.Errorf("store: draft %s is %s: %w", id, cur.Status, ErrConflict)
}

// Settle saves the outcome of a draft, the tool result that tells the model,
// and sets the run back to running, in one transaction. result is the payload
// of the tool_result step. Legal moves: pending to rejected or superseded;
// approved to committed or failed. Anything else returns ErrConflict.
func (s *Store) Settle(ctx context.Context, id string, to ApprovalStatus, code, reason string, result json.RawMessage) error {
	var from ApprovalStatus
	switch to {
	case ApprovalRejected, ApprovalSuperseded:
		from = ApprovalPending
	case ApprovalCommitted, ApprovalFailed:
		from = ApprovalApproved
	default:
		return fmt.Errorf("store: settle draft: %w", ErrInvalid)
	}
	if !json.Valid(result) {
		return fmt.Errorf("store: settle draft: %w", ErrInvalid)
	}
	return s.inTx(ctx, func(q *db.Queries) error {
		a, err := q.GetApproval(ctx, id)
		if err != nil {
			return mapErr("settle draft", err)
		}
		return settle(ctx, q, s.clk.Now(), a, from, to, code, reason, result)
	})
}

// settle is Settle on a draft that is already read. It locks the run, which
// serialises it with other writes to the same run.
func settle(ctx context.Context, q *db.Queries, now time.Time, a db.Approval, from, to ApprovalStatus, code, reason string, result json.RawMessage) error {
	if _, err := lockActive(ctx, q, a.RunID); err != nil {
		return err
	}
	n, err := q.SettleApproval(ctx, db.SettleApprovalParams{ID: a.ID, Status: string(from), Status_2: string(to),
		SettledAt: &now, Code: code, Reason: reason})
	if err != nil {
		return mapErr("settle draft", err)
	}
	if n == 0 {
		return fmt.Errorf("store: draft %s is not %s: %w", a.ID, from, ErrConflict)
	}
	seq, err := q.NextStepSeq(ctx, a.RunID)
	if err != nil {
		return mapErr("settle draft", err)
	}
	if _, err := q.InsertStep(ctx, db.InsertStepParams{RunID: a.RunID, Seq: seq, Kind: string(StepToolResult), Payload: result, CreatedAt: now}); err != nil {
		return mapErr("settle draft", err)
	}
	return mapErr("settle draft", q.SetRunStatus(ctx, db.SetRunStatusParams{ID: a.RunID, Status: string(RunRunning), UpdatedAt: now}))
}

// Draft returns one draft, or ErrNotFound.
func (s *Store) Draft(ctx context.Context, id string) (Draft, error) {
	a, err := s.q.GetApproval(ctx, id)
	if err != nil {
		return Draft{}, mapErr("draft", err)
	}
	return toDraft(a), nil
}

// OpenDraft returns the run's pending or approved draft, or ErrNotFound.
func (s *Store) OpenDraft(ctx context.Context, runID string) (Draft, error) {
	a, err := s.q.GetOpenApproval(ctx, runID)
	if err != nil {
		return Draft{}, mapErr("open draft", err)
	}
	return toDraft(a), nil
}

// Pending returns the run's pending draft, or ErrNotFound.
func (s *Store) Pending(ctx context.Context, runID string) (Draft, error) {
	a, err := s.q.GetPendingApproval(ctx, runID)
	if err != nil {
		return Draft{}, mapErr("pending draft", err)
	}
	return toDraft(a), nil
}

// ApprovedUncommitted lists approved drafts that are not yet settled, oldest
// decision first. Use it after a restart.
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
