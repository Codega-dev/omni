package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// defaultHTTPTimeout caps a single GraphQL request. Long-running
	// plugin work (e.g. CI) is the plugin's responsibility to schedule
	// in goroutines or queues — the HTTP call to the engine should
	// finish in seconds.
	defaultHTTPTimeout = 30 * time.Second

	// maxResponseSize caps the reply body read into memory. It is the
	// same number as the server's default QUERY_REPLY_LIMIT (8 MiB),
	// past which the server answers with a REPLY_TOO_LARGE GraphQL
	// error instead of the reply; a server set higher needs a client
	// built with a matching value.
	maxResponseSize = 8 << 20
)

// Client posts GraphQL queries and mutations to the codegen server.
// One Client serves many concurrent calls — the underlying
// http.Client is the standard library's, which is goroutine-safe.
//
// **invariant:** every Execute call attaches the current Bearer token
// (the caller token under AsCaller, the plugin's key otherwise);
// the key is swappable (see Credentials.Refresh) so a re-bootstrapped
// key reaches every connection without rebuilding the client. An empty
// key is a programming error caught at New time.
type Client struct {
	endpoint string
	http     *http.Client
	// caFile is the private-CA bundle WebSocket dials also trust (see
	// Credentials.CAFile).
	caFile string

	mu sync.Mutex
	// apiKey is the current Bearer token. Read it via APIKey, never
	// directly — Refresh may swap it under concurrent calls.
	apiKey string
	// stateDir persists enrolled keys across restarts (see
	// writeCredentials in auth.go). Empty for socket, environment and
	// dev keys, which are never written to disk.
	stateDir string
	// refresh mints a replacement key (nil for configured keys, which
	// never refresh). lastRefresh throttles it: at most one refresh
	// runs per 10 seconds per client, shared by every connection and
	// call of that client, so a burst of simultaneous failures causes
	// one bootstrap call, not twenty.
	refresh     func() (string, error)
	lastRefresh time.Time
	// refreshing is open while a refresh runs and closed when it ends, nil
	// otherwise. renewKey waits on it.
	refreshing chan struct{}
}

// refreshCooldown bounds credential refreshes: one bootstrap call per
// client per cooldown, no matter how many connections drop together.
const refreshCooldown = 10 * time.Second

// Option mutates a Client at construction time. Reserved for HTTP
// client overrides, timeout overrides, and (future) tracing hooks.
type Option func(*Client)

// WithHTTPClient overrides the default http.Client. Useful for tests
// that want to stub the transport and for plugins running behind a
// proxy that needs custom configuration.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) { c.http = h }
}

// NewClient builds a Client from credentials. Returns an error when
// Credentials.Validate rejects them — typically the caller forgot
// to set the endpoint or key — and when the endpoint is a clear-text
// URL on another machine (see requireRemoteTLS): a key is never sent
// to another machine without TLS.
func NewClient(creds Credentials, opts ...Option) (*Client, error) {
	if err := creds.Validate(); err != nil {
		return nil, err
	}
	if err := requireRemoteTLS(creds.Endpoint); err != nil {
		return nil, err
	}
	httpClient, err := httpClientForCA(creds.CAFile)
	if err != nil {
		return nil, err
	}
	c := &Client{
		endpoint: creds.Endpoint,
		caFile:   creds.CAFile,
		apiKey:   creds.APIKey,
		refresh:  creds.Refresh,
		stateDir: creds.stateDir,
		http:     httpClient,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// Endpoint returns the GraphQL HTTP endpoint URL the client is
// configured against. Exposed so the Subscriber can derive the
// matching WebSocket URL.
func (c *Client) Endpoint() string { return c.endpoint }

// APIKey returns the current Bearer token. Exposed for the Subscriber's
// Authorization header. Plugins should never log this — handle it as
// a secret.
func (c *Client) APIKey() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.apiKey
}

// SetAPIKey swaps in a replacement Bearer token — the credentials
// frame the server sends down the registration connection on rotation
// lands here (see HandlerConn.pump). Every later Execute reads the
// new key, and an enrolled key is rewritten to the credentials file
// so the next process start keeps it. Socket and dev keys carry no
// state directory and are never persisted.
func (c *Client) SetAPIKey(key string) {
	c.mu.Lock()
	c.apiKey = key
	dir, endpoint := c.stateDir, c.endpoint
	c.mu.Unlock()
	if dir != "" && key != "" {
		_ = writeCredentials(dir, Credentials{Endpoint: endpoint, APIKey: key, stateDir: dir})
	}
}

// maybeRefresh swaps in a freshly minted key and reports whether it did.
// It is a no-op when the client has no Refresh (a configured key) or when
// a refresh already ran inside the cooldown — callers treat false as "fail
// as before". The cooldown stamp is taken before the Refresh call, so
// concurrent failures serialise on the mutex and only the first reaches
// the network.
func (c *Client) maybeRefresh() bool {
	c.mu.Lock()
	refresh := c.refresh
	if refresh == nil {
		c.mu.Unlock()
		return false
	}
	if time.Since(c.lastRefresh) < refreshCooldown {
		c.mu.Unlock()
		return false
	}
	c.lastRefresh = time.Now()
	done := make(chan struct{})
	c.refreshing = done
	c.mu.Unlock()

	key, err := refresh()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshing = nil
	close(done)
	if err != nil || key == "" {
		return false
	}
	c.apiKey = key
	return true
}

// renewKey answers the key to try again with after the server refused used:
// the client's key when that is another one by now, else one minted by
// maybeRefresh. It waits for a refresh already running, so of many calls
// refused together one refreshes and all get its key.
//
// **Ensures:** ok only with a key that is not used.
// **On a configured key, a refresh within the last refreshCooldown that did not
// replace used, a refresh that failed, or ctx ending:** ok is false; the refusal
// stands.
func (c *Client) renewKey(ctx context.Context, used string) (key string, ok bool) {
	for {
		c.mu.Lock()
		key, running := c.apiKey, c.refreshing
		c.mu.Unlock()
		if key != used {
			return key, true
		}
		if running == nil {
			if c.maybeRefresh() {
				key = c.APIKey()
				return key, key != used
			}
			// Refused by the cooldown, which another call may have started just now.
			c.mu.Lock()
			key, running = c.apiKey, c.refreshing
			c.mu.Unlock()
			if running == nil {
				return key, key != used
			}
		}
		select {
		case <-running:
		case <-ctx.Done():
			return "", false
		}
	}
}

// Execute POSTs a GraphQL document to the endpoint, returns the raw
// "data" payload. A GraphQL-level error (the response "errors" array)
// surfaces as *GraphQLError (single) or GraphQLErrors (multiple); a
// transport-level error (network, HTTP non-2xx, malformed envelope)
// surfaces as *TransportError. Callers can errors.As against either.
//
// vars may be nil for parameter-less queries.
func (c *Client) Execute(ctx context.Context, query string, vars map[string]any) (json.RawMessage, error) {
	key := c.Bearer(ctx)
	data, status, err := c.executeWithKey(ctx, query, vars, key)
	if _, asCaller := callerBearer(ctx); asCaller {
		// A rejected caller token is the caller's to renew (a grant
		// change or expiry ended it); refreshing the plugin's own key
		// would not help.
		return data, err
	}
	if status == http.StatusUnauthorized {
		// The server forgot our key (a restarted omni forgets every
		// ephemeral bootstrap key). Retry once with the fresh key; a
		// second 401 fails as before — a configured key the server
		// rejects is an operator problem, and renewKey refuses to touch it.
		if fresh, ok := c.renewKey(ctx, key); ok {
			data, _, err = c.executeWithKey(ctx, query, vars, fresh)
		}
	}
	return data, err
}

// executeWithKey is one Execute attempt with an explicit key. It reports
// the HTTP status alongside the result so Execute can spot a 401 even
// when the body is not a GraphQL envelope (the auth middleware answers
// 401 with plain text, which surfaces as a decode-envelope error).
func (c *Client) executeWithKey(ctx context.Context, query string, vars map[string]any, key string) (json.RawMessage, int, error) {
	body, err := json.Marshal(gqlRequest{Query: query, Variables: vars})
	if err != nil {
		return nil, 0, &TransportError{Op: "encode", Err: err}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, &TransportError{Op: "build-request", Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	// Mutation idempotency: a key on the call context rides as
	// X-Idempotency-Key so retried mutations return the original result
	// instead of re-applying (server keeps user-scoped (key → result)).
	if key, ok := idempotencyKeyFromContext(ctx); ok {
		req.Header.Set("X-Idempotency-Key", key)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, &TransportError{Op: "http", Err: err}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return nil, resp.StatusCode, &TransportError{Op: "read-body", Err: err}
	}
	if len(raw) > maxResponseSize {
		return nil, resp.StatusCode, &TransportError{
			Op:  "decode-envelope",
			Err: undecodableBody(resp.StatusCode, raw),
		}
	}

	var env gqlResponse
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, resp.StatusCode, &TransportError{
			Op:  "decode-envelope",
			Err: undecodableBody(resp.StatusCode, raw),
		}
	}
	switch len(env.Errors) {
	case 0:
		// fall through
	case 1:
		return nil, resp.StatusCode, env.Errors[0]
	default:
		return nil, resp.StatusCode, GraphQLErrors(env.Errors)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, &TransportError{
			Op:  "http-status",
			Err: fmt.Errorf("server returned HTTP %d", resp.StatusCode),
		}
	}
	return env.Data, resp.StatusCode, nil
}

// Mutation is a typed-result wrapper around Execute: it decodes the
// returned `data` JSON into into. Pass a pointer to a zero-value
// struct shaped like the mutation's selection set; standard
// encoding/json rules apply.
//
// Returns *TransportError when decode fails (the server response
// doesn't match into's shape), and *GraphQLError / GraphQLErrors for
// any reported errors from the server.
func (c *Client) Mutation(ctx context.Context, query string, vars map[string]any, into any) error {
	data, err := c.Execute(ctx, query, vars)
	if err != nil {
		return err
	}
	if into == nil {
		return nil
	}
	if err := json.Unmarshal(data, into); err != nil {
		return &TransportError{Op: "decode-result", Err: err}
	}
	return nil
}

// gqlRequest is the GraphQL-over-HTTP request body.
type gqlRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables,omitempty"`
}

// gqlResponse is the GraphQL-over-HTTP response envelope.
type gqlResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []*GraphQLError `json:"errors"`
}

// maxErrorBody is how much of an undecodable reply an error quotes.
const maxErrorBody = 2000

// undecodableBody describes a reply that is not a GraphQL envelope. It
// quotes only the start: callers log the error, and quoting a whole
// over-limit reply once wrote 8 MiB per failure into a log.
func undecodableBody(status int, raw []byte) error {
	body := strings.TrimSpace(string(raw))
	if len(raw) > maxResponseSize {
		return fmt.Errorf("HTTP %d: reply is larger than the %d byte limit; ask for fewer rows (starts %q)", status, maxResponseSize, body[:200])
	}
	if len(body) > maxErrorBody {
		body = fmt.Sprintf("%s... (%d bytes cut)", body[:maxErrorBody], len(body)-maxErrorBody)
	}
	return fmt.Errorf("HTTP %d: %s", status, body)
}
