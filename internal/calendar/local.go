package calendar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arunav25/scheduler-agent/internal/when"
)

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Local is a Calendar stored in Postgres. It knows only Me: it cannot read
// anyone else's calendar, so every other attendee is unknown, whether on an
// event or not. An event and its idempotency key are written in one
// transaction. The tables come from the store's migrations.
type Local struct{ pool *pgxpool.Pool }

// Name labels the calendar in drafts.
func (l *Local) Name() string { return LocalName }

// NewLocal returns a calendar on an open pool.
func NewLocal(pool *pgxpool.Pool) *Local { return &Local{pool: pool} }

const eventCols = `id, title, start_at, end_at, zone, attendees, version`

func scanEvent(row pgx.Row) (Event, error) {
	var e Event
	var v int64
	if err := row.Scan(&e.ID, &e.Title, &e.Start, &e.End, &e.Zone, &e.Attendees, &v); err != nil {
		return Event{}, err
	}
	e.Start, e.End, e.Version = e.Start.UTC(), e.End.UTC(), strconv.FormatInt(v, 10)
	return e, nil
}

// unavailable hides a database error. The cause never holds event text.
func unavailable(op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("calendar: %s: %w", op, err)
	}
	return fmt.Errorf("calendar: %s: %w", op, UnavailableError{Cause: err})
}

// ListEvents returns events that overlap r, sorted by start then ID.
func (l *Local) ListEvents(ctx context.Context, r when.Range) ([]Event, error) {
	rows, err := l.pool.Query(ctx, `SELECT `+eventCols+` FROM events WHERE start_at < $2 AND end_at > $1 ORDER BY start_at, id`, r.Start, r.End)
	if err != nil {
		return nil, unavailable("list events", err)
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, unavailable("list events", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, unavailable("list events", err)
	}
	return out, nil
}

// GetEvent returns one event or NotFoundError. An id that is not a UUID is
// not found.
func (l *Local) GetEvent(ctx context.Context, id string) (Event, error) {
	if !uuidRE.MatchString(id) {
		return Event{}, NotFoundError{ID: id}
	}
	e, err := scanEvent(l.pool.QueryRow(ctx, `SELECT `+eventCols+` FROM events WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, NotFoundError{ID: id}
	}
	if err != nil {
		return Event{}, unavailable("get event", err)
	}
	return e, nil
}

// FreeBusy returns the busy spans of Me. Every other attendee is unknown.
func (l *Local) FreeBusy(ctx context.Context, attendees []string, r when.Range) (FreeBusy, error) {
	fb := FreeBusy{Busy: map[string][]Busy{}}
	for _, a := range attendees {
		if a != Me {
			fb.Unknown = append(fb.Unknown, FreeBusyUnknownError{Attendee: a, Reason: "not_readable"})
			continue
		}
		evs, err := l.ListEvents(ctx, r)
		if err != nil {
			return FreeBusy{}, err
		}
		busy := []Busy{}
		for _, e := range evs {
			busy = append(busy, Busy{e.Start, e.End, e.ID})
		}
		fb.Busy[Me] = busy
	}
	sortUnknown(fb.Unknown)
	return fb, nil
}

// write runs fn in a transaction after it saves key. If the key is already
// saved, it returns the first result and changes nothing. fn returns the
// event to store as the result.
func (l *Local) write(ctx context.Context, op, key, id string, fn func(tx pgx.Tx) (Event, error)) (Event, error) {
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		return Event{}, unavailable(op, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// The key is saved first. A concurrent writer with the same key waits
	// here until the first one commits or rolls back.
	if id == "" {
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()`).Scan(&id); err != nil {
			return Event{}, unavailable(op, err)
		}
	}
	tag, err := tx.Exec(ctx, `INSERT INTO calendar_keys (key, op, event_id, result) VALUES ($1, $2, $3, '{}') ON CONFLICT DO NOTHING`, key, op, id)
	if err != nil {
		return Event{}, unavailable(op, err)
	}
	if tag.RowsAffected() == 0 {
		e, _, err := applied(ctx, tx, key)
		if err != nil {
			return Event{}, unavailable(op, err)
		}
		return e, nil
	}
	e, err := fn(tx)
	if err != nil {
		return Event{}, err
	}
	res := []byte("{}")
	if op != "cancel" {
		if res, err = json.Marshal(e); err != nil {
			return Event{}, fmt.Errorf("calendar: %s: %w", op, err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE calendar_keys SET result = $2 WHERE key = $1`, key, res); err != nil {
		return Event{}, unavailable(op, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Event{}, unavailable(op, err)
	}
	return e, nil
}

// Create stores e. A repeat with the same key returns the first event.
func (l *Local) Create(ctx context.Context, key string, e Event) (Event, error) {
	if err := validateCreate(key, e); err != nil {
		return Event{}, err
	}
	// The event gets the id the key was saved with.
	return l.write(ctx, "create", key, "", func(tx pgx.Tx) (Event, error) {
		var v int64
		err := tx.QueryRow(ctx, `INSERT INTO events (id, title, start_at, end_at, zone, attendees)
			VALUES ((SELECT event_id FROM calendar_keys WHERE key = $1)::uuid, $2, $3, $4, $5, $6) RETURNING id, version`,
			key, e.Title, e.Start, e.End, e.Zone, nonNil(e.Attendees)).Scan(&e.ID, &v)
		if err != nil {
			return Event{}, unavailable("create", err)
		}
		e.Version = strconv.FormatInt(v, 10)
		e.Attendees = append([]string(nil), e.Attendees...)
		return e, nil
	})
}

// Move changes an event's time. A repeat with the same key returns the first
// result, even if the version has changed since.
func (l *Local) Move(ctx context.Context, key, id, version string, start, end time.Time) (Event, error) {
	if key == "" {
		return Event{}, InvalidError{"key", "required"}
	}
	if err := validTimes(start, end); err != nil {
		return Event{}, err
	}
	if !uuidRE.MatchString(id) {
		return Event{}, NotFoundError{ID: id}
	}
	return l.write(ctx, "move", key, id, func(tx pgx.Tx) (Event, error) {
		v, err := strconv.ParseInt(version, 10, 64)
		if err != nil {
			return Event{}, ConflictError{ID: id}
		}
		e, err := scanEvent(tx.QueryRow(ctx, `UPDATE events SET start_at = $3, end_at = $4, version = version + 1
			WHERE id = $1 AND version = $2 RETURNING `+eventCols, id, v, start, end))
		return e, l.classify(ctx, tx, "move", id, err)
	})
}

// Cancel deletes an event. A repeat with the same key returns nil.
func (l *Local) Cancel(ctx context.Context, key, id, version string) error {
	if key == "" {
		return InvalidError{"key", "required"}
	}
	if !uuidRE.MatchString(id) {
		return NotFoundError{ID: id}
	}
	_, err := l.write(ctx, "cancel", key, id, func(tx pgx.Tx) (Event, error) {
		v, err := strconv.ParseInt(version, 10, 64)
		if err != nil {
			return Event{}, ConflictError{ID: id}
		}
		var gone string
		err = tx.QueryRow(ctx, `DELETE FROM events WHERE id = $1 AND version = $2 RETURNING id`, id, v).Scan(&gone)
		return Event{ID: id}, l.classify(ctx, tx, "cancel", id, err)
	})
	return err
}

// classify turns a write that changed no row into NotFoundError or
// ConflictError, and any other failure into UnavailableError.
func (l *Local) classify(ctx context.Context, tx pgx.Tx, op, id string, err error) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return unavailable(op, err)
	}
	var one int
	switch err := tx.QueryRow(ctx, `SELECT 1 FROM events WHERE id = $1`, id).Scan(&one); {
	case errors.Is(err, pgx.ErrNoRows):
		return NotFoundError{ID: id}
	case err != nil:
		return unavailable(op, err)
	}
	return ConflictError{ID: id}
}

// Applied reports whether a write with key was applied.
func (l *Local) Applied(ctx context.Context, key string) (Event, bool, error) {
	e, ok, err := applied(ctx, l.pool, key)
	if err != nil {
		return Event{}, false, unavailable("applied", err)
	}
	return e, ok, nil
}

type queryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func applied(ctx context.Context, q queryer, key string) (Event, bool, error) {
	var op, id string
	var res []byte
	err := q.QueryRow(ctx, `SELECT op, event_id, result FROM calendar_keys WHERE key = $1`, key).Scan(&op, &id, &res)
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, false, nil
	}
	if err != nil {
		return Event{}, false, err
	}
	if op == "cancel" {
		return Event{ID: id}, true, nil
	}
	var e Event
	if err := json.Unmarshal(res, &e); err != nil {
		return Event{}, false, err
	}
	return e, true, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
