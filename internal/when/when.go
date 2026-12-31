// Package when turns an English time expression into one exact range, or into
// the list of its possible meanings. It never guesses.
//
// The package is pure. It reads no clock and no machine zone: the caller
// passes the current time and the zone.
package when

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // zone data for slim containers; stdlib, no new dependency
	"unicode/utf8"
)

// Kind tells which field of Result is set.
type Kind string

const (
	Resolved  Kind = "resolved"
	Ambiguous Kind = "ambiguous"
)

// Range is [Start, End) in UTC, with the IANA zone it was resolved in.
// A point in time has Start == End.
type Range struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Zone  string    `json:"zone"`
}

// Option is one meaning of an ambiguous expression.
type Option struct {
	Label  string `json:"label"`
	Reason string `json:"reason,omitempty"`
	Range  Range  `json:"range"`
}

// Result holds Range when Kind is Resolved, and Options (every reading, in a
// fixed order) when Kind is Ambiguous.
type Result struct {
	Kind    Kind     `json:"kind"`
	Range   *Range   `json:"range,omitempty"`
	Options []Option `json:"options,omitempty"`
}

const (
	maxExpr    = 200
	maxZoneErr = 64
)

var zoneTokenRe = regexp.MustCompile(`^[A-Za-z_+/-][A-Za-z0-9_+/-]{0,63}$`)

// Resolve reads expression relative to now in the given IANA zone. A zone name
// at the end of the expression wins over the argument. Errors are
// NotUnderstoodError, InvalidDateError or UnknownZoneError.
func Resolve(expression string, now time.Time, zone string) (Result, error) {
	if len(expression) > maxExpr || strings.ContainsFunc(expression, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return Result{}, notUnderstood()
	}
	words := strings.Fields(expression)
	if n := len(words); n > 0 && isZoneToken(words[n-1]) {
		zone = words[n-1]
		words = words[:n-1]
	}
	loc, err := loadZone(zone)
	if err != nil {
		return Result{}, err
	}
	toks := normalize(strings.Join(words, " "))
	if len(toks) == 0 {
		return Result{}, notUnderstood()
	}

	if d, ok, err := parseElapsed(toks); err != nil {
		return Result{}, err
	} else if ok {
		t := now.UTC().Add(d)
		return Result{Kind: Resolved, Range: &Range{Start: t, End: t, Zone: zone}}, nil
	}

	today := civilOf(now.In(loc))
	if r, ok, err := parseISODateTime(strings.ToLower(strings.Join(words, " ")), loc, zone); err != nil {
		return Result{}, err
	} else if ok {
		return r, nil
	}

	dates, times, err := split(toks, today)
	if err != nil {
		return Result{}, err
	}
	return assemble(loc, zone, now, today, dates, times), nil
}

// parseISODateTime reads 2027-01-05T10:30, with optional seconds and an
// optional Z or UTC offset. The time is 24-hour. An offset names one exact
// instant. Without one, the wall time is read in loc, so DST rules apply.
func parseISODateTime(s string, loc *time.Location, zone string) (Result, bool, error) {
	m := isoDTRe.FindStringSubmatch(s)
	if m == nil {
		return Result{}, false, nil
	}
	num := func(v string) int { n, _ := strconv.Atoi(v); return n }
	c, err := newCivil(num(m[1]), num(m[2]), num(m[3]))
	if err != nil {
		return Result{}, false, err
	}
	h, mi, sec := num(m[4]), num(m[5]), num(m[6])
	if h > 23 || mi > 59 || sec > 59 {
		return Result{}, false, invalid("time out of range")
	}
	if m[7] == "" {
		tc := timeCand{label: clock(h*60 + mi), start: h*60 + mi, end: -1, sec: sec}
		return assemble(loc, zone, time.Time{}, c, []dateCand{{label: c.String(), c: c, span: 1}}, []timeCand{tc}), true, nil
	}
	var off time.Duration
	if o := m[7]; o != "z" {
		digits := strings.ReplaceAll(o[1:], ":", "")
		oh, om := num(digits[:2]), 0
		if len(digits) == 4 {
			om = num(digits[2:])
		}
		if oh > 23 || om > 59 {
			return Result{}, false, invalid("offset out of range")
		}
		off = time.Duration(oh)*time.Hour + time.Duration(om)*time.Minute
		if o[0] == '-' {
			off = -off
		}
	}
	t := time.Date(c.y, c.m, c.d, h, mi, sec, 0, time.UTC).Add(-off)
	return Result{Kind: Resolved, Range: &Range{Start: t, End: t, Zone: zone}}, true, nil
}

func civilOf(t time.Time) civil { return civil{t.Year(), t.Month(), t.Day()} }

// isZoneToken reports whether the last word of the text names a zone. It works
// on the original case, since IANA names are case-sensitive. A word that
// starts with a digit is never a zone, so "03/04" is not.
func isZoneToken(w string) bool {
	if strings.EqualFold(w, "local") {
		return true
	}
	return zoneTokenRe.MatchString(w) && (strings.Contains(w, "/") || w == "UTC")
}

func loadZone(name string) (*time.Location, error) {
	if name == "" || strings.EqualFold(name, "local") {
		return nil, UnknownZoneError{Zone: truncate(name)}
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, UnknownZoneError{Zone: truncate(name)}
	}
	return loc, nil
}

func truncate(s string) string {
	if len(s) <= maxZoneErr {
		return s
	}
	n := maxZoneErr
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// split divides the tokens into a date part and a time part, in either order.
func split(toks []string, today civil) ([]dateCand, []timeCand, error) {
	try := func(dt, tt []string) ([]dateCand, []timeCand, bool, error) {
		dc, e1 := parseDate(dt, today)
		if e1 == errNoMatch {
			return nil, nil, false, nil
		}
		tc, e2 := parseTime(tt)
		if e2 == errNoMatch {
			return nil, nil, false, nil
		}
		if e1 != nil {
			return nil, nil, true, e1
		}
		return dc, tc, true, e2
	}
	for k := 0; k <= len(toks); k++ {
		for _, order := range [][2][]string{{toks[:k], toks[k:]}, {toks[k:], toks[:k]}} {
			if dc, tc, ok, err := try(order[0], order[1]); ok {
				return dc, tc, err
			}
		}
	}
	return nil, nil, notUnderstood()
}

type pair struct {
	d dateCand
	t *timeCand
}

func assemble(loc *time.Location, zone string, now time.Time, today civil, dates []dateCand, times []timeCand) Result {
	var pairs []pair
	switch {
	case dates == nil: // a time alone means its next occurrence
		for i := range times {
			d := today
			if first := at(loc, d, times[i].start).instants[0]; !first.After(now) {
				d = today.addDays(1)
			}
			label := "today"
			if d != today {
				label = "tomorrow"
			}
			pairs = append(pairs, pair{dateCand{label: label + " (" + d.String() + ")", c: d, span: 1}, &times[i]})
		}
	case times == nil:
		for _, d := range dates {
			pairs = append(pairs, pair{d: d})
		}
	default:
		for _, d := range dates {
			for i := range times {
				pairs = append(pairs, pair{d, &times[i]})
			}
		}
	}

	var opts []Option
	for _, p := range pairs {
		opts = append(opts, options(loc, zone, p)...)
	}
	if len(opts) == 1 {
		return Result{Kind: Resolved, Range: &opts[0].Range}
	}
	return Result{Kind: Ambiguous, Options: opts}
}

// options turns one date and time reading into one option, or several when a
// wall time is skipped or repeated.
func options(loc *time.Location, zone string, p pair) []Option {
	if p.t == nil {
		return []Option{{
			Label:  p.d.label,
			Reason: p.d.reason,
			Range:  Range{Start: dayStart(loc, p.d.c), End: dayStart(loc, p.d.c.addDays(p.d.span)), Zone: zone},
		}}
	}
	s := at(loc, p.d.c, p.t.start)
	e := s
	point := p.t.end < 0
	if !point {
		e = at(loc, p.d.c, p.t.end)
	}
	sec := time.Duration(p.t.sec) * time.Second
	var out []Option
	for i, si := range s.instants {
		for j, ei := range e.instants {
			if point {
				ei = si
				if j > 0 {
					break
				}
			}
			label := []string{p.d.label, p.t.label}
			reason := []string{p.d.reason, p.t.reason}
			if len(s.notes) > 0 {
				label = append(label, s.notes[i])
			}
			if len(e.notes) > 0 && !point {
				label = append(label, "end "+e.notes[j])
			}
			if s.reason != "" {
				reason = append(reason, s.reason)
			}
			if e.reason != "" && !point {
				reason = append(reason, "end "+e.reason)
			}
			out = append(out, Option{
				Label:  strings.Join(nonEmpty(label), ", "),
				Reason: strings.Join(nonEmpty(reason), "; "),
				Range:  Range{Start: si.Add(sec).UTC(), End: ei.Add(sec).UTC(), Zone: zone},
			})
		}
	}
	return out
}

func nonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}
