package when

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	minYear = 1970
	maxYear = 2200
	maxN    = 10000
)

// civil is a calendar date with no zone.
type civil struct {
	y int
	m time.Month
	d int
}

func (c civil) utc() time.Time { return time.Date(c.y, c.m, c.d, 0, 0, 0, 0, time.UTC) }

func (c civil) addDays(n int) civil {
	t := time.Date(c.y, c.m, c.d+n, 0, 0, 0, 0, time.UTC)
	return civil{t.Year(), t.Month(), t.Day()}
}

func (c civil) String() string { return fmt.Sprintf("%04d-%02d-%02d", c.y, c.m, c.d) }

func (c civil) key() int { return c.y*10000 + int(c.m)*100 + c.d }

func newCivil(y, m, d int) (civil, error) {
	if m < 1 || m > 12 {
		return civil{}, invalid("month out of range")
	}
	if y < minYear || y > maxYear {
		return civil{}, invalid("year out of range")
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if d < 1 || t.Day() != d {
		return civil{}, invalid("no such day")
	}
	return civil{y, time.Month(m), d}, nil
}

// dateCand is one reading of a date part.
type dateCand struct {
	label  string
	reason string // set only when there are several readings
	c      civil
	span   int // days covered
}

// timeCand is one reading of a time part, in minutes since local midnight.
// end is -1 for a point in time.
type timeCand struct {
	label  string
	reason string
	start  int
	end    int
	sec    int // seconds past start; only an ISO date-time sets it
}

var (
	isoRe    = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})$`)
	isoDTRe  = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})[t ](\d{1,2}):(\d{2})(?::(\d{2}))?(z|[+-]\d{2}(?::?\d{2})?)?$`)
	slashRe  = regexp.MustCompile(`^(\d{1,2})/(\d{1,2})(?:/(\d{4}))?$`)
	dayRe    = regexp.MustCompile(`^\d{1,2}$`)
	yearRe   = regexp.MustCompile(`^\d{4}$`)
	numRe    = regexp.MustCompile(`^\d+$`)
	timeRe   = regexp.MustCompile(`^(\d{1,2})(?::(\d{2}))?(am|pm)?$`)
	ampmRe   = regexp.MustCompile(`(\d)\s+(am|pm)\b`)
	dashRe   = regexp.MustCompile(`\s*-\s*`)
	ordRe    = regexp.MustCompile(`(\d)(st|nd|rd|th)\b`)
	elapseRe = regexp.MustCompile(`^in (\d+) (minutes?|mins?|hours?|hrs?)$`)
)

var weekdays = map[string]time.Weekday{
	"sun": time.Sunday, "sunday": time.Sunday,
	"mon": time.Monday, "monday": time.Monday,
	"tue": time.Tuesday, "tues": time.Tuesday, "tuesday": time.Tuesday,
	"wed": time.Wednesday, "wednesday": time.Wednesday,
	"thu": time.Thursday, "thur": time.Thursday, "thurs": time.Thursday, "thursday": time.Thursday,
	"fri": time.Friday, "friday": time.Friday,
	"sat": time.Saturday, "saturday": time.Saturday,
}

var months = map[string]time.Month{
	"jan": 1, "january": 1, "feb": 2, "february": 2, "mar": 3, "march": 3,
	"apr": 4, "april": 4, "may": 5, "jun": 6, "june": 6, "jul": 7, "july": 7,
	"aug": 8, "august": 8, "sep": 9, "sept": 9, "september": 9,
	"oct": 10, "october": 10, "nov": 11, "november": 11, "dec": 12, "december": 12,
}

var dayParts = map[string][2]int{
	"morning":   {9 * 60, 12 * 60},
	"afternoon": {12 * 60, 17 * 60},
	"evening":   {17 * 60, 21 * 60},
}

// normalize lowercases the text and puts it in a form the matchers expect.
func normalize(s string) []string {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, ",", " ")
	s = strings.Join(strings.Fields(s), " ")
	s = ampmRe.ReplaceAllString(s, "$1$2")
	s = dashRe.ReplaceAllString(s, "-")
	s = ordRe.ReplaceAllString(s, "$1")
	var toks []string
	for _, t := range strings.Fields(s) {
		if t != "at" && t != "on" && t != "the" {
			toks = append(toks, t)
		}
	}
	return toks
}

// parseElapsed matches "in N minutes/hours".
func parseElapsed(toks []string) (time.Duration, bool, error) {
	m := elapseRe.FindStringSubmatch(strings.Join(toks, " "))
	if m == nil {
		return 0, false, nil
	}
	n, err := smallInt(m[1])
	if err != nil {
		return 0, false, err
	}
	if strings.HasPrefix(m[2], "h") {
		return time.Duration(n) * time.Hour, true, nil
	}
	return time.Duration(n) * time.Minute, true, nil
}

func smallInt(s string) (int, error) {
	if len(s) > 5 {
		return 0, invalid("number too large")
	}
	n, _ := strconv.Atoi(s)
	if n > maxN {
		return 0, invalid("number too large")
	}
	return n, nil
}

func monday(c civil) civil { return c.addDays(-((int(c.utc().Weekday()) + 6) % 7)) }

func comingWeekday(today civil, wd time.Weekday) civil {
	delta := (int(wd) - int(today.utc().Weekday()) + 7) % 7
	if delta == 0 {
		delta = 7
	}
	return today.addDays(delta)
}

func fmtDate(c civil) string { return c.utc().Format("2 January 2006") }

func one(label string, c civil, span int) ([]dateCand, error) {
	if c.y < minYear || c.y > maxYear {
		return nil, invalid("year out of range")
	}
	return []dateCand{{label: label, c: c, span: span}}, nil
}

// nextOccurrence is the first date on or after today with this month and day.
func nextOccurrence(today civil, m, d int) (civil, error) {
	for y := today.y; y <= today.y+8; y++ {
		c, err := newCivil(y, m, d)
		if err == nil && c.key() >= today.key() {
			return c, nil
		}
		if err != nil && m != 2 {
			return civil{}, err
		}
	}
	return civil{}, invalid("no such day")
}

// monthDay builds a date from month, day and an optional year string.
func monthDay(m, d int, year string, today civil) (civil, error) {
	if year != "" {
		y, _ := strconv.Atoi(year)
		return newCivil(y, m, d)
	}
	if d < 1 || d > 31 {
		return civil{}, invalid("no such day")
	}
	return nextOccurrence(today, m, d)
}

// parseDate matches a date part. An empty slice is no date and no error.
func parseDate(toks []string, today civil) ([]dateCand, error) {
	switch len(toks) {
	case 0:
		return nil, nil
	case 1:
		return parseDate1(toks[0], today)
	case 2:
		return parseDate2(toks, today)
	case 3:
		if toks[0] == "in" && numRe.MatchString(toks[1]) && (toks[2] == "days" || toks[2] == "day" || toks[2] == "weeks" || toks[2] == "week") {
			n, err := smallInt(toks[1])
			if err != nil {
				return nil, err
			}
			if strings.HasPrefix(toks[2], "w") {
				n *= 7
			}
			c := today.addDays(n)
			return one(fmt.Sprintf("%s (%s)", strings.Join(toks, " "), c), c, 1)
		}
		return parseMonthDay(toks, today)
	}
	return nil, errNoMatch
}

func parseDate1(t string, today civil) ([]dateCand, error) {
	switch t {
	case "today":
		return one("today ("+today.String()+")", today, 1)
	case "tomorrow":
		c := today.addDays(1)
		return one("tomorrow ("+c.String()+")", c, 1)
	}
	if wd, ok := weekdays[t]; ok {
		c := comingWeekday(today, wd)
		return one(fmt.Sprintf("%s (%s)", wd, c), c, 1)
	}
	if m := isoRe.FindStringSubmatch(t); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		c, err := newCivil(y, mo, d)
		if err != nil {
			return nil, err
		}
		return one(c.String(), c, 1)
	}
	if m := slashRe.FindStringSubmatch(t); m != nil {
		return parseSlash(m, today)
	}
	return nil, errNoMatch
}

// parseSlash reads NN/NN. Both orders are offered unless they give the same
// date or only one is valid.
func parseSlash(m []string, today civil) ([]dateCand, error) {
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	var cands []dateCand
	var firstErr error
	for _, r := range []struct {
		name       string
		day, month int
	}{{"day first", a, b}, {"month first", b, a}} {
		c, err := monthDay(r.month, r.day, m[3], today)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if len(cands) > 0 && cands[0].c == c {
			continue
		}
		cands = append(cands, dateCand{label: fmt.Sprintf("%s (%s)", fmtDate(c), r.name), c: c, span: 1})
	}
	if len(cands) == 0 {
		return nil, firstErr
	}
	if len(cands) > 1 {
		for i := range cands {
			cands[i].reason = "the numeric date can be day/month or month/day"
		}
	} else {
		cands[0].label = fmtDate(cands[0].c)
	}
	return cands, nil
}

func parseDate2(toks []string, today civil) ([]dateCand, error) {
	kw, w := toks[0], toks[1]
	if kw == "this" || kw == "next" {
		if w == "week" {
			c := monday(today)
			if kw == "next" {
				c = c.addDays(7)
			}
			return one(fmt.Sprintf("%s week (from %s)", kw, c), c, 7)
		}
		if wd, ok := weekdays[w]; ok {
			coming := comingWeekday(today, wd)
			if kw == "this" {
				if today.utc().Weekday() == wd {
					coming = today
				}
				return one(fmt.Sprintf("this %s (%s)", wd, coming), coming, 1)
			}
			following := monday(today).addDays(7 + (int(wd)+6)%7)
			if following == coming {
				return one(fmt.Sprintf("%s (%s)", wd, coming), coming, 1)
			}
			r := fmt.Sprintf("\"next %s\" can mean the coming %s or the %s of next week", wd, wd, wd)
			return []dateCand{
				{label: fmt.Sprintf("the coming %s (%s)", wd, coming), reason: r, c: coming, span: 1},
				{label: fmt.Sprintf("%s of next week (%s)", wd, following), reason: r, c: following, span: 1},
			}, nil
		}
		return nil, errNoMatch
	}
	return parseMonthDay(toks, today)
}

// parseMonthDay matches "march 5", "5 march" and the same with a year.
func parseMonthDay(toks []string, today civil) ([]dateCand, error) {
	year := ""
	if len(toks) == 3 {
		if !yearRe.MatchString(toks[2]) {
			return nil, errNoMatch
		}
		year = toks[2]
	}
	var mon time.Month
	var day string
	if mo, ok := months[toks[0]]; ok && dayRe.MatchString(toks[1]) {
		mon, day = mo, toks[1]
	} else if mo, ok := months[toks[1]]; ok && dayRe.MatchString(toks[0]) {
		mon, day = mo, toks[0]
	} else {
		return nil, errNoMatch
	}
	d, _ := strconv.Atoi(day)
	c, err := monthDay(int(mon), d, year, today)
	if err != nil {
		return nil, err
	}
	return one(fmtDate(c), c, 1)
}

func clock(min int) string { return fmt.Sprintf("%02d:%02d", min/60, min%60) }

// side is one end of a time expression such as "3:30pm".
type side struct {
	h, m   int
	suffix string
	pad    bool // hour written with a leading zero
}

func parseSide(s string) (side, error) {
	m := timeRe.FindStringSubmatch(s)
	if m == nil {
		return side{}, errNoMatch
	}
	h, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	sd := side{h: h, m: mi, suffix: m[3], pad: len(m[1]) == 2 && m[1][0] == '0'}
	if mi > 59 || h > 23 || (sd.suffix != "" && (h < 1 || h > 12)) {
		return side{}, invalid("time out of range")
	}
	return sd, nil
}

// minutes lists the readings of a side: one if it is exact, two (am, pm) if
// the hour could be either.
func (s side) minutes() []int {
	switch {
	case s.suffix == "am":
		return []int{(s.h%12)*60 + s.m}
	case s.suffix == "pm":
		return []int{(s.h%12+12)*60 + s.m}
	case s.h == 0 || s.h > 12 || s.pad:
		return []int{s.h*60 + s.m}
	}
	return []int{(s.h%12)*60 + s.m, (s.h%12+12)*60 + s.m}
}

// parseTime matches a time part. An empty slice is no time and no error.
func parseTime(toks []string) ([]timeCand, error) {
	if len(toks) == 0 {
		return nil, nil
	}
	if len(toks) != 1 {
		return nil, errNoMatch
	}
	t := toks[0]
	if t == "noon" {
		return []timeCand{{label: "12:00", start: 12 * 60, end: -1}}, nil
	}
	if p, ok := dayParts[t]; ok {
		return []timeCand{{label: fmt.Sprintf("%s %s-%s", t, clock(p[0]), clock(p[1])), start: p[0], end: p[1]}}, nil
	}
	if l, r, ok := strings.Cut(t, "-"); ok {
		return parseTimeRange(l, r)
	}
	sd, err := parseSide(t)
	if err != nil {
		return nil, err
	}
	var out []timeCand
	for _, m := range sd.minutes() {
		out = append(out, timeCand{label: clock(m), start: m, end: -1})
	}
	if len(out) > 1 {
		for i := range out {
			out[i].reason = "no am/pm given"
		}
	}
	return out, nil
}

func parseTimeRange(l, r string) ([]timeCand, error) {
	ls, err := parseSide(l)
	if err != nil {
		return nil, err
	}
	rs, err := parseSide(r)
	if err != nil {
		return nil, err
	}
	if ls.suffix == "" && rs.suffix != "" {
		// "2-4pm": the left side takes the right side's suffix, unless that
		// would end before it starts ("11-1pm").
		ls.suffix = rs.suffix
		if lm, rm := ls.minutes(), rs.minutes(); lm[0] >= rm[0] {
			ls.suffix = map[string]string{"am": "pm", "pm": "am"}[rs.suffix]
		}
	}
	// Without am/pm each side has an am and a pm reading. Pair them by index
	// (am-am, pm-pm) and keep those that end after they start.
	lm, rm := ls.minutes(), rs.minutes()
	var out []timeCand
	for i, a := range lm {
		for j, b := range rm {
			if (len(lm) == len(rm) && i != j) || a >= b {
				continue
			}
			out = append(out, timeCand{label: clock(a) + "-" + clock(b), start: a, end: b})
		}
	}
	if len(out) == 0 && ls.suffix == "" && rs.suffix == "" {
		// "9-5": no same-half pairing ends after it starts, so read it across
		// the day, 09:00 to 17:00.
		for _, a := range lm {
			for _, b := range rm {
				if a < b {
					out = append(out, timeCand{label: clock(a) + "-" + clock(b), start: a, end: b})
				}
			}
		}
	}
	if len(out) == 0 {
		return nil, errNoMatch
	}
	if len(out) > 1 {
		for i := range out {
			out[i].reason = "no am/pm given"
		}
	}
	return out, nil
}
