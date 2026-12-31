package calendar

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	gcal "google.golang.org/api/calendar/v3"
	"google.golang.org/api/option"

	"github.com/arunav25/scheduler-agent/internal/when"
)

const (
	maxPages    = 10
	pageSize    = 250
	maxTitle    = 1000
	googleLabel = "google:"
)

// GoogleConfig holds the adapter settings. SendUpdates is "none" or "all".
type GoogleConfig struct{ CalendarID, SendUpdates string }

// TokenFunc returns an HTTP client that signs requests. It returns
// ErrNotSignedIn when no token is usable.
type TokenFunc func(ctx context.Context) (*http.Client, error)

// Google is a Calendar on a Google calendar. Keys of move and cancel are kept
// in the Postgres ledger; a create needs none, because its event id is
// derived from the key. Event titles and descriptions never reach an error
// or a log.
type Google struct {
	cfg  GoogleConfig
	pool *pgxpool.Pool
	tok  TokenFunc
	opts []option.ClientOption

	mu  sync.Mutex
	svc *gcal.Service
}

// NewGoogle returns the adapter. It makes no call: the token loads when the
// first call needs it. Options can set the endpoint, for tests.
func NewGoogle(cfg GoogleConfig, pool *pgxpool.Pool, tok TokenFunc, opts ...option.ClientOption) *Google {
	if cfg.CalendarID == "" {
		cfg.CalendarID = "primary"
	}
	return &Google{cfg: cfg, pool: pool, tok: tok, opts: opts}
}

// Name is the draft label: google:<id>, plus InvitesSuffix if guests are notified.
func (g *Google) Name() string {
	if g.cfg.SendUpdates == "all" {
		return googleLabel + g.cfg.CalendarID + InvitesSuffix
	}
	return g.calLabel()
}

func (g *Google) calLabel() string { return googleLabel + g.cfg.CalendarID }

func (g *Google) updates() string {
	if g.cfg.SendUpdates == "all" {
		return "all"
	}
	return "none"
}

// fail is classify for the adapter's own calls. When the sign-in is no longer
// good it also drops the kept client, so the next call reads the token file
// again and sees a sign-in made since. Other errors keep the client.
func (g *Google) fail(op string, err error) error {
	err = classify(op, err)
	if errors.Is(err, ErrNotSignedIn) {
		g.mu.Lock()
		g.svc = nil
		g.mu.Unlock()
	}
	return err
}

func (g *Google) service(ctx context.Context) (*gcal.Service, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.svc != nil {
		return g.svc, nil
	}
	hc, err := g.tok(ctx)
	if err != nil {
		return nil, err
	}
	hc.Timeout = 30 * time.Second
	svc, err := gcal.NewService(ctx, append([]option.ClientOption{option.WithHTTPClient(hc)}, g.opts...)...)
	if err != nil {
		return nil, fmt.Errorf("calendar: google client: %w", UnavailableError{Cause: ErrNotSignedIn})
	}
	g.svc = svc
	return svc, nil
}

// list reads every page of single (expanded) events in r. Past maxPages it
// fails: a partial list would look free. zone is the calendar's zone.
func (g *Google) list(ctx context.Context, r when.Range) (items []*gcal.Event, zone *time.Location, err error) {
	svc, err := g.service(ctx)
	if err != nil {
		return nil, nil, g.fail("list", err)
	}
	zone = time.UTC
	token := ""
	for page := 0; ; page++ {
		if page == maxPages {
			return nil, nil, fmt.Errorf("calendar: google list: %w", UnavailableError{Cause: fmt.Errorf("google list: more than %d pages", maxPages)})
		}
		call := svc.Events.List(g.cfg.CalendarID).Context(ctx).SingleEvents(true).ShowDeleted(false).
			TimeMin(r.Start.UTC().Format(time.RFC3339)).TimeMax(r.End.UTC().Format(time.RFC3339)).
			MaxResults(pageSize).OrderBy("startTime")
		if token != "" {
			call = call.PageToken(token)
		}
		res, err := call.Do()
		if err != nil {
			return nil, nil, g.fail("list", err)
		}
		if z, err := time.LoadLocation(res.TimeZone); err == nil && res.TimeZone != "" {
			zone = z
		}
		for _, it := range res.Items {
			if it.Status != "cancelled" && it.EventType != "workingLocation" {
				items = append(items, it)
			}
		}
		if token = res.NextPageToken; token == "" {
			return items, zone, nil
		}
	}
}

// ListEvents returns events that overlap r, in start order.
func (g *Google) ListEvents(ctx context.Context, r when.Range) ([]Event, error) {
	items, zone, err := g.list(ctx, r)
	if err != nil {
		return nil, err
	}
	out := make([]Event, 0, len(items))
	for _, it := range items {
		if e, ok := toEvent(it, zone); ok {
			out = append(out, e)
		}
	}
	return out, nil
}

// GetEvent returns one event. A missing, cancelled or malformed id is not found.
func (g *Google) GetEvent(ctx context.Context, id string) (Event, error) {
	svc, err := g.service(ctx)
	if err != nil {
		return Event{}, g.fail("get", err)
	}
	it, err := svc.Events.Get(g.cfg.CalendarID, id).Context(ctx).Do()
	if status(err) == http.StatusBadRequest {
		return Event{}, NotFoundError{ID: id}
	}
	if err != nil {
		return Event{}, withID(g.fail("get", err), id)
	}
	if it.Status == "cancelled" {
		return Event{}, NotFoundError{ID: id}
	}
	e, ok := toEvent(it, time.UTC)
	if !ok {
		return Event{}, NotFoundError{ID: id}
	}
	return e, nil
}

// toEvent converts an item. zone is the calendar's zone, used for all-day
// events and for events that name none. It returns false for an item whose
// times cannot be read.
func toEvent(it *gcal.Event, zone *time.Location) (Event, bool) {
	var ok1, ok2 bool
	e := Event{ID: it.Id, Title: cutRunes(it.Summary, maxTitle), Version: it.Etag, Zone: zone.String()}
	e.Start, e.Zone, ok1 = eventTime(it.Start, zone, e.Zone)
	e.End, _, ok2 = eventTime(it.End, zone, e.Zone)
	if !ok1 || !ok2 || !e.End.After(e.Start) {
		return Event{}, false
	}
	for _, a := range it.Attendees {
		if !a.Self && !a.Resource && a.Email != "" {
			e.Attendees = append(e.Attendees, a.Email)
		}
	}
	e.Refusal, e.Only = eligible(it)
	return e, true
}

// eventTime reads a start or end. A date is midnight in the calendar's zone
// (time.Date, never +24h: a day can have 23 or 25 hours). A date-time has its
// own zone, or the fallback.
func eventTime(d *gcal.EventDateTime, cal *time.Location, fallback string) (time.Time, string, bool) {
	if d == nil {
		return time.Time{}, fallback, false
	}
	if d.DateTime != "" {
		t, err := time.Parse(time.RFC3339, d.DateTime)
		zone := fallback
		if _, err := time.LoadLocation(d.TimeZone); err == nil && d.TimeZone != "" {
			zone = d.TimeZone
		}
		return t.UTC(), zone, err == nil
	}
	day, err := time.Parse(time.DateOnly, d.Date)
	if err != nil {
		return time.Time{}, fallback, false
	}
	return dayStart(day.Year(), day.Month(), day.Day(), cal), cal.String(), true
}

// dayStart is the first instant of a calendar day. If the zone skips
// midnight, it is the first instant that exists on that day.
func dayStart(y int, m time.Month, d int, loc *time.Location) time.Time {
	t := time.Date(y, m, d, 0, 0, 0, 0, loc)
	for t.In(loc).Day() != d {
		t = t.Add(15 * time.Minute)
	}
	return t.UTC()
}

func cutRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// busy reports whether an event blocks its owner: not declined by the owner
// and not marked as free.
func busy(it *gcal.Event) bool {
	if it.Transparency == "transparent" {
		return false
	}
	for _, a := range it.Attendees {
		if a.Self && a.ResponseStatus == "declined" {
			return false
		}
	}
	return true
}

// FreeBusy returns busy spans. Me comes from the event list; every other
// attendee is an email address read with one free/busy query. A guest whose
// calendar cannot be read is unknown.
func (g *Google) FreeBusy(ctx context.Context, attendees []string, r when.Range) (FreeBusy, error) {
	fb := FreeBusy{Busy: map[string][]Busy{}}
	var guests []string
	for _, a := range attendees {
		switch {
		case a == Me:
			items, zone, err := g.list(ctx, r)
			if err != nil {
				return FreeBusy{}, err
			}
			spans := []Busy{}
			for _, it := range items {
				if e, ok := toEvent(it, zone); ok && busy(it) {
					spans = append(spans, Busy{Start: e.Start, End: e.End, EventID: it.Id})
				}
			}
			fb.Busy[Me] = spans
		case strings.Contains(a, "@"):
			guests = append(guests, a)
		default:
			fb.Unknown = append(fb.Unknown, FreeBusyUnknownError{Attendee: a, Reason: "not_readable"})
		}
	}
	if len(guests) > 0 {
		if err := g.guestBusy(ctx, guests, r, &fb); err != nil {
			return FreeBusy{}, err
		}
	}
	sortUnknown(fb.Unknown)
	return fb, nil
}

// freeBusyMax is the most calendars Google accepts in one free/busy query.
const freeBusyMax = 50

// guestBusy reads each guest once, in batches of freeBusyMax. A failed batch
// fails the whole call: a guest is never read as free because a query failed.
func (g *Google) guestBusy(ctx context.Context, guests []string, r when.Range, fb *FreeBusy) error {
	svc, err := g.service(ctx)
	if err != nil {
		return g.fail("freebusy", err)
	}
	var uniq []string
	seen := map[string]bool{}
	for _, a := range guests {
		if k := strings.ToLower(a); !seen[k] {
			seen[k] = true
			uniq = append(uniq, a)
		}
	}
	for len(uniq) > 0 {
		n := min(freeBusyMax, len(uniq))
		if err := g.guestBatch(ctx, svc, uniq[:n], r, fb); err != nil {
			return err
		}
		uniq = uniq[n:]
	}
	return nil
}

func (g *Google) guestBatch(ctx context.Context, svc *gcal.Service, guests []string, r when.Range, fb *FreeBusy) error {
	req := &gcal.FreeBusyRequest{TimeMin: r.Start.UTC().Format(time.RFC3339), TimeMax: r.End.UTC().Format(time.RFC3339)}
	for _, a := range guests {
		req.Items = append(req.Items, &gcal.FreeBusyRequestItem{Id: a})
	}
	res, err := svc.Freebusy.Query(req).Context(ctx).Do()
	if err != nil {
		return g.fail("freebusy", err)
	}
	byLower := map[string]gcal.FreeBusyCalendar{}
	for id, c := range res.Calendars {
		byLower[strings.ToLower(id)] = c
	}
	for _, a := range guests {
		c, found := byLower[strings.ToLower(a)]
		if !found || len(c.Errors) > 0 {
			fb.Unknown = append(fb.Unknown, FreeBusyUnknownError{Attendee: a, Reason: "not_readable"})
			continue
		}
		spans := []Busy{}
		for _, p := range c.Busy {
			s, e1 := time.Parse(time.RFC3339, p.Start)
			e, e2 := time.Parse(time.RFC3339, p.End)
			if e1 != nil || e2 != nil {
				return g.fail("freebusy", fmt.Errorf("bad period"))
			}
			spans = append(spans, Busy{Start: s.UTC(), End: e.UTC()})
		}
		fb.Busy[a] = spans
	}
	return nil
}
