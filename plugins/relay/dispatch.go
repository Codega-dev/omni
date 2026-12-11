package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// shimTimeout is the per-dispatch budget for the target's HTTP shim call
// (30s default unless the handler has a named server Timeouts entry —
// requesting such an entry is the escape hatch, a server change per long
// handler). Handlers must complete or checkpoint within it; split long
// work into chained idempotent steps that read ticket state rather than
// relay-passed cursors, so retried steps are naturally idempotent against
// already-recorded progress.
const shimTimeout = 30 * time.Second

// PluginCaller invokes another omni plugin's handler through the server
// and decodes the JSON response into result. Plugins have no direct
// address for one another by design — every hop goes through the server,
// which authenticates the caller and vouches for its identity.
type PluginCaller func(ctx context.Context, handler string, body, result any) error

// newPluginCaller builds the caller relay uses to reach target handlers
// through the omni server's proxy — the same shape as search's
// newPluginCaller reaching git.readdir. Relay authenticates with its own
// API key; the server vouches relay's plugin-kind identity to the target.
func newPluginCaller(omniEndpoint, apiKey string) (PluginCaller, error) {
	u, err := url.Parse(strings.TrimSpace(omniEndpoint))
	if err != nil {
		return nil, fmt.Errorf("relay: plugin caller: parse endpoint: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("relay: plugin caller: endpoint %q needs a scheme and host", omniEndpoint)
	}
	base := u.Scheme + "://" + u.Host
	client := &http.Client{Timeout: shimTimeout + 5*time.Second}

	return func(ctx context.Context, handler string, body, result any) error {
		raw, err := json.Marshal(body)
		if err != nil {
			return &CallError{Handler: handler, Err: fmt.Errorf("encode request: %w", err)}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			base+"/plugin/"+handler, bytes.NewReader(raw))
		if err != nil {
			return &CallError{Handler: handler, Err: fmt.Errorf("build request: %w", err)}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := client.Do(req)
		if err != nil {
			// Transport failure: the target may or may not have run.
			// Retryable by definition — and safe only because targets
			// dedup on the idempotency key.
			return &CallError{Handler: handler, Retryable: true, Err: err}
		}
		defer resp.Body.Close()
		payload, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return &CallError{Handler: handler, Retryable: true, Err: fmt.Errorf("read response: %w", err)}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			msg := strings.TrimSpace(string(payload))
			// The proxy reports a downstream plugin's own error as 502
			// with a message; surface that rather than the status line.
			if resp.StatusCode == http.StatusBadGateway {
				var e struct {
					Message string `json:"message"`
				}
				if json.Unmarshal(payload, &e) == nil && e.Message != "" {
					msg = e.Message
				}
			}
			return &CallError{
				Handler:   handler,
				Status:    resp.StatusCode,
				Body:      msg,
				Retryable: retryableStatus(resp.StatusCode),
				Err:       fmt.Errorf("server %d: %s", resp.StatusCode, msg),
			}
		}
		if result != nil {
			if err := json.Unmarshal(payload, result); err != nil {
				// A 2xx with an undecodable body: the target ran (it
				// answered), so this is a handler error, not a retry.
				// Mis-shaped success is caller error — document it.
				return &CallError{Handler: handler, Err: fmt.Errorf("decode response: %w", err)}
			}
		}
		return nil
	}, nil
}

// CallError is one shim invocation's failure, classified at the point of
// failure so the sweep never has to re-derive it.
type CallError struct {
	Handler   string
	Status    int // HTTP status, 0 for transport failures
	Body      string
	Retryable bool // false → dead-letter, never infinite retry
	Err       error
}

func (e *CallError) Error() string {
	if e == nil || e.Err == nil {
		return "ok"
	}
	return e.Handler + ": " + e.Err.Error()
}

func (e *CallError) Unwrap() error { return e.Err }

// retryableStatus classifies dispatch outcomes: 502/503/504 (plus 429
// and other 5xx and transport failures) → retry with backoff; 4xx
// handler errors → dead-letter, never infinite retry. A 4xx means the
// target understood the call and refused it — retrying the same bytes
// on a timer cannot change that verdict.
func retryableStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, // 429: rate-limited, retry later
		http.StatusInternalServerError,
		http.StatusBadGateway,         // 502: downstream plugin error via proxy
		http.StatusServiceUnavailable, // 503
		http.StatusGatewayTimeout:     // 504
		return true
	}
	if status >= 500 {
		return true
	}
	return false
}

// envelope is what every invocation carries. The idempotency key is
// always present: targets use the SDK Deduper exactly as event handlers
// do. Non-idempotent targets are caller error.
type envelope struct {
	JobID          string          `json:"job_id"`
	IdempotencyKey string          `json:"idempotency_key"`
	Handler        string          `json:"handler"`
	Body           json.RawMessage `json:"body"`
	Attempt        int             `json:"attempt"`
	TicketID       string          `json:"ticket_id,omitempty"`
}

// dispatchJob invokes one claimed job's handler and reports the outcome.
// It never interprets the result beyond the transport classification —
// relay moves bytes on behalf of declared work; it never reads mailboxes
// or message content, and it never owns ticket semantics.
func dispatchJob(ctx context.Context, call PluginCaller, job Job) error {
	body := job.Body
	if len(body) == 0 {
		body = json.RawMessage("{}")
	}
	key := job.Key
	if key == "" {
		// Unkeyed jobs still carry a per-job key so the target's
		// deduper sees a stable value across this job's own retries.
		key = "relay-job-" + job.ID
	}
	env := envelope{
		JobID: job.ID, IdempotencyKey: key, Handler: job.Handler,
		Body: body, Attempt: job.Attempts + 1, TicketID: job.TicketID,
	}
	var result json.RawMessage
	if err := call(ctx, job.Handler, env, &result); err != nil {
		return err
	}
	return nil
}
