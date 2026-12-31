package when

import "time"

// WallTime turns a local date and minute of day (0..1440) into instants, with
// the same DST rules as Resolve. It never uses time.Date to adjust.
//
//   - One instant: the time exists once.
//   - Two instants: the time is repeated. They are the first and the second
//     occurrence, in order.
//   - skipped is true: the clock skips the time. One instant is returned, the
//     moment the clock jumps forward.
//
// Minute 1440 means the start of the next local day.
func WallTime(loc *time.Location, y int, m time.Month, d, minute int) (instants []time.Time, skipped bool) {
	if minute >= 1440 {
		next := time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
		y, m, d, minute = next.Year(), next.Month(), next.Day(), 0
	}
	l := localToUTC(loc, civil{y, m, d}, minute)
	if !l.skipped {
		return l.instants, false
	}
	lo, hi := l.instants[0], l.instants[1]
	base := offsetAt(loc, lo)
	for hi.Sub(lo) > time.Second {
		mid := lo.Add((hi.Sub(lo) / 2).Truncate(time.Second)) // whole seconds: the jump is exact
		if offsetAt(loc, mid) == base {
			lo = mid
		} else {
			hi = mid
		}
	}
	return []time.Time{hi}, true
}
