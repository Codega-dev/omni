package plugin

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HTTPClient returns an http.Client for the requests to omni a plugin builds
// itself, such as calls to another plugin's handler (POST /plugin/<handler>).
// timeout bounds a whole call, a repeated attempt included.
//
// Every request to the server the client is connected to is sent with the token
// Bearer names at that moment, so the plugin's own key is always the current
// one. When the server refuses that key (401: a restarted omni forgets the keys
// it handed out) the request is sent once more with a fresh one, by the same
// rules as Execute. A 401 comes from the server's authenticator, before the
// call reaches a handler, so nothing runs twice.
//
// **invariant:** a request to any other host is sent as it is, without a token.
// **invariant:** a request that already has an Authorization header, and one made
// under AsCaller, is sent once: a person's token is never replaced by the
// plugin's key.
// **On a 401 to a request whose body cannot be read again (Body without
// GetBody), or when there is no other key to try:** the 401 is the answer.
func (c *Client) HTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: omniTransport{c}}
}

// omniTransport is HTTPClient's RoundTripper.
type omniTransport struct{ c *Client }

func (t omniTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.c.http.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	if req.Header.Get("Authorization") != "" || !t.c.serves(req.URL) {
		return base.RoundTrip(req)
	}
	ctx := req.Context()
	key := t.c.Bearer(ctx)
	resp, err := base.RoundTrip(withBearer(req, key))
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	if _, asCaller := callerBearer(ctx); asCaller {
		return resp, nil
	}
	again := req.Body == nil || req.Body == http.NoBody
	if !again && req.GetBody == nil {
		return resp, nil
	}
	fresh, ok := t.c.renewKey(ctx, key)
	if !ok {
		return resp, nil
	}
	retry := withBearer(req, fresh)
	if !again {
		if retry.Body, err = req.GetBody(); err != nil {
			return resp, nil
		}
	}
	_, _ = io.CopyN(io.Discard, resp.Body, 64<<10)
	_ = resp.Body.Close()
	return base.RoundTrip(retry)
}

// withBearer is a copy of req that carries key; a RoundTripper may not change
// the request it is given.
func withBearer(req *http.Request, key string) *http.Request {
	out := req.Clone(req.Context())
	out.Header.Set("Authorization", "Bearer "+key)
	return out
}

// serves reports whether u is on the server c talks to.
func (c *Client) serves(u *url.URL) bool {
	e, err := url.Parse(strings.TrimSpace(c.endpoint))
	return err == nil && strings.EqualFold(u.Scheme, e.Scheme) && strings.EqualFold(u.Host, e.Host)
}
