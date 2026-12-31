package calendar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/arunav25/scheduler-agent/internal/when"
)

// fakeGoogle is a small Google Calendar server on httptest. It keeps events
// in memory, checks If-Match, and records every write. A test can take over
// any request with intercept.
type fakeGoogle struct {
	mu        sync.Mutex
	events    map[string]map[string]any
	etag      int
	writes    []string // "METHOD path ?query"
	ifMatch   []string
	patches   []map[string]any
	intercept func(w http.ResponseWriter, r *http.Request) bool
	lose      bool // apply the next write but answer 500
}

type obj = map[string]any

func newFakeGoogle(t *testing.T, updates string, pool bool) (*Google, *fakeGoogle) {
	t.Helper()
	f := &fakeGoogle{events: map[string]obj{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	tok := func(context.Context) (*http.Client, error) { return srv.Client(), nil }
	g := NewGoogle(GoogleConfig{CalendarID: "primary", SendUpdates: updates}, nil, tok, option.WithEndpoint(srv.URL+"/calendar/v3/"))
	if pool {
		g.pool = testPool(t)
	}
	return g, f
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func gErr(w http.ResponseWriter, code int, reason string) {
	writeJSON(w, code, obj{"error": obj{"code": code, "message": "secret-message alice@example.com", "errors": []obj{{"reason": reason}}}})
}

func (f *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.intercept != nil && f.intercept(w, r) {
		return
	}
	id := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/calendar/v3/calendars/primary/events"), "/")
	var body obj
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
	}
	if r.Method != http.MethodGet {
		f.writes = append(f.writes, r.Method+" "+r.URL.Path+" "+r.URL.Query().Get("sendUpdates"))
		f.ifMatch = append(f.ifMatch, r.Header.Get("If-Match"))
	}
	ev := f.events[id]
	switch {
	case r.Method == http.MethodPost && id == "":
		id, _ = body["id"].(string)
		if f.events[id] != nil {
			gErr(w, 409, "duplicate")
			return
		}
		f.etag++
		body["etag"], body["organizer"], body["status"] = fmt.Sprintf(`"%d"`, f.etag), obj{"self": true}, "confirmed"
		f.events[id] = body
		writeJSON(w, 200, body)
	case ev == nil:
		gErr(w, 404, "notFound")
	case r.Method == http.MethodGet:
		writeJSON(w, 200, ev)
	case r.Header.Get("If-Match") != ev["etag"]:
		gErr(w, 412, "conditionNotMet")
	case r.Method == http.MethodPatch:
		f.patches = append(f.patches, body)
		for k, v := range body {
			ev[k] = v
		}
		f.etag++
		ev["etag"] = fmt.Sprintf(`"%d"`, f.etag)
		if f.lose {
			f.lose = false
			gErr(w, 500, "backendError")
			return
		}
		writeJSON(w, 200, ev)
	case r.Method == http.MethodDelete:
		ev["status"] = "cancelled"
		w.WriteHeader(204)
	}
}

// seed adds a timed event the owner organizes.
func (f *fakeGoogle) seed(id, start, end string, more obj) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.etag++
	ev := obj{"id": id, "etag": fmt.Sprintf(`"%d"`, f.etag), "status": "confirmed", "summary": "Seed", "organizer": obj{"self": true},
		"start": obj{"dateTime": start}, "end": obj{"dateTime": end}}
	for k, v := range more {
		ev[k] = v
	}
	f.events[id] = ev
}

var rng = when.Range{Start: mustT("2026-03-07T00:00:00Z"), End: mustT("2026-03-10T00:00:00Z")}

func mustT(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestGoogleBusyRules(t *testing.T) {
	g, f := newFakeGoogle(t, "", false)
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/events") || r.Method != http.MethodGet {
			return false
		}
		if r.URL.Query().Get("singleEvents") != "true" {
			t.Error("singleEvents is not set")
		}
		timed := func(id, s, e string, more obj) obj {
			ev := obj{"id": id, "status": "confirmed", "start": obj{"dateTime": s}, "end": obj{"dateTime": e}}
			for k, v := range more {
				ev[k] = v
			}
			return ev
		}
		writeJSON(w, 200, obj{"timeZone": "America/New_York", "items": []obj{
			timed("busy", "2026-03-07T10:00:00Z", "2026-03-07T11:00:00Z", obj{"recurringEventId": "series"}),
			timed("zoned", "2026-03-07T12:00:00+02:00", "2026-03-07T13:00:00+02:00", obj{"start": obj{"dateTime": "2026-03-07T12:00:00+02:00", "timeZone": "Europe/Athens"}}),
			timed("cancelled", "2026-03-07T14:00:00Z", "2026-03-07T15:00:00Z", obj{"status": "cancelled"}),
			timed("free", "2026-03-07T14:00:00Z", "2026-03-07T15:00:00Z", obj{"transparency": "transparent"}),
			timed("declined", "2026-03-07T14:00:00Z", "2026-03-07T15:00:00Z", obj{"attendees": []obj{{"self": true, "responseStatus": "declined"}}}),
			timed("where", "2026-03-07T14:00:00Z", "2026-03-07T15:00:00Z", obj{"eventType": "workingLocation"}),
			// 2026-03-08 is the day New York clocks go forward: 23 hours.
			obj{"id": "allday", "status": "confirmed", "start": obj{"date": "2026-03-08"}, "end": obj{"date": "2026-03-09"}},
			obj{"id": "allday-free", "status": "confirmed", "transparency": "transparent", "start": obj{"date": "2026-03-07"}, "end": obj{"date": "2026-03-08"}},
		}})
		return true
	}
	fb, err := g.FreeBusy(context.Background(), []string{Me}, rng)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range fb.Busy[Me] {
		got = append(got, fmt.Sprintf("%s %s-%s", b.EventID, b.Start.Format("01-02T15:04"), b.End.Format("01-02T15:04")))
	}
	want := []string{"busy 03-07T10:00-03-07T11:00", "zoned 03-07T10:00-03-07T11:00", "allday 03-08T05:00-03-09T04:00"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("busy = %v, want %v", got, want)
	}
	evs, _ := g.ListEvents(context.Background(), rng)
	if len(evs) != 6 || evs[1].Zone != "Europe/Athens" || !evs[0].Only || evs[6-2].Refusal != RefusedAllDay {
		t.Errorf("ListEvents = %+v", evs)
	}
}

func TestGoogleListPagesAndBound(t *testing.T) {
	g, f := newFakeGoogle(t, "", false)
	pages := 0
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		pages++
		n := map[string]string{"": "a", "a": "b"}[r.URL.Query().Get("pageToken")]
		item := obj{"id": "e" + n, "status": "confirmed", "start": obj{"dateTime": "2026-03-07T10:00:00Z"}, "end": obj{"dateTime": "2026-03-07T11:00:00Z"}}
		if n == "" {
			item = obj{}
		}
		resp := obj{"items": []obj{item}}
		if n != "" {
			resp["nextPageToken"] = n
		}
		writeJSON(w, 200, resp)
		return true
	}
	evs, err := g.ListEvents(context.Background(), rng)
	if err != nil || len(evs) != 2 || pages != 3 {
		t.Fatalf("paged list: %+v, %v after %d pages", evs, err, pages)
	}
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		writeJSON(w, 200, obj{"items": []obj{}, "nextPageToken": "more"})
		return true
	}
	var un UnavailableError
	if _, err := g.ListEvents(context.Background(), rng); !errors.As(err, &un) {
		t.Errorf("past the page bound: %v, want UnavailableError", err)
	}
}

func TestGoogleGuestFreeBusyErrorIsUnknown(t *testing.T) {
	g, f := newFakeGoogle(t, "", false)
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		writeJSON(w, 200, obj{"calendars": obj{
			"ok@example.com":  obj{"busy": []obj{{"start": "2026-03-07T10:00:00Z", "end": "2026-03-07T11:00:00Z"}}},
			"bad@example.com": obj{"errors": []obj{{"domain": "global", "reason": "notFound"}}},
		}})
		return true
	}
	fb, err := g.FreeBusy(context.Background(), []string{"ok@example.com", "bad@example.com", "gone@example.com"}, rng)
	if err != nil {
		t.Fatal(err)
	}
	if len(fb.Busy["ok@example.com"]) != 1 || len(fb.Busy["bad@example.com"]) != 0 {
		t.Errorf("busy = %+v", fb.Busy)
	}
	if len(fb.Unknown) != 2 || fb.Unknown[0].Attendee != "bad@example.com" || fb.Unknown[1].Attendee != "gone@example.com" {
		t.Errorf("unknown = %+v", fb.Unknown)
	}
}

func TestGoogleRefusals(t *testing.T) {
	g, f := newFakeGoogle(t, "", false)
	f.seed("allday", "", "", obj{"start": obj{"date": "2026-03-08"}, "end": obj{"date": "2026-03-09"}})
	f.seed("birthday", "2026-06-11T10:00:00Z", "2026-06-11T11:00:00Z", obj{"eventType": "birthday"})
	f.seed("theirs", "2026-06-11T10:00:00Z", "2026-06-11T11:00:00Z", obj{"organizer": obj{"self": false}})
	f.seed("series", "2026-06-11T10:00:00Z", "2026-06-11T11:00:00Z", obj{"recurrence": []string{"RRULE:FREQ=DAILY"}})
	f.seed("instance", "2026-06-11T10:00:00Z", "2026-06-11T11:00:00Z", obj{"recurringEventId": "series"})
	for id, want := range map[string]Refusal{"allday": RefusedAllDay, "birthday": RefusedEventType, "theirs": RefusedNotOrganizer, "series": RefusedSeries, "instance": ""} {
		e, err := g.GetEvent(context.Background(), id)
		if err != nil || e.Refusal != want || e.Only != (id == "instance") {
			t.Errorf("%s: refusal %q only %v, %v; want %q", id, e.Refusal, e.Only, err, want)
		}
	}
	t.Run("a move of a series is refused", func(t *testing.T) {
		g.pool = testPool(t)
		_, err := g.Move(context.Background(), "k", "series", `"1"`, mustT("2026-06-12T10:00:00Z"), mustT("2026-06-12T11:00:00Z"))
		var re RefusedError
		if !errors.As(err, &re) || re.Reason != RefusedSeries || len(f.patches) != 0 {
			t.Errorf("err = %v, patches %d", err, len(f.patches))
		}
	})
}

func TestGoogleCreateTwiceMakesOneEvent(t *testing.T) {
	g, f := newFakeGoogle(t, "", false)
	e := Event{Title: "Sync", Start: mustT("2026-06-11T15:00:00Z"), End: mustT("2026-06-11T15:30:00Z"), Zone: "America/New_York", Attendees: []string{"a@example.com"}}
	first, err := g.Create(context.Background(), "key-1", e)
	if err != nil {
		t.Fatal(err)
	}
	second, err := g.Create(context.Background(), "key-1", e)
	if err != nil || fmt.Sprint(second) != fmt.Sprint(first) || len(f.events) != 1 {
		t.Fatalf("second = %+v, %v; first = %+v; events %d", second, err, first, len(f.events))
	}
	if !regexp.MustCompile(`^[a-v0-9]{5,}$`).MatchString(first.ID) || len(first.ID) > 1024 || first.ID != derivedID("key-1") {
		t.Errorf("event id %q is not the derived base32hex id", first.ID)
	}
	if first.Attendees[0] != "a@example.com" || !strings.HasSuffix(f.writes[0], " none") {
		t.Errorf("attendees %v, write %q: guests must not be invited", first.Attendees, f.writes[0])
	}
}

func TestGoogleMoveAndCancelAreSafeToRetry(t *testing.T) {
	g, f := newFakeGoogle(t, "all", true)
	ctx := context.Background()
	f.seed("e1", "2026-06-11T15:00:00Z", "2026-06-11T16:00:00Z", obj{"description": "private notes", "attendees": []obj{{"email": "a@example.com"}}})
	start, end := mustT("2026-06-12T15:00:00Z"), mustT("2026-06-12T16:00:00Z")
	version := f.events["e1"]["etag"].(string)

	// A lost answer: Google applies the PATCH, the caller sees a 5xx.
	f.lose = true
	var un UnavailableError
	if _, err := g.Move(ctx, "mv", "e1", version, start, end); !errors.As(err, &un) {
		t.Fatalf("lost answer: %v, want UnavailableError", err)
	}
	// The retry finds the key on the event and returns it; nothing is patched twice.
	moved, err := g.Move(ctx, "mv", "e1", version, start, end)
	if err != nil || !moved.Start.Equal(start) || len(f.patches) != 1 {
		t.Fatalf("retry: %+v, %v, patches %d", moved, err, len(f.patches))
	}
	p := f.patches[0]
	if len(p) != 3 || p["start"] == nil || p["end"] == nil || p["extendedProperties"] == nil {
		t.Errorf("patch has more than start, end and the key: %v", p)
	}
	if f.ifMatch[0] != version || !strings.HasSuffix(f.writes[0], " all") {
		t.Errorf("If-Match %q, write %q", f.ifMatch[0], f.writes[0])
	}
	// A changed etag is a conflict and leaves no key behind.
	if _, err := g.Move(ctx, "mv2", "e1", version, start, end); !errors.As(err, new(ConflictError)) {
		t.Errorf("stale etag: %v, want ConflictError", err)
	}
	if _, ok, _ := g.Applied(ctx, "mv2"); ok {
		t.Error("a failed move counts as applied")
	}

	// Cancel: twice with one key, then a cancelled event, both succeed.
	version = f.events["e1"]["etag"].(string)
	if err := g.Cancel(ctx, "cx", "e1", version); err != nil {
		t.Fatal(err)
	}
	if err := g.Cancel(ctx, "cx", "e1", version); err != nil || len(f.writes) != 3 {
		t.Errorf("cancel replay: %v, writes %v", err, f.writes)
	}
	if err := g.Cancel(ctx, "cx2", "e1", version); err != nil {
		t.Errorf("cancel of a cancelled event: %v", err)
	}
	if _, ok, err := g.Applied(ctx, "cx2"); !ok || err != nil {
		t.Errorf("Applied(cancel) = %v, %v", ok, err)
	}
}

func TestGoogleErrorClasses(t *testing.T) {
	api := func(code int, reason string) error {
		return &googleapi.Error{Code: code, Errors: []googleapi.ErrorItem{{Reason: reason}}}
	}
	tests := []struct {
		name     string
		err      error
		unavail  bool
		signedIn bool // true: the error says sign in again
	}{
		{"429", api(429, ""), true, false},
		{"401", api(401, ""), true, true},
		{"scope 403", api(403, "insufficientPermissions"), true, true},
		{"other 403", api(403, "forbidden"), false, false},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			err := classify("get", c.err)
			var un UnavailableError
			var inv InvalidError
			if c.unavail != errors.As(err, &un) || (!c.unavail && !errors.As(err, &inv)) {
				t.Fatalf("classify = %v", err)
			}
			if c.signedIn != errors.Is(err, ErrNotSignedIn) {
				t.Errorf("sign-in = %v, want %v", errors.Is(err, ErrNotSignedIn), c.signedIn)
			}
		})
	}
}

func TestGoogleErrorsHoldNoSecrets(t *testing.T) {
	g, f := newFakeGoogle(t, "", true)
	f.seed("e1", "2026-06-11T15:00:00Z", "2026-06-11T16:00:00Z", obj{"summary": "secret-title", "description": "secret-notes"})
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/e1") {
			return false
		}
		gErr(w, 400, "invalid")
		return true
	}
	ctx := context.Background()
	e := Event{Title: "secret-title", Start: mustT("2026-06-11T15:00:00Z"), End: mustT("2026-06-11T16:00:00Z"), Zone: "UTC", Attendees: []string{"alice@example.com"}}
	_, err1 := g.Create(ctx, "k1", e)
	_, err2 := g.Move(ctx, "k2", "e1", `"1"`, e.Start, e.End)
	err3 := g.Cancel(ctx, "k3", "e1", `"1"`)
	_, err4 := g.ListEvents(ctx, rng)
	for i, err := range []error{err1, err2, err3, err4} {
		if err == nil {
			t.Errorf("call %d: want an error", i)
			continue
		}
		for _, s := range []string{"secret", "alice@", "example.com", "http", "127.0.0.1"} {
			if strings.Contains(err.Error(), s) {
				t.Errorf("call %d: error %q holds %q", i, err, s)
			}
		}
	}
}

func TestGoogleGuestsAreQueriedInBatches(t *testing.T) {
	g, f := newFakeGoogle(t, "", false)
	var sizes []int
	failAt := 0 // the query to fail with a server error; 0 for none
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		var req struct{ Items []struct{ Id string } }
		_ = json.NewDecoder(r.Body).Decode(&req)
		sizes = append(sizes, len(req.Items))
		if len(sizes) == failAt {
			gErr(w, 500, "backendError")
			return true
		}
		cals := obj{}
		for _, it := range req.Items {
			cals[it.Id] = obj{"busy": []obj{}}
		}
		writeJSON(w, 200, obj{"calendars": cals})
		return true
	}
	var guests []string
	for i := 0; i < 120; i++ {
		guests = append(guests, fmt.Sprintf("g%d@example.com", i))
	}
	guests = append(guests, "G0@example.com") // the same guest in another case
	fb, err := g.FreeBusy(context.Background(), guests, rng)
	if err != nil || fmt.Sprint(sizes) != "[50 50 20]" || len(fb.Busy) != 120 || len(fb.Unknown) != 0 {
		t.Fatalf("queries %v, %d guests read, unknown %v, err %v", sizes, len(fb.Busy), fb.Unknown, err)
	}
	// A failed batch fails the whole call. No guest is read as free.
	sizes, failAt = nil, 2
	if fb, err = g.FreeBusy(context.Background(), guests, rng); err == nil || len(fb.Busy) != 0 {
		t.Fatalf("a failed batch gave %d guests and err %v", len(fb.Busy), err)
	}
}

func TestGoogleReadsTokenAgainAfterSignInFails(t *testing.T) {
	g, f := newFakeGoogle(t, "", false)
	f.seed("e1", "2026-03-08T10:00:00Z", "2026-03-08T11:00:00Z", nil)
	reads := 0
	inner := g.tok
	g.tok = func(ctx context.Context) (*http.Client, error) { reads++; return inner(ctx) }
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		gErr(w, 401, "authError")
		return true
	}
	ctx := context.Background()
	if _, err := g.GetEvent(ctx, "e1"); !errors.Is(err, ErrNotSignedIn) {
		t.Fatalf("err = %v", err)
	}
	f.intercept = nil // the user signed in again
	if _, err := g.GetEvent(ctx, "e1"); err != nil || reads != 2 {
		t.Fatalf("err = %v, token reads = %d, want 2", err, reads)
	}
}
