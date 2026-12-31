// Package provider is the model backend behind the chat plugin: one
// streaming call over an OpenAI-style chat-completions wire shape, with the
// endpoint, model and key in configuration. OpenCode Go's API is the
// default; OpenRouter and Gemini's compatible endpoint are config swaps.
//
// **invariant:** the plugin never imports this package's internals —
// handlers program to the Provider interface, and tests fake it.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Message is one transcript row in the OpenAI shape. Assistant rows carry
// their ToolCalls; tool rows carry the ToolCallID they answer.
type Message struct {
	Role    string
	Content string
	// Images are the image attachments sent with the message; user messages only.
	Images     []Image
	ToolCalls  []ToolCall
	ToolCallID string
}

// Image is one image attached to a user message.
type Image struct {
	MIME string
	Data []byte
}

// ToolCall is one assistant-requested function call.
type ToolCall struct {
	ID       string
	Type     string // "function"
	Function FunctionCall
}

// FunctionCall is the called function and its JSON arguments.
type FunctionCall struct {
	Name      string
	Arguments string
}

// Tool is one callable function offered to the model.
type Tool struct {
	Type     string // "function"
	Function ToolFunction
}

// ToolFunction describes one callable function.
type ToolFunction struct {
	Name        string
	Description string
	Parameters  any
}

// Result is the completed turn: the final text, reasoning, tool calls,
// token counts and finish reason.
//
// **invariant:** InputTokens is the whole prompt count, cached part
// included; CachedInputTokens is the part of it the provider served from
// its cache, zero when the usage block carries no detail.
type Result struct {
	Content           string
	Reasoning         string
	ToolCalls         []ToolCall
	InputTokens       int
	CachedInputTokens int
	OutputTokens      int
	FinishReason      string
}

// Provider streams one model turn.
type Provider interface {
	// Chat streams a turn for model over messages with tools. sessionID
	// rides the configured session header. onUpdate fires with the
	// accumulated text and reasoning so far; it may be nil.
	Chat(ctx context.Context, model string, messages []Message, tools []Tool, sessionID string, onUpdate func(text, reasoning string)) (Result, error)
}

// Config is the wire configuration: where to post, what to send.
type Config struct {
	// Endpoint is the base URL of an OpenAI-compatible API; the path
	// gains /chat/completions.
	Endpoint string
	// APIKey is the bearer token; empty sends no Authorization header.
	APIKey string
	// UserAgent rides the User-Agent header; empty sends none.
	UserAgent string
	// SessionHeader names the header carrying the session id; empty
	// sends none.
	SessionHeader string
	// ReasoningEffort is sent as the request's reasoning_effort field;
	// empty or "default" sends none.
	ReasoningEffort string
}

// openai is the Provider implementation over the chat-completions wire.
type openai struct {
	cfg  Config
	http *http.Client
}

// New returns a Provider for the given config.
func New(cfg Config) Provider {
	return &openai{cfg: cfg, http: &http.Client{}}
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type wireToolCall struct {
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function wireFunctionCall `json:"function"`
}

type wireFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireTool struct {
	Type     string           `json:"type"`
	Function wireToolFunction `json:"function"`
}

type wireToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type wireRequest struct {
	Model         string          `json:"model"`
	Messages      []wireMessage   `json:"messages"`
	Tools         []wireTool      `json:"tools,omitempty"`
	Stream        bool            `json:"stream"`
	StreamOptions map[string]bool `json:"stream_options,omitempty"`
	// ReasoningEffort is omitted for the "default" setting.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

type wireChunk struct {
	Choices []struct {
		Delta struct {
			Role             string  `json:"role"`
			Content          *string `json:"content"`
			ReasoningContent *string `json:"reasoning_content"`
			Reasoning        *string `json:"reasoning"`
			ToolCalls        []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Chat implements Provider.
func (o *openai) Chat(ctx context.Context, model string, messages []Message, tools []Tool, sessionID string, onUpdate func(text, reasoning string)) (Result, error) {
	if strings.TrimSpace(model) == "" {
		return Result{}, fmt.Errorf("chat: no model for this turn")
	}
	endpoint := strings.TrimRight(strings.TrimSpace(o.cfg.Endpoint), "/")
	if endpoint == "" {
		return Result{}, fmt.Errorf("chat: no model endpoint configured")
	}

	effort := SentReasoningEffort(o.cfg.ReasoningEffort)
	reqBody, err := json.Marshal(wireRequest{
		Model:           model,
		Messages:        wireMessages(messages),
		Tools:           wireTools(tools),
		Stream:          true,
		StreamOptions:   map[string]bool{"include_usage": true},
		ReasoningEffort: effort,
	})
	if err != nil {
		return Result{}, fmt.Errorf("chat: marshal request: %w", err)
	}

	resp, err := Send(ctx, o.http, o.cfg, reqBody, sessionID)
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()

	return readStream(resp.Body, onUpdate)
}

// Send posts body, a completion request, to the server of cfg and returns the answer that
// begins to stream; the caller closes it. A server that is busy is asked again a few times,
// as retryWait says. The error of any other refusal, or of the last attempt, carries the
// status and the start of what the server said.
func Send(ctx context.Context, client *http.Client, cfg Config, body []byte, sessionID string) (*http.Response, error) {
	address := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/") + "/chat/completions"
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("chat: build request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if cfg.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		}
		if cfg.UserAgent != "" {
			req.Header.Set("User-Agent", cfg.UserAgent)
		}
		if cfg.SessionHeader != "" && sessionID != "" {
			req.Header.Set(cfg.SessionHeader, sessionID)
		}

		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("chat: model request: %w", err)
		}
		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			return resp, nil
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		resp.Body.Close()
		refused := fmt.Errorf("chat: model endpoint %s: %s", resp.Status, strings.TrimSpace(string(raw)))
		if !busy(resp.StatusCode) {
			return nil, refused
		}
		wait, again := retryWait(attempt, resp.Header.Get("Retry-After"), time.Now())
		if end, ends := ctx.Deadline(); !again || ends && time.Until(end) <= wait {
			return nil, refused
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, fmt.Errorf("chat: model request: %w", err)
		}
	}
}

// wireMessages renders messages in the OpenAI shape. Content is never
// null on the wire; tool calls ride only on assistant rows, and the
// tool-call id only on tool rows.
func wireMessages(messages []Message) []wireMessage {
	out := make([]wireMessage, 0, len(messages))
	for _, m := range messages {
		var content any = m.Content
		if len(m.Images) > 0 {
			parts := []any{}
			if m.Content != "" {
				parts = append(parts, map[string]any{"type": "text", "text": m.Content})
			}
			for _, img := range m.Images {
				parts = append(parts, map[string]any{
					"type": "image_url",
					"image_url": map[string]any{
						"url": "data:" + img.MIME + ";base64," + base64.StdEncoding.EncodeToString(img.Data),
					},
				})
			}
			content = parts
		}
		wm := wireMessage{Role: m.Role, Content: content}
		for _, tc := range m.ToolCalls {
			typ := tc.Type
			if typ == "" {
				typ = "function"
			}
			wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
				ID:   tc.ID,
				Type: typ,
				Function: wireFunctionCall{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				},
			})
		}
		if m.Role == "tool" {
			wm.ToolCallID = m.ToolCallID
		}
		out = append(out, wm)
	}
	return out
}

// SentReasoningEffort is the reasoning_effort a seat's setting puts on the
// wire: "" (the field is omitted) for empty or "default", else the value.
//
// **invariant:** Chat sends exactly this value, so a caller recording what
// a turn sent records what the model was given.
func SentReasoningEffort(setting string) string {
	effort := strings.TrimSpace(setting)
	if effort == "default" {
		return ""
	}
	return effort
}

// WireToolsJSON is the JSON encoding of tools as Chat puts them on the
// wire, in the order given: the request's tools array, or [] when the
// request carries none (Chat then omits the field).
//
// **invariant:** Chat encodes its tools through wireTools, the same
// function, so these bytes are the array the model was sent.
func WireToolsJSON(tools []Tool) (json.RawMessage, error) {
	raw, err := json.Marshal(wireTools(tools))
	if err != nil {
		return nil, fmt.Errorf("chat: marshal tools: %w", err)
	}
	return raw, nil
}

func wireTools(tools []Tool) []wireTool {
	out := make([]wireTool, 0, len(tools))
	for _, t := range tools {
		typ := t.Type
		if typ == "" {
			typ = "function"
		}
		out = append(out, wireTool{
			Type: typ,
			Function: wireToolFunction{
				Name:        t.Function.Name,
				Description: t.Function.Description,
				Parameters:  t.Function.Parameters,
			},
		})
	}
	return out
}

// readStream consumes a server-sent-events chat-completions stream,
// assembling text, reasoning and tool-call deltas. onUpdate fires with
// the accumulated text and reasoning after every event.
func readStream(body io.Reader, onUpdate func(text, reasoning string)) (Result, error) {
	var res Result
	toolByIndex := map[int]*ToolCall{}
	var toolOrder []int

	emit := func() {
		if onUpdate != nil {
			onUpdate(res.Content, res.Reasoning)
		}
	}

	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var data strings.Builder
	flush := func() error {
		raw := strings.TrimSpace(data.String())
		data.Reset()
		if raw == "" {
			return nil
		}
		if raw == "[DONE]" {
			return nil
		}
		var chunk wireChunk
		if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
			return fmt.Errorf("chat: decode stream event: %w", err)
		}
		if chunk.Error != nil {
			return fmt.Errorf("chat: %s", chunk.Error.Message)
		}
		if chunk.Usage != nil {
			res.InputTokens = chunk.Usage.PromptTokens
			res.OutputTokens = chunk.Usage.CompletionTokens
			res.CachedInputTokens = 0
			if d := chunk.Usage.PromptTokensDetails; d != nil {
				res.CachedInputTokens = d.CachedTokens
			}
		}
		for _, choice := range chunk.Choices {
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				res.FinishReason = *choice.FinishReason
			}
			d := choice.Delta
			if d.Content != nil {
				res.Content += *d.Content
			}
			switch {
			case d.ReasoningContent != nil:
				res.Reasoning += *d.ReasoningContent
			case d.Reasoning != nil:
				res.Reasoning += *d.Reasoning
			}
			for i, tc := range d.ToolCalls {
				idx := i
				if tc.Index != nil {
					idx = *tc.Index
				}
				call, ok := toolByIndex[idx]
				if !ok {
					call = &ToolCall{}
					toolByIndex[idx] = call
					toolOrder = append(toolOrder, idx)
				}
				if tc.ID != "" {
					call.ID = tc.ID
				}
				if tc.Type != "" {
					call.Type = tc.Type
				}
				if tc.Function.Name != "" {
					call.Function.Name = tc.Function.Name
				}
				call.Function.Arguments += tc.Function.Arguments
			}
		}
		emit()
		return nil
	}

	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if err := flush(); err != nil {
				return Result{}, err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "[DONE]" {
				data.Reset()
				break
			}
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(payload)
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // heartbeat comment
		}
	}
	if err := sc.Err(); err != nil {
		return Result{}, fmt.Errorf("chat: read stream: %w", err)
	}
	if err := flush(); err != nil {
		return Result{}, err
	}

	for _, idx := range toolOrder {
		call := *toolByIndex[idx]
		if call.Type == "" {
			call.Type = "function"
		}
		res.ToolCalls = append(res.ToolCalls, call)
	}
	return res, nil
}
