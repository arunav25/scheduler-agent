package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
	"unicode"

	"github.com/arunav25/scheduler-agent/internal/calendar"
	"github.com/arunav25/scheduler-agent/internal/store"
	"github.com/arunav25/scheduler-agent/internal/when"
)

const (
	maxChangeTitle = 200
	maxReason      = 500
)

// details is the stored form of a draft. The store hashes its canonical JSON,
// so any change to any field changes the hash. The old_* fields and version
// are set for move and cancel only. Times are UTC instants; tz is the zone
// the user named.
type details struct {
	Title     string   `json:"title,omitempty"`
	Start     string   `json:"start,omitempty"`
	End       string   `json:"end,omitempty"`
	TZ        string   `json:"tz,omitempty"`
	Attendees []string `json:"attendees,omitempty"`
	EventID   string   `json:"event_id,omitempty"`
	Version   string   `json:"version,omitempty"`
	OldTitle  string   `json:"old_title,omitempty"`
	OldStart  string   `json:"old_start,omitempty"`
	OldEnd    string   `json:"old_end,omitempty"`
}

// draftSpec is what a valid propose_change call asks to save.
type draftSpec struct {
	action  store.Action
	details details
}

// Proposal is a saved draft that waits for the user. Summary is built by code
// from the stored draft. Approve with Hash to commit exactly this draft.
type Proposal struct {
	DraftID string `json:"id"`
	Hash    string `json:"hash"`
	Summary string `json:"summary"`
}

func (a *Agent) proposal(d store.Draft) *Proposal {
	return &Proposal{DraftID: d.ID, Hash: d.Hash, Summary: Summary(d, a.loc)}
}

func invalid(msg string) *toolError {
	return fail("invalid_input", msg, "Fix the input and call the tool again.")
}

func (a *Agent) proposeChange(ctx context.Context, env toolEnv, in json.RawMessage) (any, *toolError) {
	var v struct {
		Action    string   `json:"action"`
		Start     string   `json:"start"`
		Duration  int      `json:"duration_minutes"`
		Zone      string   `json:"zone"`
		Title     string   `json:"title"`
		Attendees []string `json:"attendees"`
		EventID   string   `json:"event_id"`
	}
	if e := decode(in, &v); e != nil {
		return nil, e
	}
	act := store.Action(v.Action)
	switch act {
	case store.ActionCreate:
		switch {
		case v.EventID != "":
			return nil, invalid("event_id is not used when creating an event.")
		case v.Duration < 1 || v.Duration > 480:
			return nil, invalid("duration_minutes must be 1 to 480.")
		case v.Title == "":
			return nil, invalid("title is required when creating an event.")
		}
	case store.ActionMove:
		switch {
		case v.EventID == "":
			return nil, invalid("event_id is required when moving an event.")
		case v.Title != "" || v.Attendees != nil:
			return nil, invalid("A move changes the time only. Do not pass title or attendees.")
		case v.Duration < 0 || v.Duration > 480:
			return nil, invalid("duration_minutes must be 1 to 480.")
		}
	case store.ActionCancel:
		if v.EventID == "" {
			return nil, invalid("event_id is required when cancelling an event.")
		}
		if v.Start != "" || v.Duration != 0 || v.Zone != "" || v.Title != "" || v.Attendees != nil {
			return nil, invalid("A cancel takes only action and event_id.")
		}
	default:
		return nil, invalid("action must be create, move or cancel.")
	}
	if len([]rune(v.Title)) > maxChangeTitle || strings.ContainsFunc(v.Title, func(r rune) bool { return unicode.IsControl(r) || hidden(r) }) {
		return nil, invalid("title must be at most 200 characters, with no control characters.")
	}
	if len(v.Attendees) > maxSlotAttendee {
		return nil, invalid("at most 10 attendees.")
	}
	d := details{Title: v.Title}
	for _, at := range v.Attendees {
		if !validEmail(at) {
			return nil, fail("need_email", "Every attendee must be a valid email address.", "Ask the user for the email address. Never invent one.")
		}
		d.Attendees = append(d.Attendees, at)
	}

	if act != store.ActionCreate {
		ev, terr := a.currentEvent(ctx, v.EventID)
		if terr != nil {
			return nil, terr
		}
		d.EventID, d.Version, d.OldTitle = ev.ID, ev.Version, ev.Title
		d.OldStart, d.OldEnd = utc(ev.Start), utc(ev.End)
		if act == store.ActionCancel {
			d.TZ = ev.Zone
			return draftSpec{act, d}, nil
		}
		if v.Duration == 0 {
			v.Duration = int(ev.End.Sub(ev.Start) / time.Minute)
		}
		d.Attendees = nil
	}

	if _, err := LoadZone(v.Zone); err != nil {
		return nil, invalid("zone must be an IANA zone name.")
	}
	start, err := time.Parse(time.RFC3339, v.Start)
	if err != nil {
		return nil, invalid("start must be an RFC 3339 instant.")
	}
	start = start.UTC()
	if !env.fromThread(start) {
		return nil, fail("unresolved_start", "start is not the start of a slot from find_slots, and not inside a range from resolve_time.",
			"Call resolve_time or find_slots first, and use a slot start or a time inside the resolved range.")
	}
	if !start.After(a.Clock.Now()) {
		return nil, fail("in_the_past", "start is not in the future.", "Ask the user for a later time.")
	}
	end := start.Add(time.Duration(v.Duration) * time.Minute)
	d.Start, d.End, d.TZ = utc(start), utc(end), v.Zone

	ids := append([]string{calendar.Me}, d.Attendees...)
	fb, err := a.Calendar.FreeBusy(ctx, ids, when.Range{Start: start, End: end, Zone: v.Zone})
	if err != nil {
		return nil, calendarFail()
	}
	if busyBesides(fb, d.EventID) {
		return nil, fail("slot_taken", "Someone is busy at that time.", "Call find_slots again and offer the user other times.")
	}
	return draftSpec{act, d}, nil
}

// currentEvent reads the event a move or cancel names. An id the calendar
// cannot parse is not found.
func (a *Agent) currentEvent(ctx context.Context, id string) (calendar.Event, *toolError) {
	ev, err := a.Calendar.GetEvent(ctx, id)
	var nf calendar.NotFoundError
	switch {
	case errors.As(err, &nf):
		return ev, fail("event_not_found", "There is no event with that id.", "Call list_events and use an id from its result.")
	case err != nil:
		return ev, calendarFail()
	}
	return ev, nil
}

// busyBesides reports whether any known attendee is busy in the answer, not
// counting the event being moved. Unknown attendees never block.
func busyBesides(fb calendar.FreeBusy, ignore string) bool {
	for _, spans := range fb.Busy {
		for _, b := range spans {
			if ignore == "" || b.EventID != ignore {
				return true
			}
		}
	}
	return false
}

func validEmail(s string) bool {
	addr, err := mail.ParseAddress(s)
	return err == nil && addr.Address == s && len(s) <= 254
}

func utc(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// fromThread reports whether t is a slot start from a find_slots result, or
// lies inside a range that counts for propose_change. A range with
// start == end is an exact time and allows only that instant.
func (env toolEnv) fromThread(t time.Time) bool {
	if env.slotStarts[t.Unix()] {
		return true
	}
	for _, r := range env.proposable {
		if t.Equal(r.Start) || (!t.Before(r.Start) && t.Before(r.End)) {
			return true
		}
	}
	return false
}

// hidden reports invisible and direction-changing characters.
func hidden(r rune) bool {
	switch {
	case r == 0x061C, r == 0x200E, r == 0x200F, r == 0x2028, r == 0x2029,
		r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

// clean drops control and bidirectional characters and cuts to n characters.
// All text shown to the user passes through it.
func clean(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || hidden(r) {
			return -1
		}
		return r
	}, s)
	return cut(s, n)
}

// Summary describes a draft for the user. It is built from the stored draft
// only, never from model text. Times are in the user's zone; if the draft's
// zone differs, they are shown in it too.
func Summary(d store.Draft, loc *time.Location) string {
	var x details
	if json.Unmarshal(d.Details, &x) != nil {
		return "This draft cannot be read."
	}
	span := func(start, end string) string {
		s, e1 := time.Parse(time.RFC3339, start)
		e, e2 := time.Parse(time.RFC3339, end)
		if e1 != nil || e2 != nil {
			return "unknown time"
		}
		// The zone abbreviation tells apart the two 01:30s of a clock change.
		in := func(z *time.Location) string {
			return fmt.Sprintf("%s to %s (%s)", s.In(z).Format("Mon 2006-01-02 15:04 MST"), e.In(z).Format("15:04 MST"), z)
		}
		out := in(loc)
		if x.TZ != "" && x.TZ != loc.String() {
			if z, err := time.LoadLocation(x.TZ); err == nil {
				out += ", " + in(z)
			}
		}
		return out
	}
	var b strings.Builder
	switch d.Action {
	case store.ActionCreate:
		fmt.Fprintf(&b, "Create \"%s\"\nWhen: %s\n", clean(x.Title, maxChangeTitle), span(x.Start, x.End))
	case store.ActionMove:
		fmt.Fprintf(&b, "Move \"%s\"\nFrom: %s\nTo: %s\n", clean(x.OldTitle, maxChangeTitle), span(x.OldStart, x.OldEnd), span(x.Start, x.End))
	case store.ActionCancel:
		fmt.Fprintf(&b, "Cancel \"%s\"\nWhen: %s\n", clean(x.OldTitle, maxChangeTitle), span(x.OldStart, x.OldEnd))
	}
	if len(x.Attendees) > 0 {
		at := make([]string, len(x.Attendees))
		for i, s := range x.Attendees {
			at[i] = clean(s, 254)
		}
		list := strings.Join(at, ", ")
		fmt.Fprintf(&b, "Attendees: %s\nNot verified (their calendars cannot be read): %s\n", list, list)
	}
	b.WriteString("Guests will not be notified.")
	return b.String()
}
