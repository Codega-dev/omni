package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

// The OpenAI-compatible chat bridge: omni terminates the client's omni
// credential and relays the turn to the chat plugin through the same
// in-process relay /plugin/ and /mcp use (PluginHTTPHandler.Call), so the
// caller's identity, grants, quotas and delegated token apply exactly as
// for any plugin call. The server learns nothing about models: it relays
// and frames.
//
//	POST /v1/chat/completions   → chat.openai.completions
//	GET  /v1/models             → chat.openai.models
//
// Streaming: a completions reply carrying a stream_id is answered as
// text/event-stream, polling chat.openai.completions.next and framing
// each event as `data: <event>`; the stream is cancelled once when the
// client goes away or a next call fails.
const (
	chatBodyLimit = 8 << 20
)

// chatCall relays one plugin handler invocation through the plugin shim.
type chatCall func(ctx context.Context, handler string, body []byte) ([]byte, error)

// chatBridgeCall adapts *engine.PluginHTTPHandler.Call to chatCall.
func chatBridgeCall(h *engine.PluginHTTPHandler) chatCall {
	return h.Call
}

// chatPluginReply is the envelope every chat.openai.* handler returns for
// a non-streaming answer: an HTTP status and a JSON body, relayed as-is.
type chatPluginReply struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
	// StreamID, when present, names a streaming completion instead.
	StreamID string `json:"stream_id"`
}

// chatNextReply is one chat.openai.completions.next answer.
type chatNextReply struct {
	Events []string `json:"events"`
	Next   int      `json:"next"`
	Done   bool     `json:"done"`
}

// chatBridgeHandler serves POST /v1/chat/completions. Auth is the
// surrounding middleware's job; this handler bounds the body, reads only
// its stream flag, and relays the body unchanged to the chat plugin.
func chatBridgeHandler(call chatCall) http.Handler {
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
		var probe struct {
			Stream bool `json:"stream"`
		}
		if err := json.Unmarshal(body, &probe); err != nil {
			writeChatErr(w, http.StatusBadRequest, "unreadable body")
			return
		}
		reqBody, _ := json.Marshal(map[string]any{
			"request":      json.RawMessage(body),
			"conversation": r.Header.Get("X-Omni-Conversation"),
		})
		raw, err := call(r.Context(), "chat.openai.completions", reqBody)
		if err != nil {
			writeChatRelayErr(w, err)
			return
		}
		var reply chatPluginReply
		if err := json.Unmarshal(raw, &reply); err != nil || reply.Status == 0 {
			writeChatErr(w, http.StatusBadGateway, "unreadable plugin reply")
			return
		}
		if reply.StreamID == "" {
			writeChatReply(w, reply)
			return
		}
		relayChatStream(w, r, call, reply.StreamID)
	})
}

// chatModelsHandler serves GET /v1/models by relaying chat.openai.models.
func chatModelsHandler(call chatCall) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeChatErr(w, http.StatusMethodNotAllowed, "use GET")
			return
		}
		raw, err := call(r.Context(), "chat.openai.models", []byte(`{}`))
		if err != nil {
			writeChatRelayErr(w, err)
			return
		}
		var reply chatPluginReply
		if err := json.Unmarshal(raw, &reply); err != nil || reply.Status == 0 {
			writeChatErr(w, http.StatusBadGateway, "unreadable plugin reply")
			return
		}
		writeChatReply(w, reply)
	})
}

// writeChatReply writes a plugin reply's status and body unchanged.
func writeChatReply(w http.ResponseWriter, reply chatPluginReply) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(reply.Status)
	if len(reply.Body) > 0 {
		_, _ = w.Write(reply.Body)
	}
}

// relayChatStream answers a streaming completion as text/event-stream,
// polling chat.openai.completions.next until done. On client disconnect
// or a failed next call it cancels the stream once and stops.
func relayChatStream(w http.ResponseWriter, r *http.Request, call chatCall, streamID string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeChatErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	cancelled := false
	cancel := func() {
		if cancelled {
			return
		}
		cancelled = true
		body, _ := json.Marshal(map[string]string{"stream_id": streamID})
		// The request context may already be done (client gone); cancel
		// on a fresh context so the plugin still hears it.
		ctx, cancelCtx := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelCtx()
		_, _ = call(ctx, "chat.openai.completions.cancel", body)
	}
	defer cancel()

	after := 0
	for {
		if r.Context().Err() != nil {
			cancel()
			return
		}
		body, _ := json.Marshal(map[string]any{"stream_id": streamID, "after": after})
		raw, err := call(r.Context(), "chat.openai.completions.next", body)
		if err != nil {
			cancel()
			return
		}
		var next chatNextReply
		if err := json.Unmarshal(raw, &next); err != nil {
			cancel()
			return
		}
		for _, event := range next.Events {
			if _, err := io.WriteString(w, "data: "+event+"\n\n"); err != nil {
				cancel()
				return
			}
		}
		flusher.Flush()
		if next.Done {
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			flusher.Flush()
			// Stream finished cleanly: do not cancel. Prevent the
			// deferred cancel from firing by marking it used.
			cancelled = true
			return
		}
		after = next.Next
	}
}

// writeChatRelayErr maps relay errors to the OpenAI error shape.
func writeChatRelayErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, engine.ErrNotAuthorized):
		writeChatErr(w, http.StatusForbidden, "not authorized to invoke handler")
	case errors.Is(err, engine.ErrNoHandler):
		writeChatErr(w, http.StatusServiceUnavailable, "no plugin registered for handler")
	case errors.Is(err, context.DeadlineExceeded):
		writeChatErr(w, http.StatusGatewayTimeout, "plugin handler timed out")
	default:
		var rpcErr *engine.PluginRPCError
		if errors.As(err, &rpcErr) && rpcErr.Message != "" {
			status := http.StatusBadGateway
			if rpcErr.Code == pluginproto.CodeRequestTooLarge {
				status = http.StatusRequestEntityTooLarge
			}
			writeChatErr(w, status, rpcErr.Message)
			return
		}
		writeChatErr(w, http.StatusBadGateway, "plugin error")
	}
}

func writeChatErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{"message": msg, "type": "omni"},
	})
	_, _ = w.Write(append(body, '\n'))
}
