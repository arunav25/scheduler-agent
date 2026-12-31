package when

import (
	"fmt"
	"sort"
	"time"
)

// local is the result of turning one wall-clock time into instants.
type local struct {
	instants []time.Time // 1 normally, 2 if repeated, 2 if skipped (before, after)
	skipped  bool
	shiftAt  string // wall time of the clock change, when not unique
}

func offsetAt(loc *time.Location, t time.Time) time.Duration {
	_, off := t.In(loc).Zone()
	return time.Duration(off) * time.Second
}

// localToUTC is the only place a wall-clock time becomes an instant. It never
// trusts time.Date: it tries the offsets in force a day either side and keeps
// the instants whose wall clock matches.
//
// No match means the clock skips this time. Then the two instants are the
// requested time moved by the gap in each direction, before first.
func localToUTC(loc *time.Location, c civil, min int) local {
	naive := time.Date(c.y, c.m, c.d, min/60, min%60, 0, 0, time.UTC)
	lo, hi := naive.Add(-24*time.Hour), naive.Add(24*time.Hour)
	offB, offA := offsetAt(loc, lo), offsetAt(loc, hi)

	var found []time.Time
	for _, off := range []time.Duration{offB, offA} {
		t := naive.Add(-off)
		w := t.In(loc)
		if w.Year() != c.y || w.Month() != c.m || w.Day() != c.d || w.Hour() != min/60 || w.Minute() != min%60 {
			continue
		}
		if len(found) == 0 || !found[0].Equal(t) {
			found = append(found, t)
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Before(found[j]) })
	if len(found) == 1 {
		return local{instants: found}
	}
	l := local{shiftAt: transitionWall(loc, lo, hi)}
	if len(found) == 2 {
		l.instants = found
		return l
	}
	l.skipped = true
	l.instants = []time.Time{naive.Add(-offA), naive.Add(-offB)}
	return l
}

// transitionWall finds the clock change between lo and hi and returns the
// wall time that was showing when it happened, as HH:MM.
func transitionWall(loc *time.Location, lo, hi time.Time) string {
	base := offsetAt(loc, lo)
	for hi.Sub(lo) > time.Second {
		mid := lo.Add(hi.Sub(lo) / 2)
		if offsetAt(loc, mid) == base {
			lo = mid
		} else {
			hi = mid
		}
	}
	// hi is the first instant on the new offset: show it on the old one.
	return hi.In(time.FixedZone("", int(base/time.Second))).Format("15:04")
}

// dayStart is the first instant that exists on the local date c.
func dayStart(loc *time.Location, c civil) time.Time {
	l := localToUTC(loc, c, 0)
	if l.skipped {
		return l.instants[1]
	}
	return l.instants[0]
}

// endpoint is one wall time on a date, with notes when it is not unique.
type endpoint struct {
	instants []time.Time
	notes    []string
	reason   string
}

func at(loc *time.Location, c civil, min int) endpoint {
	l := localToUTC(loc, c, min)
	e := endpoint{instants: l.instants}
	if len(l.instants) == 1 {
		return e
	}
	wall := fmt.Sprintf("%02d:%02d", min/60, min%60)
	f := func(t time.Time) string { return t.In(loc).Format("15:04 MST (-07:00)") }
	if l.skipped {
		e.reason = fmt.Sprintf("%s does not exist: the clock skips it when it moves forward at %s", wall, l.shiftAt)
		e.notes = []string{"before the gap: " + f(l.instants[0]), "after the gap: " + f(l.instants[1])}
		return e
	}
	e.reason = fmt.Sprintf("%s happens twice: the clock moves back at %s", wall, l.shiftAt)
	e.notes = []string{"first occurrence: " + f(l.instants[0]), "second occurrence: " + f(l.instants[1])}
	return e
}
