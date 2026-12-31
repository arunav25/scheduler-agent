package calendar

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	gcal "google.golang.org/api/calendar/v3"
)

// keyProperty is the private extended property that carries a move's key.
const keyProperty = "sa_key"

// derivedID is the event id of a create: the key's SHA-256 as lower-case
// base32hex without padding. Google accepts a-v and 0-9, 5 to 1024 characters.
func derivedID(key string) string {
	sum := sha256.Sum256([]byte("create:" + key))
	return strings.ToLower(base32.HexEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))
}

// keyMark is what a move writes into keyProperty: a hash, not the key.
func keyMark(key string) string {
	sum := sha256.Sum256([]byte("move:" + key))
	return hex.EncodeToString(sum[:16])
}

func (g *Google) when(t time.Time, zone string) *gcal.EventDateTime {
	d := &gcal.EventDateTime{DateTime: t.UTC().Format(time.RFC3339)}
	if _, err := time.LoadLocation(zone); err == nil && zone != "" {
		d.TimeZone = zone
	}
	return d
}

// Create inserts the event under an id derived from key. If Google answers
// 409, the event exists: that event is the result.
func (g *Google) Create(ctx context.Context, key string, e Event) (Event, error) {
	if err := validateCreate(key, e); err != nil {
		return Event{}, err
	}
	svc, err := g.service(ctx)
	if err != nil {
		return Event{}, classify("create", err)
	}
	id := derivedID(key)
	it := &gcal.Event{Id: id, Summary: e.Title, Start: g.when(e.Start, e.Zone), End: g.when(e.End, e.Zone)}
	for _, a := range e.Attendees {
		it.Attendees = append(it.Attendees, &gcal.EventAttendee{Email: a})
	}
	made, err := svc.Events.Insert(g.cfg.CalendarID, it).SendUpdates(g.updates()).Context(ctx).Do()
	if status(err) == http.StatusConflict {
		made, err = svc.Events.Get(g.cfg.CalendarID, id).Context(ctx).Do()
	}
	if err != nil {
		return Event{}, withID(classify("create", err), id)
	}
	return g.result(made), nil
}

// result converts an event Google returned for a write.
func (g *Google) result(it *gcal.Event) Event {
	e, _ := toEvent(it, time.UTC)
	e.ID = it.Id
	return e
}

// reserve saves the key before a move or cancel. It reports whether the row
// existed already, which means an earlier try may still land.
func (g *Google) reserve(ctx context.Context, key, op, eventID string) (existed bool, err error) {
	tag, err := g.pool.Exec(ctx, `INSERT INTO calendar_keys (key, op, event_id, calendar, result) VALUES ($1, $2, $3, $4, '{}') ON CONFLICT DO NOTHING`,
		key, op, eventID, g.calLabel())
	if err != nil {
		return false, classify(op, err)
	}
	return tag.RowsAffected() == 0, nil
}

// drop removes a row after a definite failure, so it never fakes "applied".
func (g *Google) drop(ctx context.Context, key string) {
	_, _ = g.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM calendar_keys WHERE key = $1`, key)
}

func (g *Google) lookup(ctx context.Context, key string) (op, eventID string, ok bool, err error) {
	err = g.pool.QueryRow(ctx, `SELECT op, event_id FROM calendar_keys WHERE key = $1 AND calendar = $2`, key, g.calLabel()).Scan(&op, &eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, classify("applied", err)
	}
	return op, eventID, true, nil
}

// fetch reads an event by id, including a cancelled one.
func (g *Google) fetch(ctx context.Context, op, id string) (*gcal.Event, error) {
	svc, err := g.service(ctx)
	if err != nil {
		return nil, classify(op, err)
	}
	it, err := svc.Events.Get(g.cfg.CalendarID, id).Context(ctx).Do()
	if status(err) == http.StatusBadRequest {
		return nil, NotFoundError{ID: id}
	}
	if err != nil {
		return nil, withID(classify(op, err), id)
	}
	return it, nil
}

// Applied reports whether a write with key was applied. A move or cancel has
// a ledger row. A create has none: the event with the derived id exists, even
// if it was deleted since.
func (g *Google) Applied(ctx context.Context, key string) (Event, bool, error) {
	op, id, ok, err := g.lookup(ctx, key)
	if err != nil {
		return Event{}, false, err
	}
	if !ok {
		op, id = "create", derivedID(key)
	}
	it, err := g.fetch(ctx, "applied", id)
	var nf NotFoundError
	switch {
	case errors.As(err, &nf):
		// A cancel is applied when its event is gone. Nothing else is.
		return Event{ID: id}, op == "cancel" && ok, nil
	case err != nil:
		return Event{}, false, err
	}
	switch op {
	case "cancel":
		return Event{ID: id}, it.Status == "cancelled", nil
	case "move":
		if it.ExtendedProperties != nil && it.ExtendedProperties.Private[keyProperty] == keyMark(key) {
			return g.result(it), true, nil
		}
		return Event{}, false, nil
	}
	return g.result(it), true, nil
}

// prepare reads the event and refuses one that may not be changed. It
// returns the event as Google has it.
func (g *Google) prepare(ctx context.Context, op, id string) (*gcal.Event, error) {
	it, err := g.fetch(ctx, op, id)
	if err != nil {
		return nil, err
	}
	if it.Status == "cancelled" {
		return it, nil
	}
	if r, _ := eligible(it); r != "" {
		return nil, RefusedError{ID: id, Reason: r}
	}
	return it, nil
}

// settleFailure ends a move or cancel that Google refused with a definite
// answer. If a ledger row existed before this try, an earlier timed-out try
// may have landed late: check once more, and only then drop the row.
func (g *Google) settleFailure(ctx context.Context, key string, existed bool, err error) (Event, bool, error) {
	var nf NotFoundError
	var c ConflictError
	if existed && (errors.As(err, &nf) || errors.As(err, &c)) {
		if e, ok, aerr := g.Applied(ctx, key); aerr != nil {
			return Event{}, false, aerr // unknown: keep the row
		} else if ok {
			return e, true, nil
		}
	}
	var un UnavailableError
	if !errors.As(err, &un) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		g.drop(ctx, key)
	}
	return Event{}, false, err
}

// Move changes start and end with one PATCH that holds If-Match and marks the
// event with the key. Guests, description and links are untouched.
func (g *Google) Move(ctx context.Context, key, id, version string, start, end time.Time) (Event, error) {
	if key == "" {
		return Event{}, InvalidError{"key", "required"}
	}
	if err := validTimes(start, end); err != nil {
		return Event{}, err
	}
	if e, ok, err := g.Applied(ctx, key); err != nil || ok {
		return e, err
	}
	it, err := g.prepare(ctx, "move", id)
	if err == nil && it.Status == "cancelled" {
		err = NotFoundError{ID: id}
	}
	if err != nil {
		return Event{}, err
	}
	existed, err := g.reserve(ctx, key, "move", id)
	if err != nil {
		return Event{}, err
	}
	svc, err := g.service(ctx)
	var got *gcal.Event
	if err == nil {
		patch := &gcal.Event{Start: g.when(start, it.Start.TimeZone), End: g.when(end, it.End.TimeZone),
			ExtendedProperties: &gcal.EventExtendedProperties{Private: map[string]string{keyProperty: keyMark(key)}}}
		call := svc.Events.Patch(g.cfg.CalendarID, id, patch).SendUpdates(g.updates()).Context(ctx)
		call.Header().Set("If-Match", version)
		got, err = call.Do()
	}
	if err != nil {
		e, ok, err := g.settleFailure(ctx, key, existed, withID(classify("move", err), id))
		if ok {
			return e, nil
		}
		return Event{}, err
	}
	return g.result(got), nil
}

// Cancel deletes the event with If-Match. An event that is already cancelled
// or gone is a success.
func (g *Google) Cancel(ctx context.Context, key, id, version string) error {
	if key == "" {
		return InvalidError{"key", "required"}
	}
	if _, ok, err := g.Applied(ctx, key); err != nil || ok {
		return err
	}
	it, err := g.prepare(ctx, "cancel", id)
	if err != nil {
		return err
	}
	existed, err := g.reserve(ctx, key, "cancel", id)
	if err != nil {
		return err
	}
	if it.Status == "cancelled" {
		return nil
	}
	svc, err := g.service(ctx)
	if err == nil {
		call := svc.Events.Delete(g.cfg.CalendarID, id).SendUpdates(g.updates()).Context(ctx)
		call.Header().Set("If-Match", version)
		err = call.Do()
	}
	if status(err) == http.StatusGone {
		return nil
	}
	if err != nil {
		_, ok, err := g.settleFailure(ctx, key, existed, withID(classify("cancel", err), id))
		if ok {
			return nil
		}
		return err
	}
	return nil
}
