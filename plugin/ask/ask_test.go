package ask

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/omni/plugin"
)

// serve is a chat plugin that answers each call with the next of answers, a status or a
// JSON body, and records the calls.
func serve(t *testing.T, answers ...any) (*Chat, *[]string) {
	t.Helper()
	var calls []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, strings.TrimPrefix(r.URL.Path, "/plugin/chat.openai.completions")+" "+r.Header.Get("Authorization"))
		if strings.HasSuffix(r.URL.Path, ".cancel") {
			return
		}
		a := answers[0]
		if len(answers) > 1 {
			answers = answers[1:]
		}
		if code, ok := a.(int); ok {
			w.WriteHeader(code)
			return
		}
		_ = json.NewEncoder(w).Encode(a)
	}))
	t.Cleanup(ts.Close)
	client, err := plugin.NewClient(plugin.Credentials{Endpoint: ts.URL + "/query", APIKey: "plugin-key"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(client)
	if err != nil {
		t.Fatal(err)
	}
	c.pause = time.Millisecond
	return c, &calls
}

func events(done bool, events ...string) map[string]any {
	return map[string]any{"events": events, "next": len(events), "done": done}
}

func TestAsk(t *testing.T) {
	begun := map[string]any{"status": 200, "stream_id": "s1"}
	const hel, lo, stop = `{"choices":[{"delta":{"content":"Hel"}}]}`, `{"choices":[{"delta":{"content":"lo"}}]}`, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`
	refused := func(status int, code, message string) map[string]any {
		return map[string]any{"status": status, "body": map[string]any{"error": map[string]any{"message": message, "code": code}}}
	}
	for name, tc := range map[string]struct {
		answers []any
		want    string
		err     string
		denied  bool
		calls   int
	}{
		"a stream":             {[]any{begun, events(false, hel), events(true, lo, stop, "[DONE]")}, "Hello", "", false, 3},
		"busy at first":        {[]any{503, begun, events(true, hel, stop)}, "Hel", "", false, 3},
		"broken off, then not": {[]any{begun, events(true, hel), begun, events(true, hel, stop)}, "Hel", "", false, 4},
		"away":                 {[]any{502}, "", "could not be reached", false, maxTries},
		"broken off each time": {[]any{begun, events(true, hel), begun, events(true, hel), begun, events(true, hel), begun, events(true, hel)}, "", "broke off", false, 2 * maxTries},
		"rate limited":         {[]any{refused(429, "", "slow down")}, "", "slow down", true, maxTries},
		"sign-in over":         {[]any{401}, "", "start it again", true, 1},
		"cut off":              {[]any{begun, events(true, `{"choices":[{"delta":{},"finish_reason":"length"}]}`)}, "", "too long", false, 2},
		"no grant":             {[]any{403}, "", "chat_user", true, 1},
		"no quota":             {[]any{refused(429, "quota_exceeded", "Your quota is spent.")}, "", "quota is spent", true, 1},
		"no model":             {[]any{refused(404, "model_not_found", "no default model")}, "", "no AI model is set up", true, 1},
		"stopped part way":     {[]any{begun, 403}, "", "chat_user", true, 3}, // and the stream is cancelled
	} {
		t.Run(name, func(t *testing.T) {
			c, calls := serve(t, tc.answers...)
			ctx, err := plugin.AsCaller(plugin.WithCallerToken(context.Background(), "caller-tok"))
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.Ask(ctx, "Say hello.")
			if got != tc.want || (tc.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("%q, %v; want %q, %q", got, err, tc.want, tc.err)
			}
			var coded *plugin.CodedError
			if errors.As(err, &coded) != tc.denied {
				t.Errorf("%v is a refusal: %v, want %v", err, !tc.denied, tc.denied)
			}
			var stop *Stop
			if want := err != nil && name != "cut off" && name != "broken off each time"; errors.As(err, &stop) != want {
				t.Errorf("%v ends the work: %v, want %v", err, !want, want)
			}
			if len(*calls) != tc.calls {
				t.Errorf("calls = %q, want %d", *calls, tc.calls)
			}
			for _, call := range *calls {
				if !strings.HasSuffix(call, "Bearer caller-tok") {
					t.Errorf("%q does not carry the caller's token", call)
				}
			}
		})
	}
}

// TestAvailable: a client offers what needs a model only to whom one answers.
func TestAvailable(t *testing.T) {
	models := func(status int, data ...any) map[string]any {
		return map[string]any{"status": status, "body": map[string]any{"data": data}}
	}
	for name, tc := range map[string]struct {
		answer any
		want   bool
	}{
		"a model":         {models(200, map[string]any{"id": "default"}), true},
		"none set up":     {models(200), false},
		"no chat_user":    {403, false},
		"no chat plugin":  {502, false},
		"refused by chat": {models(401), false},
	} {
		c, _ := serve(t, tc.answer)
		ctx, err := plugin.AsCaller(plugin.WithCallerToken(context.Background(), "caller-tok"))
		if err != nil {
			t.Fatal(err)
		}
		if got := c.Available(ctx); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// TestAsk_Cancelled: a question nobody waits for any more is stopped at the model too.
func TestAsk_Cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(plugin.WithCallerToken(context.Background(), "caller-tok"))
	var cancelled bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ".next"):
			cancel()
			_ = json.NewEncoder(w).Encode(events(false))
		case strings.HasSuffix(r.URL.Path, ".cancel"):
			cancelled = true
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "stream_id": "s1"})
		}
	}))
	defer ts.Close()
	client, err := plugin.NewClient(plugin.Credentials{Endpoint: ts.URL + "/query", APIKey: "plugin-key"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(client)
	if err != nil {
		t.Fatal(err)
	}
	asCaller, err := plugin.AsCaller(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Ask(asCaller, "x"); !errors.Is(err, context.Canceled) || !cancelled {
		t.Errorf("%v, the stream was cancelled: %v", err, cancelled)
	}
}
