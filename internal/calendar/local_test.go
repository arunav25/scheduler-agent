package calendar

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arunav25/scheduler-agent/internal/store"
)

var schemaSeq atomic.Int32

// newLocal returns a Local on its own Postgres schema.
func newLocal(t *testing.T) *Local { return NewLocal(testPool(t)) }

// testPool returns a pool on its own Postgres schema, or skips the test.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	base, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("calendar_test_%d_%d", os.Getpid(), schemaSeq.Add(1))
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = base.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		base.Close()
	})
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	pool, err := store.Open(ctx, url+sep+"search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestLocalCalendar(t *testing.T) {
	l := newLocal(t)
	ctx := context.Background()

	// A repeated key returns the first event and writes nothing more.
	first, err := l.Create(ctx, "k1", event("Sync", "a@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := l.Create(ctx, "k1", event("Other"))
	if err != nil || again.ID != first.ID || again.Title != "Sync" {
		t.Fatalf("repeat = %+v, %v", again, err)
	}
	if evs, _ := l.ListEvents(ctx, day); len(evs) != 1 {
		t.Fatalf("%d events, want 1", len(evs))
	}

	// Only Me is known. Everyone else is unknown, even on an event.
	fb, err := l.FreeBusy(ctx, []string{Me, "a@example.com"}, day)
	if err != nil || len(fb.Busy[Me]) != 1 || fb.Busy[Me][0].EventID != first.ID ||
		len(fb.Unknown) != 1 || fb.Unknown[0].Attendee != "a@example.com" {
		t.Fatalf("free/busy = %+v, %v", fb, err)
	}

	// A write with a stale version fails and does not save its key.
	_, err = l.Move(ctx, "k2", first.ID, "99", t10, t11)
	var conflict ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("stale move: %v", err)
	}
	if _, ok, _ := l.Applied(ctx, "k2"); ok {
		t.Fatal("a failed write saved its key")
	}
	moved, err := l.Move(ctx, "k3", first.ID, first.Version, t10, t11)
	if err != nil || moved.Version == first.Version || !moved.Start.Equal(t10) {
		t.Fatalf("move = %+v, %v", moved, err)
	}
	// A repeat after a later change still returns the first result.
	if r, err := l.Move(ctx, "k3", first.ID, first.Version, t10, t11); err != nil || r.Version != moved.Version {
		t.Fatalf("move repeat = %+v, %v", r, err)
	}

	if err := l.Cancel(ctx, "k4", first.ID, moved.Version); err != nil {
		t.Fatal(err)
	}
	if ev, ok, err := l.Applied(ctx, "k4"); err != nil || !ok || ev.ID != first.ID {
		t.Fatalf("cancel applied = %+v %v %v", ev, ok, err)
	}
	var nf NotFoundError
	if _, err := l.GetEvent(ctx, first.ID); !errors.As(err, &nf) {
		t.Fatalf("cancelled event: %v", err)
	}
	if _, err := l.GetEvent(ctx, "not-an-id"); !errors.As(err, &nf) {
		t.Fatalf("bad id: %v", err)
	}
}
