package plugin

import (
	"errors"
	"fmt"
	"time"
)

// Defer returns an error a bound-state handler returns from Do to say "not
// now": the handler cannot start because of something outside the work (no
// memory for a build, no free slot, an expired credential, a usage limit
// that resets in an hour) and wants to try again later.
//
// Contract: the claim's attempts are unchanged, the ticket does not move,
// and no TicketLog row is written. The runner records the deferral and the
// handler runs again at the first sweep or event at or after until, so the
// real granularity is the state's sweep interval.
func Defer(until time.Time, reason string) error {
	return &deferError{until: until, reason: reason}
}

type deferError struct {
	until  time.Time
	reason string
}

func (e *deferError) Error() string {
	if e.reason == "" {
		return fmt.Sprintf("defer until %s", e.until.Format(time.RFC3339))
	}
	return fmt.Sprintf("defer until %s: %s", e.until.Format(time.RFC3339), e.reason)
}

// IsDefer recognises a Defer error through wrapping (errors.As): it reports
// the until time and reason carried by the innermost Defer in the chain.
func IsDefer(err error) (until time.Time, reason string, ok bool) {
	var d *deferError
	if errors.As(err, &d) {
		return d.until, d.reason, true
	}
	return time.Time{}, "", false
}
