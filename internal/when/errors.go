package when

import "errors"

// errNoMatch means a piece of text is not the form that was tried. It never
// leaves the package.
var errNoMatch = errors.New("no match")

// NotUnderstoodError means the text is not a supported time expression.
type NotUnderstoodError struct {
	Examples []string
}

func (NotUnderstoodError) Error() string { return "time expression not understood" }

// InvalidDateError means the text has a supported form but names a date or
// time that cannot exist. Reason is one of a few fixed strings.
type InvalidDateError struct {
	Reason string
}

func (e InvalidDateError) Error() string { return "invalid date or time: " + e.Reason }

// UnknownZoneError means the zone name is empty, unknown, or "Local".
type UnknownZoneError struct {
	Zone string // truncated to 64 bytes
}

func (e UnknownZoneError) Error() string { return "unknown time zone: " + e.Zone }

func invalid(reason string) error { return InvalidDateError{Reason: reason} }

func notUnderstood() error {
	return NotUnderstoodError{Examples: []string{
		"tomorrow at 3pm",
		"next Friday",
		"2026-03-08 14:30",
		"in 2 hours",
		"Monday 2-4pm Europe/London",
	}}
}
