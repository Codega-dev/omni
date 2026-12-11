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

// shimTimeout budgets one sibling-handler call through the server proxy.
const shimTimeout = 30 * time.Second

// PluginCaller invokes another omni plugin's handler through the server
// and decodes the JSON response into result. Plugins have no direct
// address for one another by design — every hop goes through the server,
// which authenticates the caller and vouches for its identity.
type PluginCaller func(ctx context.Context, handler string, body, result any) error

// newPluginCaller builds the caller from the bootstrap credentials.
func newPluginCaller(omniEndpoint, apiKey string) (PluginCaller, error) {
	u, err := url.Parse(strings.TrimSpace(omniEndpoint))
	if err != nil {
		return nil, fmt.Errorf("comms: plugin caller: parse endpoint: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("comms: plugin caller: endpoint %q needs a scheme and host", omniEndpoint)
	}
	base := u.Scheme + "://" + u.Host
	client := &http.Client{Timeout: shimTimeout + 5*time.Second}

	return func(ctx context.Context, handler string, body, result any) error {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("comms: call %s: encode: %w", handler, err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			base+"/plugin/"+handler, bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("comms: call %s: build: %w", handler, err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("comms: call %s: %w", handler, err)
		}
		defer resp.Body.Close()
		payload, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return fmt.Errorf("comms: call %s: read: %w", handler, err)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("comms: call %s: HTTP %d: %s", handler, resp.StatusCode, strings.TrimSpace(string(payload)))
		}
		if result == nil {
			return nil
		}
		if err := json.Unmarshal(payload, result); err != nil {
			return fmt.Errorf("comms: call %s: decode: %w", handler, err)
		}
		return nil
	}, nil
}
