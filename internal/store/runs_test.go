package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arunav25/scheduler-agent/internal/clock"
)

var t0 = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

func testURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	return url
}

func newPool(t *testing.T, url string) *pgxpool.Pool {
	t.Helper()
	pool, err := Open(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// newStore migrates, empties the tables and returns a Store.
func newStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	pool := newPool(t, testURL(t))
	ctx := context.Background()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE threads CASCADE`); err != nil {
		t.Fatal(err)
	}
	return New(pool, clock.NewFake(t0)), pool
}

func newRun(t *testing.T, s *Store) Run {
	t.Helper()
	th, err := s.CreateThread(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateRun(context.Background(), th)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func details(title string) json.RawMessage {
	return json.RawMessage(`{"title":"` + title + `","start":"2026-03-02T10:00:00+01:00","end":"2026-03-02T11:00:00+01:00","tz":"Europe/Paris"}`)
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func runStatus(t *testing.T, s *Store, id string) RunStatus {
	t.Helper()
	r, err := s.q.GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return RunStatus(r.Status)
}

func TestStepsSurviveReopen(t *testing.T) {
	url := testURL(t)
	s, _ := newStore(t)
	ctx := context.Background()
	r := newRun(t, s)
	payloads := []string{`{"text":"hi \u0000  there"}`, `{ "b":1,  "a":[1.50,2] }`, `"plain"`}
	kinds := []StepKind{StepUserMessage, StepToolCall, StepToolResult}
	for i, p := range payloads {
		if _, err := s.AppendStep(ctx, r.ID, kinds[i], json.RawMessage(p), RunRunning); err != nil {
			t.Fatal(err)
		}
	}
	// A step with bad JSON or kind is refused.
	_, err := s.AppendStep(ctx, r.ID, StepToolCall, json.RawMessage(`{`), RunRunning)
	wantErr(t, err, ErrInvalid)
	_, err = s.AppendStep(ctx, r.ID, "nope", json.RawMessage(`{}`), RunRunning)
	wantErr(t, err, ErrInvalid)

	s2 := New(newPool(t, url), clock.NewFake(t0)) // a second pool stands for a restart
	got, err := s2.Steps(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d steps, want 3", len(got))
	}
	for i, st := range got {
		if st.Seq != int32(i+1) || st.Kind != kinds[i] || string(st.Payload) != payloads[i] || !st.CreatedAt.Equal(t0) {
			t.Fatalf("step %d = %+v", i, st)
		}
	}

	// An ended run takes no more steps and keeps its status.
	if err := s.CompleteRun(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	_, err = s.AppendStep(ctx, r.ID, StepToolCall, json.RawMessage(`{}`), RunRunning)
	wantErr(t, err, ErrConflict)
	if st, _ := s.Steps(ctx, r.ID); len(st) != 3 || runStatus(t, s, r.ID) != RunCompleted {
		t.Fatal("ended run changed")
	}
}

func TestConcurrentApprove(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	r := newRun(t, s)
	d, err := s.CreateDraft(ctx, r.ID, "c1", ActionCreate, details("Sync"))
	if err != nil {
		t.Fatal(err)
	}
	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.Approve(ctx, d.ID, d.Hash)
		}()
	}
	wg.Wait()
	wins := 0
	for _, err := range errs {
		if err == nil {
			wins++
		} else {
			wantErr(t, err, ErrConflict)
		}
	}
	if wins != 1 {
		t.Fatalf("%d approvals won, want 1", wins)
	}
	got, _ := s.q.GetApproval(ctx, d.ID)
	if got.Status != "approved" || runStatus(t, s, r.ID) != RunWaitingApproval {
		t.Fatalf("status %s, run %s", got.Status, runStatus(t, s, r.ID))
	}
}

func TestApproveHashMismatchChangesNothing(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	r := newRun(t, s)
	d, _ := s.CreateDraft(ctx, r.ID, "c1", ActionCreate, details("Sync"))
	before, _ := s.q.GetApproval(ctx, d.ID)

	wantErr(t, s.Approve(ctx, d.ID, "v1:deadbeef"), ErrHashMismatch)
	after, _ := s.q.GetApproval(ctx, d.ID)
	if before.Status != after.Status || before.DecidedAt != after.DecidedAt || runStatus(t, s, r.ID) != RunWaitingApproval {
		t.Fatal("a failed approval changed state")
	}
	wantErr(t, s.Approve(ctx, "00000000-0000-0000-0000-000000000000", d.Hash), ErrNotFound)
}

func TestNewMessageSupersedesPendingDraft(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	r := newRun(t, s)
	d, _ := s.CreateDraft(ctx, r.ID, "c1", ActionCreate, details("A"))
	result := func(Draft) json.RawMessage { return json.RawMessage(`{"call_id":"c1"}`) }
	msg := json.RawMessage(`{"text":"hi"}`)

	// An approved draft must be settled first: nothing changes.
	if err := s.Approve(ctx, d.ID, d.Hash); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.CreateRunWithMessage(ctx, r.ThreadID, StepUserMessage, msg, result)
	wantErr(t, err, ErrUnsettled)
	if runStatus(t, s, r.ID) != RunWaitingApproval {
		t.Fatal("run changed")
	}

	d2, _ := s.CreateDraft(ctx, newRun(t, s).ID, "c2", ActionCancel, json.RawMessage(`{"event_id":"e1"}`))
	old, _ := s.Run(ctx, d2.RunID)
	run, _, err := s.CreateRunWithMessage(ctx, old.ThreadID, StepUserMessage, msg, result)
	if err != nil || run.ID == old.ID {
		t.Fatalf("got %+v, %v", run, err)
	}
	got, _ := s.Draft(ctx, d2.ID)
	steps, _ := s.Steps(ctx, old.ID)
	if got.Status != ApprovalSuperseded || got.SettledAt == nil || runStatus(t, s, old.ID) != RunCompleted ||
		steps[len(steps)-1].Kind != StepToolResult {
		t.Fatalf("draft %+v, steps %d", got, len(steps))
	}
}

func TestOneActiveRunAndOnePendingDraft(t *testing.T) {
	s, pool := newStore(t)
	ctx := context.Background()
	r := newRun(t, s)
	_, err := s.CreateRun(ctx, r.ThreadID)
	wantErr(t, err, ErrActiveRunExists)

	if _, err := s.CreateDraft(ctx, r.ID, "c1", ActionCreate, details("A")); err != nil {
		t.Fatal(err)
	}
	// The database refuses a second pending draft even around the Go API.
	_, err = pool.Exec(ctx, `INSERT INTO approvals (run_id, action, details, draft_hash, idempotency_key, status, created_at)
		VALUES ($1, 'create', '{}', 'h', 'k2', 'pending', now())`, r.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("second pending draft error = %v, want 23505", err)
	}
	// The same run is still waiting, so a second draft through the API conflicts.
	_, err = s.CreateDraft(ctx, r.ID, "c1", ActionCreate, details("B"))
	wantErr(t, err, ErrConflict)

	// A finished run frees the thread.
	if err := s.FailRun(ctx, r.ID, "boom"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(ctx, r.ThreadID); err != nil {
		t.Fatal(err)
	}
}

func TestDraftAndRunStatusMoveTogether(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	r := newRun(t, s)

	// A run cannot wait without a pending draft.
	_, err := s.AppendStep(ctx, r.ID, StepModelReply, json.RawMessage(`{}`), RunWaitingApproval)
	wantErr(t, err, ErrConflict)

	d, _ := s.CreateDraft(ctx, r.ID, "c1", ActionCreate, details("A"))
	if runStatus(t, s, r.ID) != RunWaitingApproval {
		t.Fatal("run should wait")
	}
	// ...and cannot run while a draft is pending.
	_, err = s.AppendStep(ctx, r.ID, StepUserMessage, json.RawMessage(`{}`), RunRunning)
	wantErr(t, err, ErrConflict)

	res := json.RawMessage(`{"call_id":"c1"}`)
	if err := s.Settle(ctx, d.ID, ApprovalRejected, "", "no", res); err != nil {
		t.Fatal(err)
	}
	if runStatus(t, s, r.ID) != RunRunning {
		t.Fatal("reject should resume the run")
	}
	wantErr(t, s.Settle(ctx, d.ID, ApprovalRejected, "", "", res), ErrConflict) // run is no longer waiting

	d2, _ := s.CreateDraft(ctx, r.ID, "c1", ActionCancel, json.RawMessage(`{"event_id":"e1"}`))
	if err := s.Settle(ctx, d2.ID, ApprovalSuperseded, "", "", res); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pending(ctx, r.ID); !errors.Is(err, ErrNotFound) || runStatus(t, s, r.ID) != RunRunning {
		t.Fatalf("withdraw: pending err %v", err)
	}
	// Step and waiting status together.
	d3, _ := s.CreateDraft(ctx, r.ID, "c1", ActionCancel, json.RawMessage(`{"event_id":"e2"}`))
	_ = d3
	if _, err := s.AppendStep(ctx, r.ID, StepModelReply, json.RawMessage(`{}`), RunWaitingApproval); err != nil {
		t.Fatal(err)
	}
}

func TestEndingRunClosesDraft(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	r := newRun(t, s)
	d, _ := s.CreateDraft(ctx, r.ID, "c1", ActionCreate, details("A"))
	if err := s.CompleteRun(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if a, _ := s.q.GetApproval(ctx, d.ID); a.Status != "superseded" {
		t.Fatalf("draft is %s, want superseded", a.Status)
	}

	r2 := newRun(t, s)
	d2, _ := s.CreateDraft(ctx, r2.ID, "c1", ActionCreate, details("B"))
	if err := s.Approve(ctx, d2.ID, d2.Hash); err != nil {
		t.Fatal(err)
	}
	wantErr(t, s.FailRun(ctx, r2.ID, "x"), ErrConflict)
	wantErr(t, s.Settle(ctx, "00000000-0000-0000-0000-000000000000", ApprovalCommitted, "", "", json.RawMessage(`{}`)), ErrNotFound)

	if list, err := s.ApprovedUncommitted(ctx); err != nil || len(list) != 1 || list[0].ID != d2.ID {
		t.Fatalf("ApprovedUncommitted = %+v, %v", list, err)
	}
	if err := s.Settle(ctx, d2.ID, ApprovalCommitted, "", "", json.RawMessage(`{"call_id":"c1"}`)); err != nil {
		t.Fatal(err)
	}
	wantErr(t, s.Settle(ctx, d2.ID, ApprovalFailed, "x", "", json.RawMessage(`{}`)), ErrConflict)
	wantErr(t, s.Approve(ctx, d2.ID, d2.Hash), ErrConflict)
	if err := s.FailRun(ctx, r2.ID, "later"); err != nil {
		t.Fatal(err)
	}
}

func TestLockRun(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	r := newRun(t, s)
	unlock, ok, err := s.LockRun(ctx, r.ID)
	if err != nil || !ok {
		t.Fatalf("first lock: %v %v", ok, err)
	}
	_, ok2, err := s.LockRun(ctx, r.ID)
	if err != nil || ok2 {
		t.Fatalf("second lock: ok=%v err=%v, want ok=false", ok2, err)
	}
	unlock()
	unlock3, ok3, err := s.LockRun(ctx, r.ID)
	if err != nil || !ok3 {
		t.Fatalf("lock after unlock: %v %v", ok3, err)
	}
	unlock3()
}

func TestDeleteThread(t *testing.T) {
	s, pool := newStore(t)
	ctx := context.Background()
	r := newRun(t, s)
	d, _ := s.CreateDraft(ctx, r.ID, "c1", ActionCreate, details("A"))
	wantErr(t, s.DeleteThread(ctx, r.ThreadID), ErrConflict)
	_ = s.Settle(ctx, d.ID, ApprovalRejected, "", "", json.RawMessage(`{}`))
	if err := s.CompleteRun(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteThread(ctx, r.ThreadID); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM runs) + (SELECT count(*) FROM approvals) + (SELECT count(*) FROM run_steps)`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d rows left", n)
	}
	wantErr(t, s.DeleteThread(ctx, r.ThreadID), ErrNotFound)
}

func TestThreadStepsOrder(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	r1 := newRun(t, s)
	s.AppendStep(ctx, r1.ID, StepUserMessage, json.RawMessage(`1`), RunRunning)
	s.AppendStep(ctx, r1.ID, StepAssistantMessage, json.RawMessage(`2`), RunRunning)
	_ = s.CompleteRun(ctx, r1.ID)
	r2, err := s.CreateRun(ctx, r1.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	s.AppendStep(ctx, r2.ID, StepUserMessage, json.RawMessage(`3`), RunRunning) // same instant as the others
	got, err := s.ThreadSteps(ctx, r1.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	for _, st := range got {
		seen = append(seen, string(st.Payload))
	}
	if strings.Join(seen, ",") != "1,2,3" || got[0].ID >= got[1].ID {
		t.Fatalf("order = %v", seen)
	}
}

func TestCanonicalDetailsAndHash(t *testing.T) {
	a, err := canonicalDetails(json.RawMessage(`{"title":"A & B","end":"2026-03-02T11:00:00+01:00","start":"2026-03-02T10:00:00+01:00","tz":"Europe/Paris","n":12345678901234567890}`))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"end":"2026-03-02T10:00:00Z","n":12345678901234567890,"start":"2026-03-02T09:00:00Z","title":"A & B","tz":"Europe/Paris"}`
	if string(a) != want {
		t.Fatalf("canonical = %s", a)
	}
	b, _ := canonicalDetails(json.RawMessage(" {\"tz\":\"Europe/Paris\",\"title\":\"A & B\",\"n\":12345678901234567890,\n\"start\":\"2026-03-02T09:00:00Z\",\"end\":\"2026-03-02T10:00:00Z\"} "))
	if draftHash(ActionCreate, a) != draftHash(ActionCreate, b) || draftHash(ActionCreate, a) == draftHash(ActionMove, a) {
		t.Fatal("hash must depend on content and action, not on layout")
	}

	for name, in := range map[string]string{
		"not an object": `[1]`,
		"trailing data": `{} {}`,
		"no tz":         `{"start":"2026-03-02T10:00:00Z"}`,
		"bad tz":        `{"start":"2026-03-02T10:00:00Z","tz":"Mars/Base"}`,
		"bad instant":   `{"start":"tomorrow","tz":"UTC"}`,
		"nul":           `{"title":"a\u0000b"}`,
	} {
		if _, err := canonicalDetails(json.RawMessage(in)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: error = %v, want ErrInvalid", name, err)
		}
	}
}

func TestCreateRunWithMessageIsAtomic(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	th, err := s.CreateThread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	msg := json.RawMessage(`{"text":"hi"}`)
	run, st, err := s.CreateRunWithMessage(ctx, th, StepUserMessage, msg, nil)
	if err != nil || st.Seq != 1 || st.RunID != run.ID {
		t.Fatalf("got %+v %+v, %v", run, st, err)
	}
	// A second run on the thread fails and leaves no step behind.
	if _, _, err := s.CreateRunWithMessage(ctx, th, StepUserMessage, msg, nil); !errors.Is(err, ErrActiveRunExists) {
		t.Fatalf("got %v, want ErrActiveRunExists", err)
	}
	if steps, _ := s.ThreadSteps(ctx, th); len(steps) != 1 {
		t.Errorf("%d steps, want 1", len(steps))
	}
}
