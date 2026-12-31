// Package calendar defines the calendar the agent reads and writes, and an
// in-memory implementation for tests and for running without credentials.
package calendar

import (
	"context"
	"strings"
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
	Refusal   Refusal   // why the event cannot be moved or cancelled, or empty
	Only      bool      // one occurrence of a recurring series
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
	// Name labels the calendar: "local" or "google:<id>", plus
	// InvitesSuffix when guests are notified. Drafts save it.
	Name() string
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

// LocalName is the label of the Postgres and in-memory calendars.
const LocalName = "local"

// InvitesSuffix ends the label of a calendar that notifies guests.
const InvitesSuffix = " (invites sent)"

// Notifies reports whether a calendar with this label notifies guests.
func Notifies(label string) bool { return strings.HasSuffix(label, InvitesSuffix) }

// Refusal says why an event may not be moved or cancelled.
type Refusal string

// The reasons an event is refused.
const (
	RefusedAllDay       Refusal = "all_day"
	RefusedEventType    Refusal = "event_type"
	RefusedNotOrganizer Refusal = "not_organizer"
	RefusedSeries       Refusal = "series"
)

// RefusedError means a move or cancel names an event that may not be changed.
type RefusedError struct {
	ID     string
	Reason Refusal
}

func (e RefusedError) Error() string { return "calendar: event cannot be changed: " + e.ID }
