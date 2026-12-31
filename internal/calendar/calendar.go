// Package calendar defines the calendar the agent reads and writes, and an
// in-memory implementation for tests and for running without credentials.
package calendar

import (
	"context"
	"time"

	"github.com/arunav25/scheduler-agent/internal/when"
)

// Me is the attendee ID of the calendar's owner. The owner is busy for every
// event on the calendar, with or without attendees, and is always known.
const Me = "me"

// Event is one calendar entry. Title is untrusted data: never log it and never
// put it in an error.
type Event struct {
	ID        string
	Title     string
	Start     time.Time // UTC
	End       time.Time // UTC, after Start
	Zone      string    // IANA zone name
	Attendees []string  // attendee IDs
	Version   string    // opaque; changes on every move
}

// Busy is a half-open busy span in UTC. EventID names the event that causes
// it, or is empty if the source cannot tell.
type Busy struct {
	Start, End time.Time
	EventID    string
}

// FreeBusy is the answer to a free/busy query. Attendees in Unknown have no
// entry in Busy. They are not free: their calendar could not be read.
type FreeBusy struct {
	Busy    map[string][]Busy
	Unknown []FreeBusyUnknownError // sorted by attendee
}

// Calendar reads and changes events. Every write takes an idempotency key: a
// repeat with the same key returns the first result and changes nothing.
// Writes do not check free/busy. The commit step must recheck first.
type Calendar interface {
	ListEvents(ctx context.Context, r when.Range) ([]Event, error)
	GetEvent(ctx context.Context, id string) (Event, error)
	FreeBusy(ctx context.Context, attendees []string, r when.Range) (FreeBusy, error)
	// Create ignores e.ID and e.Version; the calendar assigns them.
	Create(ctx context.Context, key string, e Event) (Event, error)
	// Move changes the time of an event. A stale version returns ConflictError.
	Move(ctx context.Context, key, id, version string, start, end time.Time) (Event, error)
	// Cancel deletes an event. A stale version returns ConflictError.
	Cancel(ctx context.Context, key, id, version string) error
	// Applied reports whether a write with key was applied, and its result:
	// the event as written for Create and Move, Event{ID: id} for Cancel.
	// A Google adapter can keep the key in the event's extended properties,
	// on cancelled events too.
	Applied(ctx context.Context, key string) (Event, bool, error)
}
