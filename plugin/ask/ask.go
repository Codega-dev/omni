// Package ask puts one question to the operator's language model, through the chat
// plugin's completions handlers and as the person whose request it answers. So the
// models are configured in one place, a person needs the grant they need for a chat,
// and what an answer costs is theirs and within their quota.
//
// The answer is streamed, because it can take longer than one plugin call may.
package ask

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// Chat is the chat plugin of the server a plugin client talks to.
type Chat struct {
	url    string // of the plugin proxy, with a "/" at the end
	http   *http.Client
	bearer func(context.Context) string
	// pause is the wait before the second try.
	pause time.Duration
}

// New is the chat plugin behind the server client talks to.
func New(client *plugin.Client) (*Chat, error) {
	base, _, ok := strings.Cut(client.Endpoint(), "/query")
	if !ok || base == "" {
		return nil, fmt.Errorf("ask: endpoint %q does not end in /query", client.Endpoint())
	}
	return &Chat{url: base + "/plugin/", http: client.HTTPClient(2 * time.Minute), bearer: client.Bearer, pause: 2 * time.Second}, nil
}

// Stop is a failure that every further question would meet as well: no grant, no model,
// a spent quota, a sign-in that has ended, a server that stays away. Work of many
// questions ends there. Its text is for the person.
type Stop struct{ Err error }

func (e *Stop) Error() string { return e.Err.Error() }
func (e *Stop) Unwrap() error { return e.Err }

// Busy is a failure that may be over in a moment. Ask and Send have tried again before
// they answer it; Call has not.
type Busy struct {
	Err error
	// answer is set when only this answer failed, and the next question may well do.
	answer bool
}

func (e *Busy) Error() string { return e.Err.Error() }
func (e *Busy) Unwrap() error { return e.Err }

// maxTries is how often one question is asked while the model is busy.
const maxTries = 4

// Message is one message of a question, as the completions API takes it.
type Message struct {
	Role    string `json:"role"`    // "system" or "user"
	Content any    `json:"content"` // a text, or a list of parts for a question with pictures
}

// Ask answers one prompt; see Send.
func (c *Chat) Ask(ctx context.Context, prompt string) (string, error) {
	return c.Send(ctx, Message{"user", prompt})
}

// Send answers a question of several messages, always whole: an answer that was cut off
// is an error. A model that is busy is asked again.
//
// **Requires:** ctx is under plugin.AsCaller, so the caller pays and not the plugin.
// **On a failure that will not pass:** a *Stop. A refusal in it is a plugin.CodedError:
// CodeNotAllowed for a person who may not use the model or whose quota is spent,
// CodeUnsupported on a server without a model, CodeRateLimited for a model that takes
// no more questions.
// **On anything else:** an error about this question.
func (c *Chat) Send(ctx context.Context, messages ...Message) (string, error) {
	wait := c.pause
	for try := 1; ; try++ {
		out, err := c.ask(ctx, messages)
		var busy *Busy
		if err == nil || !errors.As(err, &busy) {
			return out, err
		}
		if try == maxTries {
			if busy.answer {
				return "", err
			}
			return "", &Stop{busy.Err}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait):
			wait *= 2
		}
	}
}

// chatError is the OpenAI-shaped error of the completions handlers.
type chatError struct {
	Message string `json:"message"`
	Code    string `json:"code"`
}

func (c *Chat) ask(ctx context.Context, messages []Message) (string, error) {
	var begun struct {
		Status int    `json:"status"`
		Stream string `json:"stream_id"`
		Body   struct {
			Error chatError `json:"error"`
		} `json:"body"`
	}
	if err := c.Call(ctx, "chat.openai.completions", map[string]any{"request": map[string]any{
		"model": "default", "stream": true, "messages": messages,
	}}, &begun); err != nil {
		return "", err
	}
	if begun.Stream == "" {
		return "", refusal(begun.Status, begun.Body.Error)
	}
	ended := false
	defer func() {
		if ended {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := c.Call(ctx, "chat.openai.completions.cancel", map[string]any{"stream_id": begun.Stream}, nil); err != nil {
			log.Printf("ask: stop a model's answer: %v", err)
		}
	}()
	var out strings.Builder
	finish := ""
	for after := 0; !ended; {
		var more struct {
			Events []string `json:"events"`
			Next   int      `json:"next"`
			Done   bool     `json:"done"`
		}
		if err := c.Call(ctx, "chat.openai.completions.next", map[string]any{"stream_id": begun.Stream, "after": after}, &more); err != nil {
			return "", err
		}
		for _, event := range more.Events {
			var chunk struct {
				Choices []struct {
					Delta struct {
						Content string `json:"content"`
					} `json:"delta"`
					FinishReason string `json:"finish_reason"`
				} `json:"choices"`
				Error *chatError `json:"error"`
			}
			if json.Unmarshal([]byte(event), &chunk) != nil {
				continue // the end mark, not a chunk
			}
			if chunk.Error != nil {
				return "", &Busy{errors.New("the model stopped: " + chunk.Error.Message), true}
			}
			for _, choice := range chunk.Choices {
				out.WriteString(choice.Delta.Content)
				finish = cmp.Or(choice.FinishReason, finish)
			}
		}
		after, ended = more.Next, more.Done
	}
	switch finish {
	case "stop":
		return out.String(), nil
	case "length":
		return "", errors.New("the text is too long for the model: its answer was cut off")
	case "":
		return "", &Busy{errors.New("the model's answer broke off"), true}
	}
	return "", fmt.Errorf("the model did not answer (%s)", finish)
}

// refusal is what an answer without a stream means.
func refusal(status int, e chatError) error {
	why := cmp.Or(e.Message, fmt.Sprintf("status %d", status))
	switch {
	case status == http.StatusNotFound:
		return &Stop{plugin.Refusef(plugin.CodeUnsupported, "no AI model is set up on this server: %s", why)}
	case e.Code == "quota_exceeded", status == http.StatusForbidden, status == http.StatusUnauthorized:
		return &Stop{plugin.Refusef(plugin.CodeNotAllowed, "%s", why)}
	case status == http.StatusTooManyRequests:
		return &Busy{Err: plugin.Refusef(plugin.CodeRateLimited, "the model is busy: %s", why)}
	case status >= 500:
		return &Busy{Err: errors.New("the model is busy: " + why)}
	}
	return errors.New("the model refused: " + why)
}

// availableWithin is how long Available waits.
const availableWithin = 3 * time.Second

// Available reports whether the caller may ask a model here: false without the chat
// plugin, without a model, or for somebody it does not serve. A server that does not say
// in time counts as one that has it, for asking tells for sure.
//
// **Requires:** ctx is under plugin.AsCaller.
func (c *Chat) Available(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, availableWithin)
	defer cancel()
	var out struct {
		Status int `json:"status"`
		Body   struct {
			Data []json.RawMessage `json:"data"`
		} `json:"body"`
	}
	if err := c.Call(ctx, "chat.openai.models", map[string]any{}, &out); err != nil {
		return ctx.Err() != nil
	}
	return out.Status == http.StatusOK && len(out.Body.Data) > 0
}

// Call calls a handler of the chat plugin once, such as "transcribe" or "chat.models",
// and reads its answer into out unless that is nil.
//
// **Requires:** ctx is under plugin.AsCaller.
// **On error:** a *Stop, a *Busy, or an error about this call.
func (c *Chat) Call(ctx context.Context, handler string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+handler, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.bearer(ctx))
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &Busy{Err: fmt.Errorf("the model could not be reached: %w", err)}
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return &Busy{Err: fmt.Errorf("the model could not be reached: %w", err)}
	}
	switch code := resp.StatusCode; code {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return &Stop{plugin.Refusef(plugin.CodeNotAllowed, "the sign-in this runs under has ended; start it again")}
	case http.StatusForbidden:
		return &Stop{plugin.Refusef(plugin.CodeNotAllowed, "your account may not use the AI models of this server (it needs the chat_user role)")}
	default:
		return &Busy{Err: fmt.Errorf("the model could not be reached: server %d: %.200s", code, payload)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(payload, out); err != nil {
		return fmt.Errorf("the model's answer could not be read: %w", err)
	}
	return nil
}
