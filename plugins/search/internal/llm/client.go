// Package llm provides a thin OpenAI-compatible chat-completions client used
// by the search plugin to summarise retrieved chunks. Swapping between Claude,
// Ollama, or any other provider is an ini-file change — only the endpoint,
// model, and API key differ.
//
// **invariant:** none — see individual exported symbols.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

// Config holds the LLM endpoint configuration.
type Config struct {
	// Endpoint is the base URL of an OpenAI-compatible API, e.g.
	// "https://api.anthropic.com/v1" or "http://localhost:11434/v1".
	Endpoint string
	// Model is the model identifier, e.g. "claude-haiku-4-5-20251001".
	Model string
	// APIKey is the Bearer token. May be empty for local endpoints.
	APIKey string
	// InputPricePerMillion is the cost in USD per million prompt tokens.
	// Set to 0 for local/Ollama models or when cost tracking is disabled.
	InputPricePerMillion float64
	// OutputPricePerMillion is the cost in USD per million completion tokens.
	OutputPricePerMillion float64
}

// SummarizeResult is returned by Summarize and carries both the generated
// text and the cost of the API call so the caller can report it for quota.
type SummarizeResult struct {
	Summary      string
	InputTokens  int
	OutputTokens int
	// CostCents is the estimated cost of this call in USD cents (100 = $1.00).
	// Zero when pricing is not configured or when the API returned no usage.
	CostCents int64
}

// Client sends chat completions requests.
//
// **invariant:** http is non-nil after construction via New.
type Client struct {
	cfg  Config
	http *http.Client
}

// New returns a Client for the given config.
func New(cfg Config) *Client {
	return &Client{
		cfg:  cfg,
		http: &http.Client{Timeout: 60 * time.Second},
	}
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type completionRequest struct {
	Model     string    `json:"model"`
	Messages  []message `json:"messages"`
	MaxTokens int       `json:"max_tokens,omitempty"`
}

type completionResponse struct {
	Choices []struct {
		Message message `json:"message"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage,omitempty"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Summarize sends a RAG summarisation prompt to the LLM and returns the
// result including the assistant's reply and the cost of the call.
// The system prompt primes the model to cite sources; chunks is the
// retrieved context; query is the user's original question.
func (c *Client) Summarize(ctx context.Context, query string, chunks []string) (SummarizeResult, error) {
	var ctx2 strings.Builder
	for i, chunk := range chunks {
		fmt.Fprintf(&ctx2, "[%d] %s\n\n", i+1, chunk)
	}
	r, err := c.Ask(ctx, "You are a helpful assistant. Answer the user's question concisely "+
		"using only the provided source excerpts. "+
		"Do not fabricate information not present in the excerpts.",
		fmt.Sprintf("Sources:\n%s\nQuestion: %s", ctx2.String(), query), 512)
	return SummarizeResult{Summary: r.Text, InputTokens: r.InputTokens, OutputTokens: r.OutputTokens, CostCents: r.CostCents}, err
}

// Reply is a model's answer to Ask and what it cost.
type Reply struct {
	Text         string
	InputTokens  int
	OutputTokens int
	// CostCents is as in SummarizeResult.
	CostCents int64
}

// Configured reports whether there is an endpoint to ask.
func (c *Client) Configured() bool { return c.cfg.Endpoint != "" }

// Ask sends one system and one user message and returns the reply, at most maxTokens
// long.
func (c *Client) Ask(ctx context.Context, system, user string, maxTokens int) (Reply, error) {
	if c.cfg.Endpoint == "" {
		return Reply{}, fmt.Errorf("llm: no endpoint configured")
	}
	msgs := []message{{Role: "system", Content: system}, {Role: "user", Content: user}}

	body, err := json.Marshal(completionRequest{
		Model:     c.cfg.Model,
		Messages:  msgs,
		MaxTokens: maxTokens,
	})
	if err != nil {
		return Reply{}, fmt.Errorf("llm: marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(c.cfg.Endpoint, "/")+"/chat/completions",
		bytes.NewReader(body))
	if err != nil {
		return Reply{}, fmt.Errorf("llm: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return Reply{}, fmt.Errorf("llm: request: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return Reply{}, fmt.Errorf("llm: read response: %w", err)
	}

	var cr completionResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return Reply{}, fmt.Errorf("llm: decode response: %w", err)
	}
	if cr.Error != nil {
		return Reply{}, fmt.Errorf("llm: %s", cr.Error.Message)
	}
	if len(cr.Choices) == 0 {
		return Reply{}, fmt.Errorf("llm: empty choices in response")
	}

	res := Reply{
		Text: cr.Choices[0].Message.Content,
	}
	if cr.Usage != nil {
		res.InputTokens = cr.Usage.PromptTokens
		res.OutputTokens = cr.Usage.CompletionTokens
		if c.cfg.InputPricePerMillion > 0 || c.cfg.OutputPricePerMillion > 0 {
			costUSD := (float64(res.InputTokens)/1_000_000)*c.cfg.InputPricePerMillion +
				(float64(res.OutputTokens)/1_000_000)*c.cfg.OutputPricePerMillion
			res.CostCents = int64(math.Round(costUSD * 100))
		}
	}
	return res, nil
}
