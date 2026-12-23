package engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A body over the limit is refused as too large, not cut short and called
// malformed JSON; one at the limit is read whole.
func TestHTTPHandlerRefusesAnOversizedBody(t *testing.T) {
	eng := newReplyLimitEngine(t)
	const head, tail = `{"query":"{ big }","variables":{"x":"`, `"}}`
	for _, tc := range []struct{ size, status int }{
		{maxQueryBody, http.StatusOK},
		{maxQueryBody + 1, http.StatusRequestEntityTooLarge},
	} {
		body := head + strings.Repeat("a", tc.size-len(head)-len(tail)) + tail
		w := httptest.NewRecorder()
		eng.HTTPHandler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(body)))
		if w.Code != tc.status {
			t.Errorf("%d bytes: status %d, want %d (%.80s)", tc.size, w.Code, tc.status, w.Body.String())
		}
	}
}
