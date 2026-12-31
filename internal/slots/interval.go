package slots

import (
	"sort"
	"time"
)

// Interval is a half-open span [Start, End) in UTC.
type Interval struct{ Start, End time.Time }

// overlaps reports whether a and b share time. Touching intervals do not.
func (a Interval) overlaps(b Interval) bool {
	return a.Start.Before(b.End) && b.Start.Before(a.End)
}

// merge returns the union of in, sorted, with overlapping and touching
// intervals combined. It does not change in.
func merge(in []Interval) []Interval {
	s := append([]Interval(nil), in...)
	sort.Slice(s, func(i, j int) bool { return s[i].Start.Before(s[j].Start) })
	var out []Interval
	for _, iv := range s {
		if n := len(out); n > 0 && !iv.Start.After(out[n-1].End) {
			if iv.End.After(out[n-1].End) {
				out[n-1].End = iv.End
			}
			continue
		}
		out = append(out, iv)
	}
	return out
}
