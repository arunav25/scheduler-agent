// Package slots finds and ranks meeting slots from busy intervals. It is pure:
// it reads no clock, loads no zone and does no I/O.
package slots

import (
	"fmt"
	"sort"
	"time"

	"github.com/arunav25/scheduler-agent/internal/when"
)

const (
	grid          = 15 * time.Minute // slots start on quarter-hour marks of the local clock
	maxRangeDays  = 62
	maxAttendees  = 50
	maxBuffer     = 4 * time.Hour
	defaultMax    = 5
	maxResults    = 20
	defaultStart  = 9 * 60
	defaultEnd    = 17 * 60
	minutesPerDay = 24 * 60
)

// Constraints limit where slots may fall. Times of day are minutes after local
// midnight in Loc.
type Constraints struct {
	Loc        *time.Location // working-hours zone (required)
	Days       []time.Weekday // default Monday to Friday
	DayStart   int            // default 09:00
	DayEnd     int            // default 17:00; 1440 is the end of the day
	Earliest   int            // optional time-of-day floor; 0 means none
	Latest     int            // optional ceiling; 0 means none
	Buffer     time.Duration  // padding on both sides of busy time
	MaxResults int            // default 5, at most 20
}

// Attendee is one person whose busy time counts.
type Attendee struct {
	ID      string
	Loc     *time.Location // nil: hours are not checked for this person
	Busy    []Interval
	Unknown bool // availability could not be read; Busy is ignored
}

// Slot is one offered time, in UTC.
type Slot struct {
	Start, End time.Time
	Zone       string   // zone of the working hours
	Reasons    []string // at least one
}

// Result holds ranked slots and the attendees whose availability is unverified.
type Result struct {
	Slots   []Slot
	Unknown []string // sorted
}

// ValidationError means an input is out of bounds.
type ValidationError struct{ Field, Reason string }

func (e ValidationError) Error() string { return "invalid " + e.Field + ": " + e.Reason }

// Find returns ranked, non-overlapping slots of the given duration inside r.
//
// Callers must treat a calendar's unavailable error as an error. They must not
// pass an empty busy list in its place. Mark the attendee Unknown instead.
func Find(r when.Range, duration time.Duration, c Constraints, as []Attendee) (Result, error) {
	c, err := validate(r, duration, c, as)
	if err != nil {
		return Result{}, err
	}

	var busy []Interval
	var unknown []string
	for _, a := range as {
		if a.Unknown {
			unknown = append(unknown, a.ID)
			continue
		}
		for _, iv := range a.Busy {
			busy = append(busy, Interval{iv.Start.Add(-c.Buffer), iv.End.Add(c.Buffer)})
		}
	}
	sort.Strings(unknown)
	busy = merge(busy)

	var cands []candidate
	for _, w := range windows(r, c) {
		cands = append(cands, candidates(w, busy, duration, c.Loc)...)
	}
	for i := range cands {
		cands[i].outside = outsideFor(cands[i], as)
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if (len(a.outside) > 0) != (len(b.outside) > 0) {
			return len(b.outside) > 0
		}
		if a.fragments != b.fragments {
			return !a.fragments
		}
		if !a.iv.Start.Equal(b.iv.Start) {
			return a.iv.Start.Before(b.iv.Start)
		}
		return a.iv.End.Before(b.iv.End)
	})

	earliest := time.Time{}
	for _, cd := range cands {
		if earliest.IsZero() || cd.iv.Start.Before(earliest) {
			earliest = cd.iv.Start
		}
	}
	hasZones := false
	for _, a := range as {
		hasZones = hasZones || a.Loc != nil
	}

	res := Result{Unknown: unknown}
	var chosen []Interval
pick:
	for _, cd := range cands {
		for _, iv := range chosen {
			if cd.iv.overlaps(iv) {
				continue pick
			}
		}
		if len(res.Slots) == c.MaxResults {
			break
		}
		chosen = append(chosen, cd.iv)
		var reasons []string
		if cd.iv.Start.Equal(earliest) {
			reasons = append(reasons, "earliest available")
		}
		if cd.flush {
			reasons = append(reasons, "flush against an existing meeting")
		}
		if hasZones && len(cd.outside) == 0 {
			reasons = append(reasons, "inside working hours for all attendees")
		}
		for _, id := range cd.outside {
			reasons = append(reasons, "outside working hours for "+id)
		}
		for _, id := range unknown {
			reasons = append(reasons, "availability not verified for "+id)
		}
		if len(reasons) == 0 {
			reasons = append(reasons, "free for all attendees")
		}
		res.Slots = append(res.Slots, Slot{Start: cd.iv.Start, End: cd.iv.End, Zone: c.Loc.String(), Reasons: reasons})
	}
	return res, nil
}

func validate(r when.Range, d time.Duration, c Constraints, as []Attendee) (Constraints, error) {
	bad := func(f, why string) (Constraints, error) { return c, ValidationError{f, why} }
	isUTC := func(t time.Time) bool { return !t.IsZero() && t.Location() == time.UTC }
	switch {
	case !isUTC(r.Start) || !isUTC(r.End) || !r.End.After(r.Start):
		return bad("range", "start and end must be UTC and end after start")
	case r.End.Sub(r.Start) > maxRangeDays*24*time.Hour:
		return bad("range", fmt.Sprintf("longer than %d days", maxRangeDays))
	case d <= 0 || d > 24*time.Hour:
		return bad("duration", "must be above 0 and at most 24h")
	case c.Loc == nil:
		return bad("loc", "required")
	case c.MaxResults < 0 || c.MaxResults > maxResults:
		return bad("max_results", fmt.Sprintf("at most %d", maxResults))
	case c.Buffer < 0 || c.Buffer > maxBuffer:
		return bad("buffer", "must be between 0 and 4h")
	case len(as) == 0 || len(as) > maxAttendees:
		return bad("attendees", fmt.Sprintf("need 1 to %d", maxAttendees))
	}
	if c.MaxResults == 0 {
		c.MaxResults = defaultMax
	}
	if len(c.Days) == 0 {
		c.Days = []time.Weekday{time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday}
	}
	if c.DayStart == 0 && c.DayEnd == 0 {
		c.DayStart, c.DayEnd = defaultStart, defaultEnd
	}
	switch {
	case c.DayStart < 0 || c.DayEnd > minutesPerDay || c.DayStart >= c.DayEnd:
		return bad("hours", "need 0 <= start < end <= 1440")
	case c.Earliest < 0 || c.Latest < 0 || c.Latest > minutesPerDay || (c.Latest != 0 && c.Earliest >= c.Latest):
		return bad("time_of_day", "need 0 <= earliest < latest <= 1440")
	}
	seen := map[string]bool{}
	for _, a := range as {
		if a.ID == "" || seen[a.ID] {
			return bad("attendees", "IDs must be unique and not empty")
		}
		seen[a.ID] = true
		for _, iv := range a.Busy {
			if !isUTC(iv.Start) || !isUTC(iv.End) || !iv.End.After(iv.Start) {
				return bad("busy", "intervals must be UTC with end after start")
			}
		}
	}
	return c, nil
}

// windows returns the working window of each allowed local day that meets r.
// Edges come from when.WallTime. On a clock-change day the widest window that
// exists is used: a skipped start moves to the first instant after the gap, a
// skipped end to the gap, a repeated start uses the first instant and a
// repeated end the second.
func windows(r when.Range, c Constraints) []Interval {
	allowed := map[time.Weekday]bool{}
	for _, d := range c.Days {
		allowed[d] = true
	}
	from, to := c.DayStart, c.DayEnd
	if c.Earliest > from {
		from = c.Earliest
	}
	if c.Latest != 0 && c.Latest < to {
		to = c.Latest
	}
	if from >= to {
		return nil
	}
	s, e := r.Start.In(c.Loc), r.End.In(c.Loc)
	day := time.Date(s.Year(), s.Month(), s.Day(), 0, 0, 0, 0, time.UTC)
	last := time.Date(e.Year(), e.Month(), e.Day(), 0, 0, 0, 0, time.UTC)
	var out []Interval
	for ; !day.After(last); day = day.AddDate(0, 0, 1) {
		if !allowed[day.Weekday()] {
			continue
		}
		a, _ := when.WallTime(c.Loc, day.Year(), day.Month(), day.Day(), from)
		b, _ := when.WallTime(c.Loc, day.Year(), day.Month(), day.Day(), to)
		w := Interval{a[0], b[len(b)-1]}
		if w.Start.Before(r.Start) {
			w.Start = r.Start
		}
		if w.End.After(r.End) {
			w.End = r.End
		}
		if w.Start.Before(w.End) {
			out = append(out, w)
		}
	}
	return out
}

type candidate struct {
	iv        Interval
	fragments bool
	flush     bool
	outside   []string
}

// candidates lists the slots on the quarter-hour grid in the free gaps of w.
func candidates(w Interval, busy []Interval, d time.Duration, loc *time.Location) []candidate {
	var out []candidate
	cur, curBusy := w.Start, false // curBusy: the gap starts at a busy edge
	emit := func(gs, ge time.Time, startBusy, endBusy bool) {
		for s := roundUp(gs, loc); !s.Add(d).After(ge); s = s.Add(grid) {
			before, after := s.Sub(gs), ge.Sub(s.Add(d))
			cd := candidate{iv: Interval{s, s.Add(d)}}
			cd.fragments = (before >= grid && before < d/2) || (after >= grid && after < d/2)
			cd.flush = (startBusy && before < grid) || (endBusy && after < grid)
			out = append(out, cd)
		}
	}
	for _, b := range busy {
		if !b.End.After(cur) {
			continue
		}
		if !b.Start.Before(w.End) {
			break
		}
		if b.Start.After(cur) {
			emit(cur, b.Start, curBusy, true)
		}
		cur, curBusy = b.End, true
	}
	if cur.Before(w.End) {
		emit(cur, w.End, curBusy, false)
	}
	return out
}

// roundUp moves t up to the next quarter-hour mark of the clock in loc.
func roundUp(t time.Time, loc *time.Location) time.Time {
	_, off := t.In(loc).Zone()
	shift := time.Duration(off) * time.Second
	l := t.Add(shift)
	if r := l.Truncate(grid); !r.Equal(l) {
		l = r.Add(grid)
	}
	return l.Add(-shift)
}

// outsideFor names attendees whose own 09:00 to 17:00 does not hold the slot.
func outsideFor(cd candidate, as []Attendee) []string {
	var out []string
	for _, a := range as {
		if a.Loc == nil {
			continue
		}
		s, e := cd.iv.Start.In(a.Loc), cd.iv.End.In(a.Loc)
		sm, em := s.Hour()*60+s.Minute(), e.Hour()*60+e.Minute()
		sameDay := s.YearDay() == e.YearDay() && s.Year() == e.Year()
		if !sameDay || sm < defaultStart || em > defaultEnd || (e.Second() > 0 && em == defaultEnd) {
			out = append(out, a.ID)
		}
	}
	sort.Strings(out)
	return out
}
