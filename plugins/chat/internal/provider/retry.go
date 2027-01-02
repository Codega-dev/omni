package provider

import (
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// maxAttempts is how often one turn is sent to a server that is busy.
	maxAttempts = 4
	// maxRetryWait is the longest wait before a turn is sent again. A server that asks for
	// more gets no second attempt: the person sees its answer rather than waiting on it.
	maxRetryWait = 30 * time.Second
)

// retryBase is the wait after the first failure of a server that names none; it doubles
// with each further one. Tests shorten it.
var retryBase = 500 * time.Millisecond

// busy reports whether status says that the same request may succeed a little later: the
// limit of requests was reached, or the server or one before it is overloaded. Nothing of an
// answer has been streamed then.
func busy(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// retryWait is how long to wait after the failed attempt, counted from 1, and whether to try
// again at all. It is what the Retry-After header asks for, in seconds or as a date, and else
// grows with the attempts, spread so that turns that failed together do not return together.
func retryWait(attempt int, header string, now time.Time) (time.Duration, bool) {
	if attempt >= maxAttempts {
		return 0, false
	}
	header = strings.TrimSpace(header)
	if secs, err := strconv.Atoi(header); err == nil && secs >= 0 {
		// Compared before it is multiplied, which a huge number would overflow.
		if secs > int(maxRetryWait/time.Second) {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if at, err := http.ParseTime(header); err == nil {
		wait := max(at.Sub(now), 0)
		return wait, wait <= maxRetryWait
	}
	wait := retryBase << (attempt - 1)
	return wait/2 + rand.N(wait/2+1), true
}

// sleep waits for d, or until ctx ends, whose error it returns then.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
