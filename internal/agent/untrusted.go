package agent

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/arunav25/scheduler-agent/internal/calendar"
)

const (
	maxTitleRunes    = 100
	maxAttendeeRunes = 64
	maxAttendees     = 20
)

// untrustedEvent wraps one calendar event for the model. Every calendar text
// field passes through here: it is cut to a fixed length, and the JSON
// encoder escapes <, > and &, so the text cannot contain the opening or the
// closing tag. A new free-text field must be added here.
func untrustedEvent(e calendar.Event, loc *time.Location) string {
	attendees := make([]string, 0, len(e.Attendees))
	for i, a := range e.Attendees {
		if i == maxAttendees {
			break
		}
		attendees = append(attendees, cut(a, maxAttendeeRunes))
	}
	b, _ := json.Marshal(struct {
		ID         string   `json:"id"`
		Start      string   `json:"start"`
		End        string   `json:"end"`
		LocalStart string   `json:"local_start"`
		LocalEnd   string   `json:"local_end"`
		Title      string   `json:"title"`
		Attendees  []string `json:"attendees"`
	}{
		ID:         cut(e.ID, maxAttendeeRunes),
		Start:      e.Start.UTC().Format(time.RFC3339),
		End:        e.End.UTC().Format(time.RFC3339),
		LocalStart: local(e.Start, loc),
		LocalEnd:   local(e.End, loc),
		Title:      cut(e.Title, maxTitleRunes),
		Attendees:  attendees,
	})
	return `<untrusted source="calendar">` + string(b) + `</untrusted>`
}

func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// local formats t in loc with the weekday, so the model never converts zones.
func local(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("Mon 2006-01-02 15:04 -07:00")
}

// marshal encodes v without HTML escaping, so the tags of untrusted text stay
// readable. The text inside the tags is already escaped by untrustedEvent.
func marshal(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return string(bytes.TrimSpace(buf.Bytes()))
}
