package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"slices"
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
	// Calendar is the label of the calendar the draft was made for. Empty
	// means local, for drafts saved before calendars had labels.
	Calendar string `json:"calendar,omitempty"`
	// OnlyThis marks one occurrence of a recurring series.
	OnlyThis bool `json:"only_this,omitempty"`
	// Unread lists guests whose calendars could not be read when the draft
	// was made. They do not block the commit, as the user was told.
	Unread []string `json:"unread,omitempty"`
}

// refusalText is what the model hears when an event may not be changed.
var refusalText = map[calendar.Refusal]string{
	calendar.RefusedAllDay:       "All-day events cannot be changed here.",
	calendar.RefusedSeries:       "This is a recurring series; only one occurrence can be changed.",
	calendar.RefusedNotOrganizer: "Only events you organize can be changed.",
	calendar.RefusedEventType:    "This event type cannot be changed.",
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
	d := details{Title: v.Title, Calendar: a.Calendar.Name()}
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
		if ev.Refusal != "" {
			return nil, fail("not_changeable", refusalText[ev.Refusal], "Tell the user and offer another option.")
		}
		d.EventID, d.Version, d.OldTitle, d.OnlyThis = ev.ID, ev.Version, ev.Title, ev.Only
		d.OldStart, d.OldEnd = utc(ev.Start), utc(ev.End)
		if act == store.ActionCancel {
			d.TZ = ev.Zone
			return draftSpec{act, d}, nil
		}
		if v.Duration == 0 {
			v.Duration = int(ev.End.Sub(ev.Start) / time.Minute)
		}
		d.Attendees = ev.Attendees // a move checks the event's guests too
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
		return nil, calendarFail(err)
	}
	oldStart, _ := time.Parse(time.RFC3339, d.OldStart)
	oldEnd, _ := time.Parse(time.RFC3339, d.OldEnd)
	if busyBesides(fb, d.EventID, oldStart, oldEnd) {
		return nil, fail("slot_taken", "Someone is busy at that time.", "Call find_slots again and offer the user other times.")
	}
	for _, u := range fb.Unknown {
		d.Unread = append(d.Unread, u.Attendee)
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
		return ev, calendarFail(err)
	}
	return ev, nil
}

// busyBesides reports whether any known attendee is busy in the answer, not
// counting the event being moved. Unknown attendees never block. The owner's
// busy time names the moved event, so it is skipped by id. A guest's busy time
// cannot name it: time inside the old slot is unknown, not busy, and time
// outside it, even the outside part of a span that straddles it, is busy.
func busyBesides(fb calendar.FreeBusy, ignore string, oldStart, oldEnd time.Time) bool {
	for who, spans := range fb.Busy {
		for _, b := range spans {
			switch {
			case ignore == "":
				return true
			case who == calendar.Me:
				if b.EventID != ignore {
					return true
				}
			case b.Start.Before(oldStart) || b.End.After(oldEnd):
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
	fmt.Fprintf(&b, "Calendar: %s\n", calendarText(x.Calendar))
	switch d.Action {
	case store.ActionCreate:
		fmt.Fprintf(&b, "Create \"%s\"\nWhen: %s\n", titleText(x.Title), span(x.Start, x.End))
	case store.ActionMove:
		fmt.Fprintf(&b, "Move \"%s\"\nFrom: %s\nTo: %s\n", titleText(x.OldTitle), span(x.OldStart, x.OldEnd), span(x.Start, x.End))
	case store.ActionCancel:
		fmt.Fprintf(&b, "Cancel \"%s\"\nWhen: %s\n", titleText(x.OldTitle), span(x.OldStart, x.OldEnd))
	}
	if x.OnlyThis {
		b.WriteString("Only this occurrence.\n")
	}
	if len(x.Attendees) > 0 {
		fmt.Fprintf(&b, "Attendees: %s\n", cleanList(x.Attendees))
		unread := x.Unread
		if x.Calendar == "" { // saved before labels: the local calendar reads no guest
			unread = x.Attendees
		}
		if d.Action == store.ActionMove && len(unread) < len(x.Attendees) {
			fmt.Fprintf(&b, "Guests checked: %s\n", cleanList(slicesDiff(x.Attendees, unread)))
		}
		if len(unread) > 0 {
			fmt.Fprintf(&b, "Not verified (their calendars cannot be read): %s\n", cleanList(unread))
		}
	}
	if calendar.Notifies(x.Calendar) {
		b.WriteString("Guests will be notified.")
	} else {
		b.WriteString("Guests will not be notified.")
	}
	return b.String()
}

func titleText(t string) string {
	if t = clean(t, maxChangeTitle); t == "" {
		return "(no title)"
	}
	return t
}

// calendarText names the calendar of a draft for the user.
func calendarText(label string) string {
	id, ok := strings.CutPrefix(strings.TrimSuffix(label, calendar.InvitesSuffix), "google:")
	if !ok {
		return "local"
	}
	return "Google (" + clean(id, 100) + ")"
}

func cleanList(ss []string) string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = clean(s, 254)
	}
	return strings.Join(out, ", ")
}

func slicesDiff(all, drop []string) []string {
	var out []string
	for _, s := range all {
		if !slices.Contains(drop, s) {
			out = append(out, s)
		}
	}
	return out
}
