package calendar

// All errors are value types. Match them with errors.As. They carry IDs only,
// never titles or descriptions.

// NotFoundError means the event does not exist.
type NotFoundError struct{ ID string }

func (e NotFoundError) Error() string { return "calendar: event not found: " + e.ID }

// ConflictError means the event changed since the caller read it.
type ConflictError struct{ ID string }

func (e ConflictError) Error() string { return "calendar: event changed: " + e.ID }

// UnavailableError means the calendar could not be reached.
type UnavailableError struct{ Cause error }

func (e UnavailableError) Error() string { return "calendar: unavailable" }
func (e UnavailableError) Unwrap() error { return e.Cause }

// FreeBusyUnknownError says one attendee's free/busy could not be read.
// Reason is a short fixed string.
type FreeBusyUnknownError struct {
	Attendee string
	Reason   string
}

func (e FreeBusyUnknownError) Error() string {
	return "calendar: free/busy unknown for " + e.Attendee + ": " + e.Reason
}

// InvalidError means an input is not acceptable.
type InvalidError struct{ Field, Reason string }

func (e InvalidError) Error() string { return "calendar: invalid " + e.Field + ": " + e.Reason }
