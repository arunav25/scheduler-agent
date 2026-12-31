package slots

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/arunav25/scheduler-agent/internal/when"
)

func tm(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v.UTC()
}

func iv(t *testing.T, a, b string) Interval { return Interval{tm(t, a), tm(t, b)} }

func rng(t *testing.T, a, b string) when.Range {
	return when.Range{Start: tm(t, a), End: tm(t, b), Zone: "UTC"}
}

func ny(t *testing.T) *time.Location {
	t.Helper()
	l, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestMerge(t *testing.T) {
	in := []Interval{
		iv(t, "2026-06-01T11:00:00Z", "2026-06-01T12:00:00Z"), // touches the next
		iv(t, "2026-06-01T09:00:00Z", "2026-06-01T10:30:00Z"),
		iv(t, "2026-06-01T10:00:00Z", "2026-06-01T11:00:00Z"), // overlaps the first
		iv(t, "2026-06-01T13:00:00Z", "2026-06-01T14:00:00Z"),
	}
	want := []Interval{iv(t, "2026-06-01T09:00:00Z", "2026-06-01T12:00:00Z"), iv(t, "2026-06-01T13:00:00Z", "2026-06-01T14:00:00Z")}
	if got := merge(in); !reflect.DeepEqual(got, want) {
		t.Errorf("merge = %v, want %v", got, want)
	}
	a, b := iv(t, "2026-06-01T09:00:00Z", "2026-06-01T10:00:00Z"), iv(t, "2026-06-01T10:00:00Z", "2026-06-01T11:00:00Z")
	if a.overlaps(b) || b.overlaps(a) {
		t.Error("back-to-back intervals must not overlap")
	}
}

func TestWorkingHoursAcrossDST(t *testing.T) {
	c := Constraints{Loc: ny(t), MaxResults: 1}
	all := []time.Weekday{0, 1, 2, 3, 4, 5, 6}
	tests := []struct {
		name, from, to, want string
		days                 []time.Weekday
		start, end           int
	}{
		{"after spring change 09:00 EDT", "2026-03-09T00:00:00Z", "2026-03-10T00:00:00Z", "2026-03-09T13:00:00Z", nil, 0, 0},
		{"after fall change 09:00 EST", "2026-11-02T00:00:00Z", "2026-11-03T00:00:00Z", "2026-11-02T14:00:00Z", nil, 0, 0},
		// 02:30 does not exist on 2026-03-08: the window starts at 03:00 EDT.
		{"skipped start moves after the gap", "2026-03-08T00:00:00Z", "2026-03-09T00:00:00Z", "2026-03-08T07:00:00Z", all, 150, 240},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := c
			c.Days, c.DayStart, c.DayEnd = tt.days, tt.start, tt.end
			res, err := Find(rng(t, tt.from, tt.to), time.Hour, c, []Attendee{{ID: "me"}})
			if err != nil || len(res.Slots) != 1 {
				t.Fatalf("err=%v slots=%v", err, res.Slots)
			}
			if got := res.Slots[0].Start; !got.Equal(tm(t, tt.want)) {
				t.Errorf("start = %s, want %s", got.Format(time.RFC3339), tt.want)
			}
		})
	}
}

func TestFindRanking(t *testing.T) {
	// Monday 2026-06-01, UTC. A 60 minute meeting; me is busy 09:00-10:00 and
	// 11:10-12:00, so 10:00 leaves a 70 minute gap and 10:15 would fragment it.
	c := Constraints{Loc: time.UTC, MaxResults: 20}
	as := []Attendee{
		{ID: "me", Loc: time.UTC, Busy: []Interval{iv(t, "2026-06-01T09:00:00Z", "2026-06-01T10:00:00Z"), iv(t, "2026-06-01T11:10:00Z", "2026-06-01T12:00:00Z")}},
		{ID: "bob", Loc: time.UTC, Unknown: true},
	}
	r := rng(t, "2026-06-01T09:07:00Z", "2026-06-01T17:00:00Z")
	first, err := Find(r, time.Hour, c, as)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		again, _ := Find(r, time.Hour, c, as)
		if !reflect.DeepEqual(first, again) {
			t.Fatal("same input gave a different result")
		}
	}
	if !reflect.DeepEqual(first.Unknown, []string{"bob"}) {
		t.Errorf("unknown = %v", first.Unknown)
	}
	if len(first.Slots) < 2 {
		t.Fatalf("slots = %v", first.Slots)
	}
	if got := first.Slots[0].Start; !got.Equal(tm(t, "2026-06-01T10:00:00Z")) {
		t.Errorf("first slot starts %s, want 10:00 (flush, no fragment)", got)
	}
	for i, s := range first.Slots {
		if len(s.Reasons) == 0 || !strings.Contains(strings.Join(s.Reasons, ";"), "availability not verified for bob") {
			t.Errorf("slot %d reasons = %v", i, s.Reasons)
		}
		for _, o := range first.Slots[:i] {
			if (Interval{s.Start, s.End}).overlaps(Interval{o.Start, o.End}) {
				t.Errorf("slot %d overlaps an earlier pick", i)
			}
		}
		if s.Start.Minute()%15 != 0 {
			t.Errorf("slot %d start %s is off the quarter hour", i, s.Start)
		}
	}
}

func TestFindConstraints(t *testing.T) {
	busy := []Interval{iv(t, "2026-06-01T10:00:00Z", "2026-06-01T11:00:00Z")}
	tests := []struct {
		name  string
		from  string // Monday 2026-06-01 unless noted
		to    string
		c     Constraints
		first string // "" means no slots
	}{
		{"weekend has no slots", "2026-06-06T00:00:00Z", "2026-06-08T00:00:00Z", Constraints{}, ""},
		{"buffer pads busy time", "2026-06-01T00:00:00Z", "2026-06-02T00:00:00Z", Constraints{Earliest: 10 * 60, Buffer: 15 * time.Minute}, "2026-06-01T11:15:00Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.c.Loc = time.UTC
			res, err := Find(rng(t, tt.from, tt.to), 30*time.Minute, tt.c, []Attendee{{ID: "me", Busy: busy}})
			if err != nil {
				t.Fatal(err)
			}
			if tt.first == "" {
				if len(res.Slots) != 0 {
					t.Errorf("slots = %v", res.Slots)
				}
				return
			}
			if len(res.Slots) == 0 || !res.Slots[0].Start.Equal(tm(t, tt.first)) {
				t.Errorf("slots = %v, want first %s", res.Slots, tt.first)
			}
		})
	}
	res, _ := Find(rng(t, "2026-06-01T00:00:00Z", "2026-06-02T00:00:00Z"), 30*time.Minute, Constraints{Loc: time.UTC}, []Attendee{{ID: "me"}})
	if len(res.Slots) != 5 {
		t.Errorf("default max results: got %d, want 5", len(res.Slots))
	}
}

func TestFindValidation(t *testing.T) {
	r := rng(t, "2026-06-01T00:00:00Z", "2026-06-02T00:00:00Z")
	me := []Attendee{{ID: "me"}}
	tests := []struct {
		name string
		r    when.Range
		d    time.Duration
		c    Constraints
		as   []Attendee
	}{
		{"zero duration", r, 0, Constraints{Loc: time.UTC}, me},
		{"duplicate attendee", r, time.Hour, Constraints{Loc: time.UTC}, []Attendee{{ID: "a"}, {ID: "a"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Find(tt.r, tt.d, tt.c, tt.as)
			var v ValidationError
			if !errors.As(err, &v) {
				t.Errorf("err = %v, want ValidationError", err)
			}
		})
	}
}
