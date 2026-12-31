package calendar

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"golang.org/x/oauth2"
	gcal "google.golang.org/api/calendar/v3"
	"google.golang.org/api/googleapi"
)

// ErrNotSignedIn means Google has no usable token: it is missing, expired,
// revoked or refused. The fix is to sign in again.
var ErrNotSignedIn = errors.New("calendar: not signed in to Google")

// eligible says whether a move or cancel may change the event, and whether
// the event is one occurrence of a series. Only normal timed events the
// owner organizes are allowed, and never a whole series.
func eligible(it *gcal.Event) (r Refusal, only bool) {
	only = it.RecurringEventId != ""
	switch {
	case it.Start == nil || it.Start.DateTime == "":
		return RefusedAllDay, only
	case it.EventType != "" && it.EventType != "default":
		return RefusedEventType, only
	case it.Organizer == nil || !it.Organizer.Self:
		return RefusedNotOrganizer, only
	case len(it.Recurrence) > 0 && !only:
		return RefusedSeries, only
	}
	return "", only
}

// classify turns an error from Google into one of our kinds. It looks at the
// status and the structured reason, never at message text, and it copies
// nothing from Google: messages, URLs and bodies can hold addresses, titles
// and tokens.
func classify(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("calendar: google %s: %w", op, ctxErr(err))
	}
	unavailable := func(cause error) error {
		return fmt.Errorf("calendar: google %s: %w", op, UnavailableError{Cause: cause})
	}
	var re *oauth2.RetrieveError
	if errors.Is(err, ErrNotSignedIn) {
		return unavailable(ErrNotSignedIn)
	}
	if errors.As(err, &re) {
		if re.Response != nil && re.Response.StatusCode >= 500 {
			return unavailable(fmt.Errorf("google %s: token status %d", op, re.Response.StatusCode))
		}
		return unavailable(ErrNotSignedIn)
	}
	var ge *googleapi.Error
	if !errors.As(err, &ge) {
		return unavailable(fmt.Errorf("google %s: network error", op))
	}
	reasons := make([]string, len(ge.Errors))
	for i, e := range ge.Errors {
		reasons[i] = e.Reason
	}
	status := fmt.Errorf("google %s: status %d", op, ge.Code)
	switch {
	case ge.Code == http.StatusUnauthorized,
		ge.Code == http.StatusForbidden && slices.Contains(reasons, "insufficientPermissions"):
		return unavailable(ErrNotSignedIn)
	case ge.Code == http.StatusTooManyRequests, ge.Code >= 500,
		ge.Code == http.StatusForbidden && (slices.Contains(reasons, "rateLimitExceeded") ||
			slices.Contains(reasons, "userRateLimitExceeded") || slices.Contains(reasons, "quotaExceeded")):
		return unavailable(status)
	case ge.Code == http.StatusPreconditionFailed:
		return ConflictError{}
	case ge.Code == http.StatusNotFound, ge.Code == http.StatusGone:
		return NotFoundError{}
	}
	return InvalidError{Field: "request", Reason: status.Error()}
}

// ctxErr returns whichever context error err wraps.
func ctxErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return context.Canceled
}

// status returns the HTTP status of a Google error, or 0.
func status(err error) int {
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		return ge.Code
	}
	return 0
}

// withID puts the event id into the NotFound and Conflict errors of classify.
func withID(err error, id string) error {
	var nf NotFoundError
	var c ConflictError
	switch {
	case errors.As(err, &nf):
		return NotFoundError{ID: id}
	case errors.As(err, &c):
		return ConflictError{ID: id}
	}
	return err
}
