package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arunav25/scheduler-agent/internal/calendar"
	"github.com/arunav25/scheduler-agent/internal/clock"
	"github.com/arunav25/scheduler-agent/internal/llm"
	"github.com/arunav25/scheduler-agent/internal/store"
	"github.com/arunav25/scheduler-agent/internal/when"
)

// Tomorrow in New York, as resolve_time returns it, is dayStart to dayEnd.
const (
	at14 = "2026-06-11T14:00:00Z" // 10:00 in New York
	at15 = "2026-06-11T15:00:00Z"
	at16 = "2026-06-11T16:00:00Z"
)

func mustTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func noSleep(context.Context, time.Duration) error { return nil }

var wholeDay = when.Range{Start: mustTime(dayStart), End: mustTime(dayEnd)}

func events(t *testing.T, cal calendar.Calendar) []calendar.Event {
	t.Helper()
	evs, err := cal.ListEvents(context.Background(), wholeDay)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// proposeScript resolves "tomorrow", proposes a change, and, once the draft is
// settled, says final.
func proposeScript(input string, final string) []llm.Reply {
	return []llm.Reply{
		call(10, tc("r1", "resolve_time", `{"expression":"tomorrow"}`)),
		call(10, tc("p1", "propose_change", input)),
		say(final),
	}
}

func createInput(start string) string {
	return `{"action":"create","start":"` + start + `","duration_minutes":30,"zone":"` + zoneNY + `","title":"Sync","attendees":["alice@example.com"]}`
}

func newChangeEnv(t *testing.T, cal calendar.Calendar, replies ...llm.Reply) *env {
	t.Helper()
	e := newEnv(t, Limits{}, cal, replies...)
	e.a.Sleep = noSleep
	return e
}

func waiting(t *testing.T, e *env, text string) Outcome {
	t.Helper()
	out, err := e.a.Run(context.Background(), e.thread, text)
	if err != nil || out.Status != StatusWaiting || out.Draft == nil {
		t.Fatalf("got %+v, %v; want a draft waiting for approval", out, err)
	}
	return out
}

func draftStatus(t *testing.T, e *env, id string) store.Draft {
	t.Helper()
	d, err := e.st.Draft(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func lastResult(t *testing.T, e *env) string {
	t.Helper()
	steps, _ := e.st.ThreadSteps(context.Background(), e.thread)
	r := toolContent(t, steps)
	return r[len(r)-1]
}

func TestChangeEndToEnd(t *testing.T) {
	seed := calendar.Event{ID: "evt-seed", Title: "Standup", Start: mustTime(at14), End: mustTime(at14).Add(time.Hour), Zone: zoneNY}
	tests := []struct {
		name, input string
		summary     string
		check       func(t *testing.T, evs []calendar.Event)
	}{
		{"create", createInput(at15), `Create "Sync"`, func(t *testing.T, evs []calendar.Event) {
			if len(evs) != 2 || !evs[1].Start.Equal(mustTime(at15)) || !evs[1].End.Equal(mustTime(at15).Add(30*time.Minute)) {
				t.Fatalf("events = %+v", evs)
			}
		}},
		{"move", `{"action":"move","event_id":"evt-seed","start":"` + at16 + `","zone":"` + zoneNY + `"}`, `Move "Standup"`, func(t *testing.T, evs []calendar.Event) {
			if len(evs) != 1 || !evs[0].Start.Equal(mustTime(at16)) || evs[0].End.Sub(evs[0].Start) != time.Hour {
				t.Fatalf("events = %+v", evs)
			}
		}},
		{"cancel", `{"action":"cancel","event_id":"evt-seed"}`, `Cancel "Standup"`, func(t *testing.T, evs []calendar.Event) {
			if len(evs) != 0 {
				t.Fatalf("events = %+v", evs)
			}
		}},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			cal := calendar.NewFake(calendar.WithEvents(seed))
			e := newChangeEnv(t, cal, proposeScript(c.input, "All done.")...)
			ctx := context.Background()
			before := events(t, cal)
			out := waiting(t, e, "go")
			if !strings.Contains(out.Draft.Summary, c.summary) {
				t.Errorf("summary = %q", out.Draft.Summary)
			}
			// Nothing is written before approval, and a changed hash is refused.
			if _, err := e.a.Approve(ctx, out.Draft.DraftID, "v1:other"); !errors.Is(err, store.ErrHashMismatch) {
				t.Fatalf("wrong hash: %v", err)
			}
			if got := events(t, cal); fmt.Sprint(got) != fmt.Sprint(before) {
				t.Fatalf("calendar changed before approval: %+v", got)
			}
			done, err := e.a.Approve(ctx, out.Draft.DraftID, out.Draft.Hash)
			if err != nil || done.Status != StatusDone || done.Answer != "All done." {
				t.Fatalf("approve: %+v, %v", done, err)
			}
			c.check(t, events(t, cal))
			if d := draftStatus(t, e, out.Draft.DraftID); d.Status != store.ApprovalCommitted || d.SettledAt == nil {
				t.Errorf("draft = %+v", d)
			}
			if r := lastResult(t, e); !strings.Contains(r, `"status":"committed"`) {
				t.Errorf("result = %s", r)
			}
			// The model never saw a commit tool.
			for _, req := range e.model.Requests() {
				var names []string
				for _, d := range req.Tools {
					names = append(names, d.Name)
				}
				if strings.Join(names, ",") != "find_slots,list_events,propose_change,resolve_time" {
					t.Fatalf("tools = %v", names)
				}
			}
		})
	}
}

func TestProposeValidation(t *testing.T) {
	seed := calendar.Event{ID: "evt-seed", Title: "Busy", Start: mustTime(at14), End: mustTime(at14).Add(time.Hour), Zone: zoneNY}
	tests := []struct {
		name, expr, input, code string
	}{
		{"end is not accepted", "tomorrow", `{"action":"create","start":"` + at15 + `","end":"` + at16 + `","zone":"` + zoneNY + `","title":"x","duration_minutes":30}`, "invalid_input"},
		{"start from nowhere", "tomorrow", createInput("2026-07-01T14:00:00Z"), "unresolved_start"},
		{"start in the past", "today", createInput("2026-06-10T05:00:00Z"), "in_the_past"},
		{"attendee is not an email", "tomorrow", strings.Replace(createInput(at15), "alice@example.com", "Alice", 1), "need_email"},
		{"control character in title", "tomorrow", strings.Replace(createInput(at15), "Sync", `a\u0007b`, 1), "invalid_input"},
		{"busy slot", "tomorrow", createInput(at14), "slot_taken"},
		{"unknown event", "tomorrow", `{"action":"cancel","event_id":"nope"}`, "event_not_found"},
		{"cancel with a start", "tomorrow", `{"action":"cancel","event_id":"evt-seed","start":"` + at15 + `"}`, "invalid_input"},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			replies := []llm.Reply{
				call(10, tc("r1", "resolve_time", `{"expression":"`+c.expr+`"}`)),
				call(10, tc("p1", "propose_change", c.input)),
				say("ok"),
			}
			e := newChangeEnv(t, calendar.NewFake(calendar.WithEvents(seed)), replies...)
			out, err := e.a.Run(context.Background(), e.thread, "go")
			if err != nil || out.Status != StatusDone {
				t.Fatalf("got %+v, %v", out, err)
			}
			if r := lastResult(t, e); !strings.Contains(r, `"code":"`+c.code+`"`) {
				t.Errorf("result = %s, want %s", r, c.code)
			}
		})
	}
}

func TestSummaryIsBuiltFromTheDraft(t *testing.T) {
	ny, _ := time.LoadLocation(zoneNY)
	d := store.Draft{Action: store.ActionMove, Details: []byte(`{"title":"x","old_title":"Lunch\u202e\u0007 evil","attendees":["a\u2066@example.com"],` +
		`"old_start":"2026-06-11T14:00:00Z","old_end":"2026-06-11T15:00:00Z","start":"2026-06-12T14:00:00Z","end":"2026-06-12T15:00:00Z","tz":"Europe/London"}`)}
	got := Summary(d, ny)
	for _, want := range []string{`Move "Lunch evil"`, "Thu 2026-06-11 10:00 EDT to 11:00 EDT (America/New_York)", "Fri 2026-06-12 10:00 EDT to 11:00 EDT (America/New_York), Fri 2026-06-12 15:00 BST to 16:00 BST (Europe/London)",
		"Not verified", "Guests will not be notified."} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
	if strings.ContainsAny(got, "\u202e\u2066\u0007") {
		t.Errorf("summary has control or bidi characters: %q", got)
	}
}

func TestChangeFailsWhenTheWorldMoved(t *testing.T) {
	seed := calendar.Event{ID: "evt-seed", Title: "Standup", Start: mustTime(at14), End: mustTime(at14).Add(time.Hour), Zone: zoneNY}
	move := `{"action":"move","event_id":"evt-seed","start":"` + at16 + `","zone":"` + zoneNY + `"}`
	tests := []struct {
		name, input, code string
		change            func(t *testing.T, e *env, cal *calendar.Fake)
	}{
		{"slot taken", createInput(at15), "slot_taken", func(t *testing.T, _ *env, cal *calendar.Fake) {
			_, err := cal.Create(context.Background(), "other", calendar.Event{Title: "Other", Start: mustTime(at15), End: mustTime(at16), Zone: zoneNY})
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"event changed", move, "event_changed", func(t *testing.T, _ *env, cal *calendar.Fake) {
			if _, err := cal.Move(context.Background(), "other", "evt-seed", "1", mustTime(at15), mustTime(at15).Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}},
		{"event gone", move, "event_gone", func(t *testing.T, _ *env, cal *calendar.Fake) {
			if err := cal.Cancel(context.Background(), "other", "evt-seed", "1"); err != nil {
				t.Fatal(err)
			}
		}},
		{"start passed", createInput(at15), "in_the_past", func(t *testing.T, e *env, _ *calendar.Fake) {
			e.a.Clock.(*clock.Fake).Set(mustTime(at16))
		}},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			cal := calendar.NewFake(calendar.WithEvents(seed))
			e := newChangeEnv(t, cal, proposeScript(c.input, "Here are other options.")...)
			out := waiting(t, e, "go")
			c.change(t, e, cal)
			before := events(t, cal)
			done, err := e.a.Approve(context.Background(), out.Draft.DraftID, out.Draft.Hash)
			if err != nil || done.Status != StatusDone || done.Answer != "Here are other options." {
				t.Fatalf("approve: %+v, %v", done, err)
			}
			if after := events(t, cal); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Errorf("calendar changed: %+v -> %+v", before, after)
			}
			if d := draftStatus(t, e, out.Draft.DraftID); d.Status != store.ApprovalFailed || d.Code != c.code {
				t.Errorf("draft = %+v", d)
			}
			// The loop continued with the reason.
			reqs := e.model.Requests()
			if last := reqs[len(reqs)-1].Messages; !strings.Contains(last[len(last)-1].Text, `"code":"`+c.code+`"`) {
				t.Errorf("model was not told: %+v", last[len(last)-1])
			}
		})
	}
}

// crashCal runs after a write has been applied, as a process would that dies
// before it saves the draft's status.
type crashCal struct {
	*calendar.Fake
	after func()
}

func (c crashCal) Create(ctx context.Context, key string, e calendar.Event) (calendar.Event, error) {
	r, err := c.Fake.Create(ctx, key, e)
	c.after()
	return r, err
}

func (c crashCal) Move(ctx context.Context, key, id, v string, s, e time.Time) (calendar.Event, error) {
	r, err := c.Fake.Move(ctx, key, id, v, s, e)
	c.after()
	return r, err
}

func (c crashCal) Cancel(ctx context.Context, key, id, v string) error {
	err := c.Fake.Cancel(ctx, key, id, v)
	c.after()
	return err
}

func TestCrashAfterWriteBeforeSave(t *testing.T) {
	seed := calendar.Event{ID: "evt-seed", Title: "Standup", Start: mustTime(at14), End: mustTime(at14).Add(time.Hour), Zone: zoneNY}
	tests := []struct {
		name, input string
		count       int
	}{
		{"create", createInput(at15), 2},
		{"move", `{"action":"move","event_id":"evt-seed","start":"` + at16 + `","zone":"` + zoneNY + `"}`, 1},
		{"cancel", `{"action":"cancel","event_id":"evt-seed"}`, 0},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			fake := calendar.NewFake(calendar.WithEvents(seed))
			crash := false
			var cancel context.CancelFunc
			cal := crashCal{fake, func() {
				if crash {
					cancel()
				}
			}}
			e := newChangeEnv(t, cal, proposeScript(c.input, "Done.")...)
			out := waiting(t, e, "go")

			var ctx context.Context
			ctx, cancel = context.WithCancel(context.Background())
			defer cancel()
			crash = true
			if _, err := e.a.Approve(ctx, out.Draft.DraftID, out.Draft.Hash); err == nil {
				t.Fatal("the crash was not simulated")
			}
			crash = false
			if d := draftStatus(t, e, out.Draft.DraftID); d.Status != store.ApprovalApproved {
				t.Fatalf("draft is %s before restart", d.Status)
			}

			// Restart: a new agent on the same store and calendar.
			bg := context.Background()
			restarted := New(Agent{Model: e.model, Calendar: cal, Clock: clock.NewFake(now), Store: e.st, Zone: zoneNY, Sleep: noSleep})
			if err := restarted.Recover(bg); err != nil {
				t.Fatal(err)
			}
			if got := events(t, fake); len(got) != c.count {
				t.Fatalf("%d events, want %d: %+v", len(got), c.count, got)
			}
			if d := draftStatus(t, e, out.Draft.DraftID); d.Status != store.ApprovalCommitted {
				t.Fatalf("draft is %s after restart", d.Status)
			}
			run, _ := e.st.ActiveRun(bg, e.thread)
			if done, err := restarted.Resume(bg, run); err != nil || done.Status != StatusDone {
				t.Fatalf("resume: %+v, %v", done, err)
			}
		})
	}
}

func TestConcurrentApprovalsCommitOnce(t *testing.T) {
	t.Run("same draft", func(t *testing.T) {
		cal := calendar.NewFake()
		e := newChangeEnv(t, cal, proposeScript(createInput(at15), "Done.")...)
		out := waiting(t, e, "go")
		const n = 8
		errs := make([]error, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = e.a.Approve(context.Background(), out.Draft.DraftID, out.Draft.Hash)
			}()
		}
		close(start)
		wg.Wait()
		wins := 0
		for _, err := range errs {
			if err == nil {
				wins++
			} else if !errors.Is(err, ErrAlreadyHandled) && !errors.Is(err, ErrRunBusy) {
				t.Errorf("loser got %v", err)
			}
		}
		if wins != 1 || len(events(t, cal)) != 1 {
			t.Fatalf("%d wins, %d events", wins, len(events(t, cal)))
		}
	})

	t.Run("two threads, same slot", func(t *testing.T) {
		cal := calendar.NewFake()
		a1, b1 := proposeScript(createInput(at15), ""), proposeScript(createInput(at15), "")
		e := newChangeEnv(t, cal, a1[0], a1[1], b1[0], b1[1], say("A done."), say("B done."))
		ctx := context.Background()
		a := waiting(t, e, "go")
		thread2, _ := e.st.CreateThread(ctx)
		b, err := e.a.Run(ctx, thread2, "go")
		if err != nil || b.Draft == nil {
			t.Fatalf("second thread: %+v, %v", b, err)
		}
		drafts := []*Proposal{a.Draft, b.Draft}
		var wg sync.WaitGroup
		for _, p := range drafts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := e.a.Approve(ctx, p.DraftID, p.Hash); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		committed := 0
		for _, p := range drafts {
			switch d := draftStatus(t, e, p.DraftID); {
			case d.Status == store.ApprovalCommitted:
				committed++
			case d.Status != store.ApprovalFailed || d.Code != "slot_taken":
				t.Errorf("draft = %+v", d)
			}
		}
		if committed != 1 || len(events(t, cal)) != 1 {
			t.Fatalf("%d committed, %d events", committed, len(events(t, cal)))
		}
	})
}

// timeoutAfterMove applies the move, then reports a timeout once.
type timeoutAfterMove struct {
	*calendar.Fake
	once sync.Once
}

func (c *timeoutAfterMove) Move(ctx context.Context, key, id, v string, s, e time.Time) (calendar.Event, error) {
	r, err := c.Fake.Move(ctx, key, id, v, s, e)
	c.once.Do(func() { err = calendar.UnavailableError{Cause: context.DeadlineExceeded} })
	return r, err
}

func TestUnknownOutcomeIsRetriedAndFinished(t *testing.T) {
	seed := calendar.Event{ID: "evt-seed", Title: "Standup", Start: mustTime(at14), End: mustTime(at14).Add(time.Hour), Zone: zoneNY}
	move := `{"action":"move","event_id":"evt-seed","start":"` + at16 + `","zone":"` + zoneNY + `"}`
	ctx := context.Background()

	t.Run("applied, then timed out", func(t *testing.T) {
		fake := calendar.NewFake(calendar.WithEvents(seed))
		e := newChangeEnv(t, &timeoutAfterMove{Fake: fake}, proposeScript(move, "Moved.")...)
		out := waiting(t, e, "go")
		done, err := e.a.Approve(ctx, out.Draft.DraftID, out.Draft.Hash)
		// A retry that skipped the key check would report event_changed here.
		if err != nil || done.Status != StatusDone || draftStatus(t, e, out.Draft.DraftID).Status != store.ApprovalCommitted {
			t.Fatalf("approve: %+v, %v", done, err)
		}
	})

	t.Run("calendar down, then back", func(t *testing.T) {
		fake := calendar.NewFake(calendar.WithEvents(seed))
		e := newChangeEnv(t, fake, proposeScript(move, "Moved.")...)
		out := waiting(t, e, "go")
		fake.SetUnavailable(true)
		pending, err := e.a.Approve(ctx, out.Draft.DraftID, out.Draft.Hash)
		if err != nil || pending.Status != StatusPending || draftStatus(t, e, out.Draft.DraftID).Status != store.ApprovalApproved {
			t.Fatalf("approve: %+v, %v", pending, err)
		}
		fake.SetUnavailable(false)
		run, _ := e.st.ActiveRun(ctx, e.thread)
		done, err := e.a.Resume(ctx, run)
		if err != nil || done.Status != StatusDone || draftStatus(t, e, out.Draft.DraftID).Status != store.ApprovalCommitted {
			t.Fatalf("resume: %+v, %v", done, err)
		}
	})
}

func TestRejectAndSupersede(t *testing.T) {
	ctx := context.Background()

	e := newChangeEnv(t, nil, proposeScript(createInput(at15), "OK, not booked.")...)
	out := waiting(t, e, "go")
	done, err := e.a.Reject(ctx, out.Draft.DraftID, "too early\u202e")
	if err != nil || done.Status != StatusDone || done.Answer != "OK, not booked." {
		t.Fatalf("reject: %+v, %v", done, err)
	}
	if r := lastResult(t, e); r != `{"reason":"too early","status":"rejected"}` {
		t.Errorf("result = %s", r)
	}

	script := proposeScript(createInput(at15), "")
	e = newChangeEnv(t, nil, script[0], script[1], say("Sure."))
	out = waiting(t, e, "go")
	oldRun := out.RunID
	next, err := e.a.Run(ctx, e.thread, "never mind")
	if err != nil || next.RunID == oldRun || next.Status != StatusDone {
		t.Fatalf("new message: %+v, %v", next, err)
	}
	if d := draftStatus(t, e, out.Draft.DraftID); d.Status != store.ApprovalSuperseded {
		t.Errorf("draft = %+v", d)
	}
	if r, _ := e.st.Run(ctx, oldRun); r.Status != store.RunCompleted {
		t.Errorf("old run is %s", r.Status)
	}
}

func TestExactTimeCanBeBooked(t *testing.T) {
	const at3pm = "2026-06-11T19:00:00Z"
	input := `{"start":"` + at3pm + `","end":"` + at3pm + `","zone":"` + zoneNY + `","duration_minutes":30}`
	cal := calendar.NewFake()
	e := newChangeEnv(t, cal,
		call(10, tc("r1", "resolve_time", `{"expression":"tomorrow at 3pm"}`)),
		call(10, tc("f1", "find_slots", input)),
		call(10, tc("p1", "propose_change", createInput(at3pm))),
		say("Booked."),
	)
	out := waiting(t, e, "book tomorrow at 3pm")
	steps, _ := e.st.ThreadSteps(context.Background(), e.thread)
	if f := toolContent(t, steps)[1]; !strings.Contains(f, `"start":"`+at3pm+`"`) {
		t.Fatalf("find_slots on an exact time found nothing: %s", f)
	}
	if _, err := e.a.Approve(context.Background(), out.Draft.DraftID, out.Draft.Hash); err != nil {
		t.Fatal(err)
	}
	if evs := events(t, cal); len(evs) != 1 || !evs[0].Start.Equal(mustTime(at3pm)) {
		t.Fatalf("events = %+v", evs)
	}
}

func TestAmbiguousOptionOnTheRepeatedHour(t *testing.T) {
	// Sun 2026-11-01 01:30 happens twice in New York: 05:30Z (EDT), 06:30Z (EST).
	const second = "2026-11-01T06:30:00Z"
	ctx := context.Background()
	e := newChangeEnv(t, nil,
		call(10, tc("r1", "resolve_time", `{"expression":"Nov 1 at 1:30am"}`)),
		call(10, tc("p1", "propose_change", createInput(second))),
		say("Which one do you mean?"),
		call(10, tc("p2", "propose_change", createInput(second))),
		say("Booked."),
	)
	e.a.Clock.(*clock.Fake).Set(mustTime("2026-10-30T12:00:00Z"))
	first, err := e.a.Run(ctx, e.thread, "Nov 1 at 1:30am")
	if err != nil || first.Status != StatusDone {
		t.Fatalf("first run: %+v, %v", first, err)
	}
	if r := lastResult(t, e); !strings.Contains(r, "unresolved_start") {
		t.Fatalf("an option chosen in the same run was accepted: %s", r)
	}
	out, err := e.a.Run(ctx, e.thread, "the second one")
	if err != nil || out.Status != StatusWaiting {
		t.Fatalf("second run: %+v, %v", out, err)
	}
	if !strings.Contains(out.Draft.Summary, "01:30 EST") {
		t.Errorf("summary does not name the repeated hour: %s", out.Draft.Summary)
	}
}

func TestBusyApproveChangesNothing(t *testing.T) {
	e := newChangeEnv(t, nil, proposeScript(createInput(at15), "Done.")...)
	out := waiting(t, e, "go")
	d, _ := e.st.Draft(context.Background(), out.Draft.DraftID)
	unlock, ok, err := e.st.LockRun(context.Background(), d.RunID)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	_, err = e.a.Approve(context.Background(), out.Draft.DraftID, out.Draft.Hash)
	unlock()
	if !errors.Is(err, ErrRunBusy) || draftStatus(t, e, out.Draft.DraftID).Status != store.ApprovalPending {
		t.Fatalf("err = %v, draft = %s", err, draftStatus(t, e, out.Draft.DraftID).Status)
	}
}

func TestReplyFailureAfterBookingDoesNotInviteRetry(t *testing.T) {
	e := newChangeEnv(t, nil, proposeScript(createInput(at15), "")[:2]...)
	out := waiting(t, e, "go")
	done, err := e.a.Approve(context.Background(), out.Draft.DraftID, out.Draft.Hash) // the script has run out
	if err != nil || strings.Contains(done.Answer, "try again") || !strings.Contains(done.Answer, "The change was made.") {
		t.Fatalf("got %+v, %v", done, err)
	}
}

func TestCancelSummaryShowsOneZone(t *testing.T) {
	seed := calendar.Event{ID: "evt-seed", Title: "Standup", Start: mustTime(at14), End: mustTime(at14).Add(time.Hour), Zone: zoneNY}
	e := newChangeEnv(t, calendar.NewFake(calendar.WithEvents(seed)), proposeScript(`{"action":"cancel","event_id":"evt-seed"}`, "ok")...)
	out := waiting(t, e, "go")
	if s := out.Draft.Summary; strings.Contains(s, "UTC") || !strings.Contains(s, "10:00 EDT to 11:00 EDT (America/New_York)") {
		t.Errorf("summary = %s", s)
	}
}

// namedCal gives a Fake a label and, if set, makes GetEvent refuse changes.
type namedCal struct {
	*calendar.Fake
	name   string
	refuse calendar.Refusal
}

func (c *namedCal) Name() string { return c.name }
func (c *namedCal) GetEvent(ctx context.Context, id string) (calendar.Event, error) {
	e, err := c.Fake.GetEvent(ctx, id)
	e.Refusal = c.refuse
	return e, err
}

func TestDraftBelongsToOneCalendarAndOneKindOfEvent(t *testing.T) {
	seed := calendar.Event{ID: "evt-seed", Title: "Standup", Start: mustTime(at14), End: mustTime(at14).Add(time.Hour), Zone: zoneNY}
	move := `{"action":"move","event_id":"evt-seed","start":"` + at16 + `","zone":"` + zoneNY + `"}`
	run := func(t *testing.T, cal *namedCal, input string) (*env, Outcome) {
		e := newChangeEnv(t, cal, proposeScript(input, "Done.")...)
		out, err := e.a.Run(context.Background(), e.thread, "go")
		if err != nil {
			t.Fatal(err)
		}
		return e, out
	}
	approve := func(t *testing.T, e *env, out Outcome, wantCode string, cal *namedCal) {
		t.Helper()
		before := fmt.Sprint(events(t, cal))
		if _, err := e.a.Approve(context.Background(), out.Draft.DraftID, out.Draft.Hash); err != nil {
			t.Fatal(err)
		}
		if d := draftStatus(t, e, out.Draft.DraftID); d.Status != store.ApprovalFailed || d.Code != wantCode {
			t.Errorf("draft = %+v, want failed %s", d, wantCode)
		}
		if fmt.Sprint(events(t, cal)) != before {
			t.Error("the calendar changed")
		}
	}

	t.Run("a draft fails when the calendar setting changed", func(t *testing.T) {
		cal := &namedCal{Fake: calendar.NewFake(), name: "google:a"}
		e, out := run(t, cal, createInput(at15))
		if !strings.Contains(out.Draft.Summary, "Calendar: Google (a)") {
			t.Errorf("summary = %q", out.Draft.Summary)
		}
		e.a.Calendar = &namedCal{Fake: cal.Fake, name: "google:b"}
		approve(t, e, out, "wrong_calendar", cal)
	})
	t.Run("a refused event gets no draft", func(t *testing.T) {
		cal := &namedCal{Fake: calendar.NewFake(calendar.WithEvents(seed)), name: "local", refuse: calendar.RefusedSeries}
		e, out := run(t, cal, move)
		if out.Draft != nil || !strings.Contains(lastResult(t, e), `"code":"not_changeable"`) {
			t.Errorf("outcome %+v, result %s", out, lastResult(t, e))
		}
	})
	t.Run("an event that became refused fails at commit", func(t *testing.T) {
		cal := &namedCal{Fake: calendar.NewFake(calendar.WithEvents(seed)), name: "local"}
		e, out := run(t, cal, move)
		cal.refuse = calendar.RefusedSeries
		approve(t, e, out, "not_changeable", cal)
	})
}

func TestBusyBesidesClipsTheOldSlot(t *testing.T) {
	old0, old1 := mustTime(at14), mustTime(at15)
	span := func(s, e string, id string) calendar.Busy {
		return calendar.Busy{Start: mustTime(s), End: mustTime(e), EventID: id}
	}
	tests := []struct {
		name string
		busy map[string][]calendar.Busy
		want bool
	}{
		{"guest busy inside the old slot is unknown", map[string][]calendar.Busy{"a@example.com": {span(at14, at15, "")}}, false},
		{"guest busy outside the old slot blocks", map[string][]calendar.Busy{"a@example.com": {span("2026-06-11T14:30:00Z", at16, "")}}, true},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			if got := busyBesides(calendar.FreeBusy{Busy: c.busy}, "evt", old0, old1); got != c.want {
				t.Errorf("busyBesides = %v, want %v", got, c.want)
			}
		})
	}
}
