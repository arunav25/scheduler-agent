package calendar

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/arunav25/scheduler-agent/internal/when"
)

var (
	t9  = time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	t10 = t9.Add(time.Hour)
	t11 = t10.Add(time.Hour)
	day = when.Range{Start: t9.Add(-9 * time.Hour), End: t9.Add(15 * time.Hour), Zone: "UTC"}
)

func event(title string, a ...string) Event {
	return Event{Title: title, Start: t9, End: t10, Zone: "Europe/London", Attendees: a}
}

func TestCreateGetList(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	e, err := f.Create(ctx, "k1", event("standup", "ann"))
	if err != nil || e.ID == "" || e.Version == "" {
		t.Fatalf("create: %v %+v", err, e)
	}
	got, err := f.GetEvent(ctx, e.ID)
	if err != nil || got.Zone != "Europe/London" || !got.Start.Equal(t9) {
		t.Fatalf("get: %v %+v", err, got)
	}
	if list, _ := f.ListEvents(ctx, day); len(list) != 1 {
		t.Errorf("list = %v", list)
	}
	bad := event("x")
	bad.End = bad.Start
	var inv InvalidError
	if _, err := f.Create(ctx, "k2", bad); !errors.As(err, &inv) {
		t.Errorf("end == start: err = %v, want InvalidError", err)
	}
}

func TestConcurrentCreateSameKey(t *testing.T) {
	f := NewFake()
	const n = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	ids := make([]string, n)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			e, err := f.Create(context.Background(), "same", event("x"))
			if err != nil {
				t.Error(err)
			}
			ids[i] = e.ID
		}()
	}
	close(start)
	wg.Wait()
	if list, _ := f.ListEvents(context.Background(), day); len(list) != 1 {
		t.Fatalf("events = %d, want 1", len(list))
	}
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("ids differ: %v", ids)
		}
	}
}

func TestMoveCancel(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	e, _ := f.Create(ctx, "c", event("x"))

	moved, err := f.Move(ctx, "m1", e.ID, e.Version, t10, t11)
	if err != nil || moved.Version == e.Version || !moved.Start.Equal(t10) {
		t.Fatalf("move: %v %+v", err, moved)
	}
	again, err := f.Move(ctx, "m1", e.ID, e.Version, t11, t11.Add(time.Hour)) // repeat, stale version
	if err != nil || again.Version != moved.Version || !again.Start.Equal(t10) {
		t.Fatalf("repeat move: %v %+v", err, again)
	}

	var conflict ConflictError
	if _, err := f.Move(ctx, "m2", e.ID, e.Version, t9, t10); !errors.As(err, &conflict) {
		t.Errorf("stale move: err = %v, want ConflictError", err)
	}
	var nf NotFoundError
	if _, err := f.Move(ctx, "m3", "nope", "1", t9, t10); !errors.As(err, &nf) {
		t.Errorf("missing move: err = %v, want NotFoundError", err)
	}
	if err := f.Cancel(ctx, "x1", e.ID, e.Version); !errors.As(err, &conflict) {
		t.Errorf("stale cancel: err = %v, want ConflictError", err)
	}
	if err := f.Cancel(ctx, "x2", e.ID, moved.Version); err != nil {
		t.Fatal(err)
	}
	if err := f.Cancel(ctx, "x2", e.ID, moved.Version); err != nil {
		t.Errorf("repeat cancel: %v", err)
	}
	if _, err := f.GetEvent(ctx, e.ID); !errors.As(err, &nf) {
		t.Errorf("after cancel: err = %v, want NotFoundError", err)
	}
}

func TestFreeBusy(t *testing.T) {
	ctx := context.Background()
	f := NewFake(WithEvents(event("solo"), event("pair", "ann")), WithKnown("zed"))
	fb, err := f.FreeBusy(ctx, []string{Me, "ann", "zed", "bob"}, day)
	if err != nil {
		t.Fatal(err)
	}
	if len(fb.Busy[Me]) != 2 || len(fb.Busy["ann"]) != 1 || fb.Busy["zed"] == nil || len(fb.Busy["zed"]) != 0 {
		t.Errorf("busy = %v", fb.Busy)
	}
	if len(fb.Unknown) != 1 || fb.Unknown[0].Attendee != "bob" || fb.Unknown[0].Reason == "" {
		t.Errorf("unknown = %v", fb.Unknown)
	}
	if _, ok := fb.Busy["bob"]; ok {
		t.Error("unknown attendee must not appear as free")
	}

	f.SetUnavailable(true)
	var un UnavailableError
	if _, err := f.FreeBusy(ctx, []string{Me}, day); !errors.As(err, &un) {
		t.Errorf("err = %v, want UnavailableError", err)
	}
}
