package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

// The OpenAI-compatible chat bridge: omni terminates the client's omni
// credential and relays the turn to a provider plugin through the same
// in-process relay /plugin/ and /mcp use (PluginHTTPHandler.Call), so the
// caller's identity, grants, quotas and delegated token apply exactly as
// for any plugin call. The server learns nothing about models: it relays
// and frames.
//
// A provider is any plugin with a registered handler named
// <prefix>.openai.models, where <prefix> has no dot. The server keeps no
// list of providers: it reads the registered handler names. Completions
// route by the model's prefix ("<prefix>/<rest>") when
// <prefix>.openai.completions is registered, and otherwise fall back to
// chat. /v1/models aggregates every provider's list, chat first.
//
// Streaming: a completions reply carrying a stream_id is answered as
// text/event-stream, polling <prefix>.openai.completions.next and framing
// each event as `data: <event>`; the stream is cancelled once when the
// client goes away or a next call fails.
const (
	chatBodyLimit = 8 << 20
)

// chatCall relays one plugin handler invocation through the plugin shim.
type chatCall func(ctx context.Context, handler string, body []byte) ([]byte, error)

// chatHandlers lists the registered handler names. It is the bridge's
// only window onto which providers exist.
type chatHandlers func() map[string]int

// chatBridge is the bridge's view of the plugin shim: relay a call and
// list registered handlers.
type chatBridge struct {
	call     chatCall
	handlers chatHandlers
}

// chatBridgeFrom adapts *engine.PluginHTTPHandler to chatBridge. It
// also gives every registered provider's <prefix>.openai.completions
// the 10-minute budget (a non-streamed completion waits for the whole
// answer); providers registered later get their budget when a
// completion for them is routed.
func chatBridgeFrom(h *engine.PluginHTTPHandler) chatBridge {
	return chatBridge{
		call: func(ctx context.Context, handler string, body []byte) ([]byte, error) {
			if strings.HasSuffix(handler, ".openai.completions") {
				if h.Timeouts == nil {
					h.Timeouts = map[string]time.Duration{}
				}
				if _, ok := h.Timeouts[handler]; !ok {
					h.Timeouts[handler] = 10 * time.Minute
				}
			}
			return h.Call(ctx, handler, body)
		},
		handlers: h.Router.HandlerStats,
	}
}

// chatBridgeCall adapts *engine.PluginHTTPHandler.Call to chatCall.
func chatBridgeCall(h *engine.PluginHTTPHandler) chatCall {
	return h.Call
}

// openaiProviders returns the provider prefixes, sorted, with chat first.
// A provider is any registered handler named <prefix>.openai.models where
// <prefix> has no dot.
func openaiProviders(handlers map[string]int) []string {
	var prefixes []string
	for name := range handlers {
		if !strings.HasSuffix(name, ".openai.models") {
			continue
		}
		prefix := strings.TrimSuffix(name, ".openai.models")
		if prefix == "" || strings.Contains(prefix, ".") {
			continue
		}
		prefixes = append(prefixes, prefix)
	}
	sort.Slice(prefixes, func(i, j int) bool {
		if prefixes[i] == "chat" {
			return true
		}
		if prefixes[j] == "chat" {
			return false
		}
		return prefixes[i] < prefixes[j]
	})
	return prefixes
}

// openaiPrefixForModel returns the registered completion provider for
// model, when model is "<prefix>/<rest>" and
// <prefix>.openai.completions is registered. Otherwise it returns "chat".
func openaiPrefixForModel(handlers map[string]int, model string) string {
	if prefix, _, ok := strings.Cut(model, "/"); ok && prefix != "" && handlers[prefix+".openai.completions"] > 0 {
		return prefix
	}
	return "chat"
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
// its stream and model fields, and relays the body unchanged to the
// provider the model names (chat when the model names no registered
// provider).
func chatBridgeHandler(b chatBridge) http.Handler {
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
			Stream bool   `json:"stream"`
			Model  string `json:"model"`
		}
		if err := json.Unmarshal(body, &probe); err != nil {
			writeChatErr(w, http.StatusBadRequest, "unreadable body")
			return
		}
		prefix := openaiPrefixForModel(b.handlers(), probe.Model)
		reqBody, _ := json.Marshal(map[string]any{
			"request":      json.RawMessage(body),
			"conversation": r.Header.Get("X-Omni-Conversation"),
		})
		raw, err := b.call(r.Context(), prefix+".openai.completions", reqBody)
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
		relayChatStream(w, r, b.call, prefix, reply.StreamID)
	})
}

// chatModelsHandler serves GET /v1/models by calling every provider's
// <prefix>.openai.models the caller may invoke, and merging their data
// lists — chat first, then the other providers in prefix order. A
// provider that fails or is not granted is left out; when
// chat.openai.models itself returns a status other than 200 and no other
// provider answered, its status and body are returned. If no provider
// answered at all, the first relay error (in provider order) is mapped
// through the usual error shape.
func chatModelsHandler(b chatBridge) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeChatErr(w, http.StatusMethodNotAllowed, "use GET")
			return
		}
		var merged []json.RawMessage
		var chatReply *chatPluginReply
		var firstErr error
		answered := false
		for _, prefix := range openaiProviders(b.handlers()) {
			raw, err := b.call(r.Context(), prefix+".openai.models", []byte(`{}`))
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			var reply chatPluginReply
			if err := json.Unmarshal(raw, &reply); err != nil || reply.Status == 0 {
				if firstErr == nil {
					firstErr = errors.New("unreadable plugin reply")
				}
				continue
			}
			if prefix == "chat" {
				cp := reply
				chatReply = &cp
			}
			if reply.Status != http.StatusOK {
				continue
			}
			answered = true
			var list struct {
				Data []json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(reply.Body, &list); err != nil {
				continue
			}
			merged = append(merged, list.Data...)
		}
		if answered {
			body, _ := json.Marshal(map[string]any{
				"object": "list",
				"data":   merged,
			})
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
		if chatReply != nil {
			writeChatReply(w, *chatReply)
			return
		}
		if firstErr != nil {
			writeChatRelayErr(w, firstErr)
			return
		}
		writeChatRelayErr(w, engine.ErrNoHandler)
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
// polling <prefix>.openai.completions.next until done. On client
// disconnect or a failed next call it cancels the stream once and stops.
func relayChatStream(w http.ResponseWriter, r *http.Request, call chatCall, prefix, streamID string) {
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
		_, _ = call(ctx, prefix+".openai.completions.cancel", body)
	}
	defer cancel()

	after := 0
	for {
		if r.Context().Err() != nil {
			cancel()
			return
		}
		body, _ := json.Marshal(map[string]any{"stream_id": streamID, "after": after})
		raw, err := call(r.Context(), prefix+".openai.completions.next", body)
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
