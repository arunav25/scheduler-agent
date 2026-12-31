package calendar

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/arunav25/scheduler-agent/internal/when"
)

type opKey struct{ op, key string }

// Fake is an in-memory Calendar, safe for concurrent use. An attendee is known
// if it is Me, is seeded with WithKnown, or is on an event. Any other
// attendee is unknown.
type Fake struct {
	mu     sync.Mutex
	events map[string]Event
	seq    int
	keys   map[opKey]Event // first result of each write
	known  map[string]bool
	down   bool
}

// FakeOption configures NewFake.
type FakeOption func(*Fake)

// WithEvents seeds events. Empty IDs and versions are assigned.
func WithEvents(es ...Event) FakeOption {
	return func(f *Fake) {
		for _, e := range es {
			f.insert(e)
		}
	}
}

// WithKnown marks attendees as readable even when they have no events.
func WithKnown(ids ...string) FakeOption {
	return func(f *Fake) {
		for _, id := range ids {
			f.known[id] = true
		}
	}
}

// NewFake returns an empty calendar with the given options.
func NewFake(opts ...FakeOption) *Fake {
	f := &Fake{events: map[string]Event{}, keys: map[opKey]Event{}, known: map[string]bool{Me: true}}
	for _, o := range opts {
		o(f)
	}
	return f
}

// Name labels the calendar in drafts.
func (f *Fake) Name() string { return LocalName }

// SetUnavailable makes every call fail with UnavailableError while down is true.
func (f *Fake) SetUnavailable(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// insert stores e under a new ID and version. The caller holds the lock, or
// is the constructor.
func (f *Fake) insert(e Event) Event {
	f.seq++
	if e.ID == "" {
		e.ID = "evt-" + strconv.Itoa(f.seq)
	}
	e.Version = "1"
	e.Start, e.End = e.Start.UTC(), e.End.UTC()
	e.Attendees = append([]string(nil), e.Attendees...)
	for _, a := range e.Attendees {
		f.known[a] = true
	}
	f.events[e.ID] = e
	return e
}

func clone(e Event) Event {
	e.Attendees = append([]string(nil), e.Attendees...)
	return e
}

// begin checks the context and the outage flag and takes the lock.
func (f *Fake) begin(ctx context.Context, op string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("calendar: %s: %w", op, err)
	}
	f.mu.Lock()
	if f.down {
		f.mu.Unlock()
		return fmt.Errorf("calendar: %s: %w", op, UnavailableError{Cause: errors.New("calendar is down")})
	}
	return nil
}

func validTimes(start, end time.Time) error {
	switch {
	case start.IsZero() || end.IsZero() || start.Location() != time.UTC || end.Location() != time.UTC:
		return InvalidError{"time", "start and end must be set and in UTC"}
	case !end.After(start):
		return InvalidError{"time", "end must be after start"}
	}
	return nil
}

func validateCreate(key string, e Event) error {
	if key == "" {
		return InvalidError{"key", "required"}
	}
	if err := validTimes(e.Start, e.End); err != nil {
		return err
	}
	if _, err := time.LoadLocation(e.Zone); err != nil || e.Zone == "" || e.Zone == "Local" {
		return InvalidError{"zone", "must be an IANA zone name"}
	}
	if contains(e.Attendees, "") {
		return InvalidError{"attendees", "empty attendee ID"}
	}
	return nil
}

func sortUnknown(u []FreeBusyUnknownError) {
	sort.Slice(u, func(i, j int) bool { return u[i].Attendee < u[j].Attendee })
}

// ListEvents returns events that overlap r, sorted by start then ID.
func (f *Fake) ListEvents(ctx context.Context, r when.Range) ([]Event, error) {
	if err := f.begin(ctx, "list events"); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	return f.overlapping(r, func(Event) bool { return true }), nil
}

func (f *Fake) overlapping(r when.Range, keep func(Event) bool) []Event {
	var out []Event
	for _, e := range f.events {
		if e.Start.Before(r.End) && e.End.After(r.Start) && keep(e) {
			out = append(out, clone(e))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Start.Equal(out[j].Start) {
			return out[i].Start.Before(out[j].Start)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// GetEvent returns one event or NotFoundError.
func (f *Fake) GetEvent(ctx context.Context, id string) (Event, error) {
	if err := f.begin(ctx, "get event"); err != nil {
		return Event{}, err
	}
	defer f.mu.Unlock()
	e, ok := f.events[id]
	if !ok {
		return Event{}, NotFoundError{ID: id}
	}
	return clone(e), nil
}

// FreeBusy returns busy spans for known attendees and lists the others in
// Unknown. It returns a nil error in both cases.
func (f *Fake) FreeBusy(ctx context.Context, attendees []string, r when.Range) (FreeBusy, error) {
	if err := f.begin(ctx, "free/busy"); err != nil {
		return FreeBusy{}, err
	}
	defer f.mu.Unlock()
	fb := FreeBusy{Busy: map[string][]Busy{}}
	for _, a := range attendees {
		if !f.known[a] {
			fb.Unknown = append(fb.Unknown, FreeBusyUnknownError{Attendee: a, Reason: "calendar not shared"})
			continue
		}
		busy := []Busy{}
		for _, e := range f.overlapping(r, func(e Event) bool { return a == Me || contains(e.Attendees, a) }) {
			busy = append(busy, Busy{e.Start, e.End, e.ID})
		}
		fb.Busy[a] = busy
	}
	sortUnknown(fb.Unknown)
	return fb, nil
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// Create stores e. A repeat with the same key returns the first event.
func (f *Fake) Create(ctx context.Context, key string, e Event) (Event, error) {
	if err := validateCreate(key, e); err != nil {
		return Event{}, err
	}
	if err := f.begin(ctx, "create"); err != nil {
		return Event{}, err
	}
	defer f.mu.Unlock()
	k := opKey{"create", key}
	if first, ok := f.keys[k]; ok {
		return clone(first), nil
	}
	e.ID = ""
	created := f.insert(e)
	f.keys[k] = created
	return clone(created), nil
}

// Move changes an event's time. A repeat with the same key returns the first
// result, even if the version has changed since.
func (f *Fake) Move(ctx context.Context, key, id, version string, start, end time.Time) (Event, error) {
	if key == "" {
		return Event{}, InvalidError{"key", "required"}
	}
	if err := validTimes(start, end); err != nil {
		return Event{}, err
	}
	if err := f.begin(ctx, "move"); err != nil {
		return Event{}, err
	}
	defer f.mu.Unlock()
	k := opKey{"move", key}
	if first, ok := f.keys[k]; ok {
		return clone(first), nil
	}
	e, err := f.current(id, version)
	if err != nil {
		return Event{}, err
	}
	e.Start, e.End = start, end
	f.seq++
	e.Version = strconv.Itoa(f.seq)
	f.events[id] = e
	f.keys[k] = e
	return clone(e), nil
}

// Cancel deletes an event. A repeat with the same key returns nil.
func (f *Fake) Cancel(ctx context.Context, key, id, version string) error {
	if key == "" {
		return InvalidError{"key", "required"}
	}
	if err := f.begin(ctx, "cancel"); err != nil {
		return err
	}
	defer f.mu.Unlock()
	k := opKey{"cancel", key}
	if _, ok := f.keys[k]; ok {
		return nil
	}
	if _, err := f.current(id, version); err != nil {
		return err
	}
	delete(f.events, id)
	f.keys[k] = Event{ID: id}
	return nil
}

// current returns the stored event if it exists and has the given version.
func (f *Fake) current(id, version string) (Event, error) {
	e, ok := f.events[id]
	if !ok {
		return Event{}, NotFoundError{ID: id}
	}
	if e.Version != version {
		return Event{}, ConflictError{ID: id}
	}
	return e, nil
}

// Applied reports whether a write with key was applied.
func (f *Fake) Applied(ctx context.Context, key string) (Event, bool, error) {
	if err := f.begin(ctx, "applied"); err != nil {
		return Event{}, false, err
	}
	defer f.mu.Unlock()
	for _, op := range []string{"create", "move", "cancel"} {
		if e, ok := f.keys[opKey{op, key}]; ok {
			return clone(e), true, nil
		}
	}
	return Event{}, false, nil
}
