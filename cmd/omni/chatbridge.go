package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// The OpenAI-compatible chat bridge: omni terminates the client's omni
// credential and federates the turn to mci's harness over loopback, so the
// garnish assistant (and any OpenAI client) talks to one URL — omni — while
// mci does the model/search/tool work behind it.
//
// This is a bridge, not a plugin method (PLUGINS.md): the /plugin/ proxy is
// POST-only opaque JSON under omni auth, which no OpenAI client speaks. The
// wire here is industry OpenAI shape — POST {origin}/v1/chat/completions,
// non-streaming v1 — and the mci credential (MCI_CHAT_TOKEN) never leaves the
// server: the client presents only its omni API key.
//
//	POST /v1/chat/completions   proxied to MCI_CHAT_URL verbatim
//	GET  /v1/models             proxied to the upstream's /v1/models
//
// **invariant:** the upstream bearer is server-held — it is read from the
// environment at request time and never logged, persisted, or echoed.
const (
	defaultChatUpstream = "http://127.0.0.1:11500/v1/chat/completions"
	chatBodyLimit       = 8 << 20
	chatReplyLimit      = 32 << 20
	chatTimeout         = 10 * time.Minute
)

// chatUpstreamURL is the mci harness chat-completions URL, from serverConfig
// (MCI_CHAT_URL ini key, hardcoded loopback default).
func chatUpstreamURL(cfg serverConfig) string {
	if u := strings.TrimSpace(cfg.MCIChatURL); u != "" {
		return u
	}
	return defaultChatUpstream
}

// chatUpstreamTimeout bounds one federated turn, from serverConfig
// (MCI_CHAT_TIMEOUT_SECS ini key, 10-minute default).
func chatUpstreamTimeout(cfg serverConfig) time.Duration {
	if cfg.MCIChatTimeoutSecs > 0 {
		return time.Duration(cfg.MCIChatTimeoutSecs) * time.Second
	}
	return chatTimeout
}

// chatBridgeHandler proxies OpenAI chat completions to the mci harness. Auth
// is the surrounding middleware's job (same chain as /query); this handler
// only validates the method, bounds the body, and relays it verbatim —
// unknown fields (tools, stop, seed) pass through rather than 400, so a newer
// client is answered, not rejected, by an older bridge.
func chatBridgeHandler(cfg serverConfig, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeChatErr(w, http.StatusMethodNotAllowed, "use POST")
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, chatBodyLimit))
		if err != nil || len(bytes.TrimSpace(body)) == 0 {
			writeChatErr(w, http.StatusBadRequest, "unreadable body")
			return
		}
		proxyChat(w, r.Context(), cfg, token, body)
	})
}

// chatModelsHandler proxies the upstream model list so a client (or the
// Settings page) can discover what the harness serves without knowing mci's
// address. Derived from MCI_CHAT_URL by trimming /chat/completions.
func chatModelsHandler(cfg serverConfig, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeChatErr(w, http.StatusMethodNotAllowed, "use GET")
			return
		}
		base := strings.TrimSuffix(chatUpstreamURL(cfg), "/chat/completions")
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, base+"/models", nil)
		if err != nil {
			writeChatErr(w, http.StatusBadGateway, "unreachable harness")
			return
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		client := &http.Client{Timeout: 30 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			writeChatErr(w, http.StatusBadGateway, "harness unreachable: "+shortErr(err))
			return
		}
		defer resp.Body.Close()
		relayChatReply(w, resp)
	})
}

// proxyChat POSTs body to upstream and relays the reply. Upstream errors
// keep their status and body (capped): a 503 with Retry-After from mci's
// interactive lane must reach the client as a 503, not a flattened 502.
func proxyChat(w http.ResponseWriter, ctx context.Context, cfg serverConfig, token string, body []byte) {
	upstream := chatUpstreamURL(cfg)
	timeout := chatUpstreamTimeout(cfg)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream, bytes.NewReader(body))
	if err != nil {
		writeChatErr(w, http.StatusBadGateway, "unreachable harness")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		writeChatErr(w, http.StatusGatewayTimeout, "harness unreachable: "+shortErr(err))
		return
	}
	defer resp.Body.Close()
	relayChatReply(w, resp)
}

// relayChatReply copies an upstream reply to the client, capped. Non-JSON
// bodies pass through untouched — the client, not the bridge, interprets
// them.
func relayChatReply(w http.ResponseWriter, resp *http.Response) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, chatReplyLimit))
	if err != nil {
		writeChatErr(w, http.StatusBadGateway, "unreadable harness reply")
		return
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		w.Header().Set("Retry-After", ra)
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(body)
}

func writeChatErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{"message": msg, "type": "omni_chat_bridge"},
	})
	w.Write(append(body, '\n'))
}

func shortErr(err error) string {
	s := err.Error()
	if i := len(s); i > 200 {
		return "…" + s[i-200:]
	}
	return s
}
