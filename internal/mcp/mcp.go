package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"sync"
	"time"
)

// ProtocolVersion is the MCP revision this server speaks.
const ProtocolVersion = "2025-06-18"

// SessionHeader carries the session id on Streamable HTTP.
const SessionHeader = "Mcp-Session-Id"

// sessionTTL is the idle lifetime of a session.
const sessionTTL = time.Hour

// MaxBody bounds one JSON-RPC message. It is the one limit: ReadBody
// enforces it for every entry point.
const MaxBody = 4 << 20

// ErrBodyTooLarge is what ReadBody returns for a body over MaxBody.
var ErrBodyTooLarge = fmt.Errorf("request body exceeds %d bytes", MaxBody)

// ReadBody reads one request body, refusing (never truncating) one over
// MaxBody. Callers answer a failure with WriteBodyError and dispatch nothing.
func ReadBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, MaxBody+1))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if len(body) > MaxBody {
		return nil, ErrBodyTooLarge
	}
	return body, nil
}

// WriteBodyError answers a failed ReadBody with a single JSON-RPC error
// whose id is null, naming the cause.
func WriteBodyError(w http.ResponseWriter, err error) {
	code := codeParse
	if errors.Is(err, ErrBodyTooLarge) {
		code = codeInvalidRequest
	}
	writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{code, err.Error()}})
}

// JSON-RPC error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
)

// Tool is one callable. A Call error becomes isError content. ReadOnly
// marks tools that only read: tools/list advertises it as the standard
// annotations.readOnlyHint so a client can decide which calls need a
// person's approval.
//
// **invariant:** Owner comes from the authenticated identity that holds the
// tool — "omni" for the server's own tools, or the owner resolved from the
// connection's authenticated identity — and never from a plugin's own text.
// tools/list writes it as _meta["omni/owner"]; empty omits _meta.
type Tool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	ReadOnly    bool
	Owner       string
	Call        func(ctx context.Context, args json.RawMessage) (string, error)
}

// Resource is one readable document.
type Resource struct {
	URI         string
	Name        string
	Description string
	MIMEType    string
	Text        string
}

// Server is an MCP endpoint. Mount it as an http.Handler.
type Server struct {
	Name         string
	Version      string
	Instructions string
	Tools        []Tool
	Resources    []Resource
	// ToolsFor, when set, resolves the tool list per request (so callers
	// can filter or append by identity). Nil serves Tools.
	ToolsFor func(ctx context.Context) []Tool
	// Logger receives recovered panics. Nil uses slog.Default.
	Logger *slog.Logger

	mu       sync.Mutex
	sessions map[string]*session
	now      func() time.Time
}

type session struct {
	client  string
	created time.Time
	last    time.Time
}

type clientKey struct{}

// ClientName returns the MCP client name attached to ctx by the session
// the request presented, or "".
func ClientName(ctx context.Context) string {
	s, _ := ctx.Value(clientKey{}).(string)
	return s
}

// WithClientName returns ctx carrying a client name (as a session would).
func WithClientName(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, clientKey{}, name)
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (s *Server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Server) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// originOK reports whether the Origin header, when present, names the host
// the request was sent to.
func originOK(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Host == r.Host
}

// ServeHTTP handles one JSON-RPC message per POST.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !originOK(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	body, err := ReadBody(r.Body)
	if err != nil {
		WriteBodyError(w, err)
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(bytes.TrimSpace(body), &req); err != nil {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{codeParse, "parse error: " + err.Error()}})
		return
	}
	isNotification := len(req.ID) == 0
	if req.JSONRPC != "2.0" || req.Method == "" {
		if isNotification {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{codeInvalidRequest, "invalid request"}})
		return
	}

	ctx := r.Context()
	sid := r.Header.Get(SessionHeader)
	if name, ok := s.touch(sid); ok {
		ctx = WithClientName(ctx, name)
	}

	if isNotification {
		// notifications/initialized, notifications/cancelled and any other
		// notification: accepted, never answered.
		w.WriteHeader(http.StatusAccepted)
		return
	}

	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	if req.Method == "initialize" {
		id := s.open(ctx, req.Params)
		w.Header().Set(SessionHeader, id)
	}
	func() {
		defer func() {
			if p := recover(); p != nil {
				s.logger().Error("mcp: panic in handler", "method", req.Method, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
				resp.Result = nil
				resp.Error = &rpcError{codeInternal, "internal error"}
			}
		}()
		resp.Result, resp.Error = s.dispatch(ctx, req)
	}()
	writeRPC(w, resp)
}

func writeRPC(w http.ResponseWriter, resp rpcResponse) {
	if resp.Error == nil && resp.Result == nil {
		resp.Result = struct{}{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// open mints a session from an initialize request.
func (s *Server) open(ctx context.Context, params json.RawMessage) string {
	var p struct {
		ClientInfo struct {
			Name string `json:"name"`
		} `json:"clientInfo"`
	}
	_ = json.Unmarshal(params, &p)
	var b [16]byte
	_, _ = rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = map[string]*session{}
	}
	for k, v := range s.sessions {
		if now.Sub(v.last) > sessionTTL {
			delete(s.sessions, k)
		}
	}
	s.sessions[id] = &session{client: p.ClientInfo.Name, created: now, last: now}
	return id
}

// touch refreshes a live session and returns its client name. Unknown or
// expired ids are not an error: sessions are optional in the spec.
func (s *Server) touch(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	if !ok {
		return "", false
	}
	now := s.clock()
	if now.Sub(sess.last) > sessionTTL {
		delete(s.sessions, id)
		return "", false
	}
	sess.last = now
	return sess.client, true
}

func (s *Server) tools(ctx context.Context) []Tool {
	if s.ToolsFor != nil {
		return s.ToolsFor(ctx)
	}
	return s.Tools
}

func (s *Server) dispatch(ctx context.Context, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		return map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities": map[string]any{
				"tools":     map[string]any{},
				"resources": map[string]any{},
			},
			"serverInfo":   map[string]any{"name": s.Name, "version": s.Version},
			"instructions": s.Instructions,
		}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		out := []map[string]any{}
		for _, t := range s.tools(ctx) {
			schema := t.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object"}`)
			}
			entry := map[string]any{"name": t.Name, "description": t.Description, "inputSchema": schema}
			if t.ReadOnly {
				entry["annotations"] = map[string]any{"readOnlyHint": true}
			}
			if t.Owner != "" {
				entry["_meta"] = map[string]any{"omni/owner": t.Owner}
			}
			out = append(out, entry)
		}
		return map[string]any{"tools": out}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			return nil, &rpcError{codeInvalidParams, "tools/call needs a name"}
		}
		for _, t := range s.tools(ctx) {
			if t.Name != p.Name {
				continue
			}
			text, err := t.Call(ctx, p.Arguments)
			if err != nil {
				return toolResult(err.Error(), true), nil
			}
			return toolResult(text, false), nil
		}
		return nil, &rpcError{codeInvalidParams, "unknown tool: " + p.Name}
	case "resources/list":
		out := []map[string]any{}
		for _, r := range s.Resources {
			out = append(out, map[string]any{"uri": r.URI, "name": r.Name, "description": r.Description, "mimeType": r.MIMEType})
		}
		return map[string]any{"resources": out}, nil
	case "resources/read":
		var p struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.URI == "" {
			return nil, &rpcError{codeInvalidParams, "resources/read needs a uri"}
		}
		for _, r := range s.Resources {
			if r.URI == p.URI {
				return map[string]any{"contents": []map[string]any{{"uri": r.URI, "mimeType": r.MIMEType, "text": r.Text}}}, nil
			}
		}
		return nil, &rpcError{codeInvalidParams, "unknown resource: " + p.URI}
	}
	return nil, &rpcError{codeMethodNotFound, "method not found: " + req.Method}
}

func toolResult(text string, isError bool) map[string]any {
	res := map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
	if isError {
		res["isError"] = true
	}
	return res
}
