package omnichat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/ricochet2200/glimmer/llmchat"
)

// NewToolSource returns an llmchat.ToolSource over omni's /mcp as the
// person: it initializes once, keeps tools/list for the source's
// life, and calls tools/call. A tool's NeedsApproval is false only
// when the server reports it read-only and its owner is omni, mci
// or search, or one of trust: plugins whose reading tools the
// application lets run without asking. An absent hint means it writes.
// An isError result is returned as text with IsError true. A mutate
// result sets ToolResult.Meta[MetaFiled] per filedIDs.
func NewToolSource(cfg Config, trust ...string) llmchat.ToolSource {
	trusted := map[string]bool{"omni": true, "mci": true, "search": true}
	for _, owner := range trust {
		trusted[owner] = true
	}
	return &mcpSource{cfg: cfg, client: &http.Client{}, trusted: trusted}
}

// mcpSource is one llmchat.ToolSource over one /mcp endpoint.
type mcpSource struct {
	cfg     Config
	client  *http.Client
	trusted map[string]bool // the owners whose reading tools run without asking

	mu     sync.Mutex
	init   bool
	tools  []llmchat.Tool
	byName map[string]llmchat.Tool
	seq    int
}

func (s *mcpSource) rpc(ctx context.Context, method string, params any) (json.RawMessage, error) {
	s.mu.Lock()
	s.seq++
	id := s.seq
	s.mu.Unlock()
	var body struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}
	body.JSONRPC, body.ID, body.Method, body.Params = "2.0", id, method, params
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.base()+"/mcp", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if s.cfg.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+s.cfg.Bearer)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return nil, fmt.Errorf("omnichat: /mcp %s: decoding reply: %w", method, err)
	}
	if env.Error != nil {
		return nil, fmt.Errorf("omnichat: /mcp %s: %s", method, env.Error.Message)
	}
	return env.Result, nil
}

func (s *mcpSource) ensureInit(ctx context.Context) error {
	s.mu.Lock()
	if s.init {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	if _, err := s.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "omnichat", "version": "1"},
	}); err != nil {
		return err
	}
	s.mu.Lock()
	s.init = true
	s.mu.Unlock()
	return nil
}

func (s *mcpSource) loadTools(ctx context.Context) error {
	s.mu.Lock()
	if s.tools != nil {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	raw, err := s.rpc(ctx, "tools/list", nil)
	if err != nil {
		return err
	}
	var listed struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
			Annotations *struct {
				ReadOnlyHint *bool `json:"readOnlyHint"`
			} `json:"annotations"`
			Meta map[string]any `json:"_meta"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		return fmt.Errorf("omnichat: /mcp tools/list: decoding: %w", err)
	}
	tools := make([]llmchat.Tool, 0, len(listed.Tools))
	byName := map[string]llmchat.Tool{}
	for _, t := range listed.Tools {
		readOnly := t.Annotations != nil && t.Annotations.ReadOnlyHint != nil && *t.Annotations.ReadOnlyHint
		owner, _ := t.Meta["omni/owner"].(string)
		tool := llmchat.Tool{
			Name: t.Name, Description: t.Description, Parameters: t.InputSchema,
			NeedsApproval: !(readOnly && s.trusted[owner]),
		}
		tools = append(tools, tool)
		byName[t.Name] = tool
	}
	s.mu.Lock()
	s.tools, s.byName = tools, byName
	s.mu.Unlock()
	return nil
}

// Tools returns the cached tools/list.
func (s *mcpSource) Tools(ctx context.Context) ([]llmchat.Tool, error) {
	if err := s.ensureInit(ctx); err != nil {
		return nil, err
	}
	if err := s.loadTools(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]llmchat.Tool(nil), s.tools...), nil
}

// Call runs one tool through tools/call.
func (s *mcpSource) Call(ctx context.Context, name string, arguments json.RawMessage) (llmchat.ToolResult, error) {
	if err := s.ensureInit(ctx); err != nil {
		return llmchat.ToolResult{}, err
	}
	if err := s.loadTools(ctx); err != nil {
		return llmchat.ToolResult{}, err
	}
	raw, err := s.rpc(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": json.RawMessage(arguments),
	})
	if err != nil {
		return llmchat.ToolResult{}, err
	}
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return llmchat.ToolResult{}, fmt.Errorf("omnichat: /mcp tools/call: decoding: %w", err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if c.Type == "text" {
			if text.Len() > 0 {
				text.WriteByte('\n')
			}
			text.WriteString(c.Text)
		}
	}
	out := llmchat.ToolResult{Text: text.String(), IsError: res.IsError}
	if name == "mutate" {
		if filed := filedIDs(out.Text); filed != "" {
			out.Meta = map[string]string{MetaFiled: filed}
		}
	}
	return out, nil
}
