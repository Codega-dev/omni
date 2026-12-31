package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// busyServer answers with status, and header as its Retry-After, until it was asked fails
// times, and with a turn that says "hello" from then on. asked counts the requests, and
// each must carry the whole body.
func busyServer(t *testing.T, status, fails int, header string) (p Provider, asked *int) {
	t.Helper()
	was := retryBase
	retryBase = time.Millisecond
	asked = new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*asked++
		if body, _ := io.ReadAll(r.Body); !strings.Contains(string(body), "good day") {
			t.Errorf("request %d: body %q", *asked, body)
		}
		if *asked <= fails {
			if header != "" {
				w.Header().Set("Retry-After", header)
			}
			http.Error(w, "too many", status)
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(func() { srv.Close(); retryBase = was })
	return New(Config{Endpoint: srv.URL}), asked
}

func TestChat_AsksABusyServerAgain(t *testing.T) {
	for _, c := range []struct {
		name          string
		status, fails int
		header        string
		asked         int
		says          string // of the error; empty for an answer
	}{
		{name: "limit reached", status: 429, fails: 2, asked: 3},
		{name: "overloaded", status: 503, fails: 3, asked: 4},
		{name: "asks for no wait", status: 429, fails: 1, header: "0", asked: 2},
		{name: "a date that has passed", status: 429, fails: 1, header: "Wed, 21 Oct 2015 07:28:00 GMT", asked: 2},
		{name: "busy to the end", status: 429, fails: 9, asked: maxAttempts, says: "429 Too Many Requests: too many"},
		{name: "asks for an hour", status: 429, fails: 1, header: "3600", asked: 1, says: "429"},
		{name: "not a matter of time", status: 400, fails: 1, asked: 1, says: "400"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, asked := busyServer(t, c.status, c.fails, c.header)
			got, err := p.Chat(context.Background(), "m", []Message{{Role: "user", Content: "good day"}}, nil, "", nil)
			if *asked != c.asked {
				t.Errorf("asked %d times, want %d", *asked, c.asked)
			}
			if c.says != "" {
				if err == nil || !strings.Contains(err.Error(), c.says) {
					t.Errorf("error %v, want %q", err, c.says)
				}
				return
			}
			if err != nil || got.Content != "hello" {
				t.Errorf("got %q, %v", got.Content, err)
			}
		})
	}
}

// stopWhenRead stops the turn once the server's answer was read and its body closed.
type stopWhenRead struct {
	io.ReadCloser
	stop context.CancelFunc
}

func (b stopWhenRead) Close() error { defer b.stop(); return b.ReadCloser.Close() }

// A turn whose time is over before it could ask again fails with what the server said.
func TestChat_ATurnWithoutTimeToWait(t *testing.T) {
	p, asked := busyServer(t, 429, 9, "20")
	ctx, stop := context.WithTimeout(context.Background(), 19*time.Second)
	defer stop()
	_, err := p.Chat(ctx, "m", []Message{{Role: "user", Content: "good day"}}, nil, "", nil)
	if err == nil || !strings.Contains(err.Error(), "429") || ctx.Err() != nil || *asked != 1 {
		t.Errorf("says %v, asked %d times, the turn: %v", err, *asked, ctx.Err())
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestChat_AStoppedTurnDoesNotWait(t *testing.T) {
	p, asked := busyServer(t, 429, 9, "20")
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	p.(*openai).http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err == nil {
			resp.Body = stopWhenRead{resp.Body, stop}
		}
		return resp, err
	})
	_, err := p.Chat(ctx, "m", []Message{{Role: "user", Content: "good day"}}, nil, "", nil)
	if !errors.Is(err, context.Canceled) || *asked != 1 {
		t.Errorf("says %v, asked %d times", err, *asked)
	}
}
