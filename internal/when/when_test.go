package when

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func utc(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestResolve(t *testing.T) {
	const (
		ny     = "America/New_York"
		jun10  = "2026-06-10T12:00:00Z" // a Wednesday
		mar07  = "2026-03-07T12:00:00Z"
		jan10  = "2026-01-10T12:00:00Z"
		apr1   = "2026-04-01T12:00:00Z"
		oct1   = "2026-10-01T12:00:00Z"
		nov1   = "2026-10-30T12:00:00Z"
		cairo  = "Africa/Cairo"
		sydney = "Australia/Sydney"
	)
	// want entries are "start/end" in UTC; labels are checked for ambiguous results.
	tests := []struct {
		name, expr, now, zone string
		want                  []string
		labels                []string // substrings, one per option
		zoneOut               string
	}{
		{"New York spring day is 23h", "2026-03-08", mar07, ny,
			[]string{"2026-03-08T05:00:00Z/2026-03-09T04:00:00Z"}, nil, ny},
		{"New York autumn day is 25h", "2026-11-01", nov1, ny,
			[]string{"2026-11-01T04:00:00Z/2026-11-02T05:00:00Z"}, nil, ny},
		{"Sydney spring day is 23h", "2026-10-04", oct1, sydney,
			[]string{"2026-10-03T14:00:00Z/2026-10-04T13:00:00Z"}, nil, sydney},
		{"Sydney autumn day is 25h", "2026-04-05", apr1, sydney,
			[]string{"2026-04-04T13:00:00Z/2026-04-05T14:00:00Z"}, nil, sydney},
		{"day with skipped midnight starts at first instant", "2026-04-24", apr1, cairo,
			[]string{"2026-04-23T22:00:00Z/2026-04-24T21:00:00Z"}, nil, cairo},
		{"skipped local time offers both sides of the gap", "2026-03-08T02:30", mar07, ny,
			[]string{"2026-03-08T06:30:00Z/2026-03-08T06:30:00Z", "2026-03-08T07:30:00Z/2026-03-08T07:30:00Z"},
			[]string{"before the gap: 01:30 EST~forward at 02:00", "after the gap: 03:30 EDT~forward at 02:00"}, ny},
		{"repeated local time offers both instants", "2026-11-01 1:30am", nov1, ny,
			[]string{"2026-11-01T05:30:00Z/2026-11-01T05:30:00Z", "2026-11-01T06:30:00Z/2026-11-01T06:30:00Z"},
			[]string{"first occurrence~back at 02:00", "second occurrence~back at 02:00"}, ny},
		{"at 3 has no am/pm", "at 3", jun10, ny,
			[]string{"2026-06-11T07:00:00Z/2026-06-11T07:00:00Z", "2026-06-10T19:00:00Z/2026-06-10T19:00:00Z"},
			[]string{"03:00", "15:00"}, ny},
		{"03/04 is day/month or month/day", "03/04", jan10, "Europe/London",
			[]string{"2026-04-02T23:00:00Z/2026-04-03T23:00:00Z", "2026-03-04T00:00:00Z/2026-03-05T00:00:00Z"},
			[]string{"3 April 2026 (day first)", "4 March 2026 (month first)"}, "Europe/London"},
		{"next Friday has two readings", "next Friday", jun10, "UTC",
			[]string{"2026-06-12T00:00:00Z/2026-06-13T00:00:00Z", "2026-06-19T00:00:00Z/2026-06-20T00:00:00Z"},
			[]string{"the coming Friday", "Friday of next week"}, "UTC"},
		{"ISO date-time keeps its seconds", "2026-06-11T10:30:45", jun10, ny,
			[]string{"2026-06-11T14:30:45Z/2026-06-11T14:30:45Z"}, nil, ny},
		{"ISO date, space and time is 24-hour", "2026-06-11 15:30", jun10, ny,
			[]string{"2026-06-11T19:30:00Z/2026-06-11T19:30:00Z"}, nil, ny},
		{"9-5 reads across the day", "2026-06-11 9-5", jun10, ny,
			[]string{"2026-06-11T13:00:00Z/2026-06-11T21:00:00Z"}, nil, ny},
		{"range takes suffix from the end", "tomorrow 2-4pm", jun10, ny,
			[]string{"2026-06-11T18:00:00Z/2026-06-11T20:00:00Z"}, nil, ny},
		{"zone in text wins and keeps case; passed time rolls to tomorrow", "noon Europe/London", jun10, ny,
			[]string{"2026-06-11T11:00:00Z/2026-06-11T11:00:00Z"}, nil, "Europe/London"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := Resolve(tc.expr, utc(t, tc.now), tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			var got []Range
			if len(tc.want) == 1 {
				if res.Kind != Resolved || res.Range == nil {
					t.Fatalf("want resolved, got %+v", res)
				}
				got = []Range{*res.Range}
			} else {
				if res.Kind != Ambiguous || len(res.Options) != len(tc.want) {
					t.Fatalf("want %d options, got %+v", len(tc.want), res)
				}
				for i, o := range res.Options {
					wl, wr, _ := strings.Cut(tc.labels[i], "~")
					if o.Reason == "" || !strings.Contains(o.Reason, wr) || !strings.Contains(o.Label, wl) {
						t.Errorf("option %d: label %q reason %q, want label with %q", i, o.Label, o.Reason, tc.labels[i])
					}
					got = append(got, o.Range)
				}
			}
			for i, r := range got {
				if g := r.Start.Format(time.RFC3339) + "/" + r.End.Format(time.RFC3339); g != tc.want[i] {
					t.Errorf("range %d = %s, want %s", i, g, tc.want[i])
				}
				if r.Zone != tc.zoneOut || r.Start.Location() != time.UTC {
					t.Errorf("range %d zone %q loc %v", i, r.Zone, r.Start.Location())
				}
			}
		})
	}
}

func TestResolveErrors(t *testing.T) {
	now := utc(t, "2026-06-10T12:00:00Z")
	tests := []struct {
		name, expr, zone string
		check            func(error) bool
	}{
		{"30 February", "30 February", "UTC", func(e error) bool { var x InvalidDateError; return errors.As(e, &x) }},
		{"unknown zone in text", "noon Mars/Base", "UTC", func(e error) bool { var x UnknownZoneError; return errors.As(e, &x) }},
		{"empty zone", "tomorrow", "", func(e error) bool { var x UnknownZoneError; return errors.As(e, &x) }},
		{"not understood", "make it snappy", "UTC", func(e error) bool {
			var x NotUnderstoodError
			return errors.As(e, &x) && len(x.Examples) > 0
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Resolve(tc.expr, now, tc.zone); err == nil || !tc.check(err) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// The package must not read the system clock or the machine zone.
func TestNoSystemClock(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"time.Now(", "time.Since(", "time.Until(", "time.Local"} {
			if strings.Contains(string(src), bad) {
				t.Errorf("%s uses %s", f, bad)
			}
		}
	}
}

func TestWallTime(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	tests := []struct {
		name    string
		m       time.Month
		d, min  int
		want    []string
		skipped bool
	}{
		{"skipped gives the jump", time.March, 8, 150, []string{"2026-03-08T07:00:00Z"}, true},
		{"skipped time gives the exact second of the jump", time.March, 8, 127, []string{"2026-03-08T07:00:00Z"}, true},
		{"repeated gives both", time.November, 1, 90, []string{"2026-11-01T05:30:00Z", "2026-11-01T06:30:00Z"}, false},
	}
	for _, tt := range tests {
		got, skipped := WallTime(ny, 2026, tt.m, tt.d, tt.min)
		if skipped != tt.skipped || len(got) != len(tt.want) {
			t.Errorf("%s: got %v skipped=%v", tt.name, got, skipped)
			continue
		}
		for i, w := range tt.want {
			if !got[i].Equal(utc(t, w)) {
				t.Errorf("%s: instant %d = %s, want %s", tt.name, i, got[i].Format(time.RFC3339), w)
			}
		}
	}
}
