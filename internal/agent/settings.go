package agent

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Defaults for the settings below.
const (
	DefaultZone      = "UTC"
	DefaultWorkHours = "09:00-17:00"
	DefaultWorkDays  = "mon-fri"
)

var dayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// LoadZone loads an IANA zone name. "Local" and the empty name are rejected.
func LoadZone(name string) (*time.Location, error) {
	if name == "" || strings.EqualFold(name, "local") {
		return nil, errors.New("agent: not an IANA zone name")
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, errors.New("agent: not an IANA zone name")
	}
	return loc, nil
}

// ParseWorkHours reads "HH:MM-HH:MM" into minutes after midnight. "24:00" is
// allowed as the end.
func ParseWorkHours(s string) (start, end int, err error) {
	a, b, ok := strings.Cut(s, "-")
	if ok {
		if start, ok = parseClock(a); ok {
			end, ok = parseClock(b)
		}
	}
	if !ok || start >= end {
		return 0, 0, errors.New("agent: work hours must look like 09:00-17:00")
	}
	return start, end, nil
}

func parseClock(s string) (int, bool) {
	var h, m int
	if len(s) != 5 || s[2] != ':' {
		return 0, false
	}
	if _, err := fmt.Sscanf(s, "%02d:%02d", &h, &m); err != nil || h < 0 || m < 0 || m > 59 {
		return 0, false
	}
	n := h*60 + m
	return n, n <= 24*60
}

// ParseWorkDays reads a day list such as "mon-fri", "mon,wed,fri" or "sat-sun".
// A range may wrap past the end of the week.
func ParseWorkDays(s string) ([]time.Weekday, error) {
	bad := errors.New("agent: work days must look like mon-fri or mon,wed")
	var out []time.Weekday
	for _, part := range strings.Split(strings.ToLower(s), ",") {
		from, to, isRange := strings.Cut(strings.TrimSpace(part), "-")
		a := dayIndex(from)
		b := a
		if isRange {
			b = dayIndex(to)
		}
		if a < 0 || b < 0 {
			return nil, bad
		}
		for d := a; ; d = (d + 1) % 7 {
			out = append(out, time.Weekday(d))
			if d == b {
				break
			}
		}
	}
	return out, nil
}

func dayIndex(s string) int {
	for i, n := range dayNames {
		if s == n {
			return i
		}
	}
	return -1
}
