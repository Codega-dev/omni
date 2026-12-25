package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-chat/internal/provider"
	"example.com/omni/plugin"
)

var errNoTicketStore = fmt.Errorf("chat: ticket path is not configured")

// Saving a conversation: when chat.openai.completions names a conversation
// (a Conversations ticket id), the request's messages are reconciled with
// the ticket's saved thread and the reply is saved exactly as runTicketTurn
// saves a ticket-path reply. The OpenAI wire stays the client's; only the
// rows are new.

// ---- request message parsing -------------------------------------------------

type convContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

type convToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type convMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []convToolCall  `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
	text       string
	parts      []convContentPart
	hasParts   bool
}

// parseConvMessages decodes the request's messages array, dropping system
// messages. Content may be a string or an array of text/image_url parts.
func parseConvMessages(raw json.RawMessage) ([]convMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var rawMsgs []json.RawMessage
	if err := json.Unmarshal(raw, &rawMsgs); err != nil {
		return nil, err
	}
	var out []convMessage
	for _, r := range rawMsgs {
		var m convMessage
		if err := json.Unmarshal(r, &m); err != nil {
			return nil, err
		}
		if m.Role == "system" {
			continue
		}
		if len(m.Content) > 0 && string(m.Content) != "null" {
			var s string
			if err := json.Unmarshal(m.Content, &s); err == nil {
				m.text = s
			} else {
				var parts []convContentPart
				if err := json.Unmarshal(m.Content, &parts); err == nil {
					m.parts, m.hasParts = parts, true
					var texts []string
					for _, p := range parts {
						if p.Type == "text" {
							texts = append(texts, p.Text)
						}
					}
					m.text = strings.Join(texts, "")
				}
			}
		}
		out = append(out, m)
	}
	return out, nil
}

func (m convMessage) omniFileIDs() []string {
	var ids []string
	for _, p := range m.parts {
		if p.Type == "image_url" && p.ImageURL != nil {
			if id, ok := strings.CutPrefix(p.ImageURL.URL, "omni-file:"); ok {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// ---- vision ------------------------------------------------------------------

// entryTakesImages reports whether a model entry's modalities say the model
// takes images: modalities.input or architecture.input_modalities containing
// "image".
func entryTakesImages(e *modelEntryRaw) bool {
	if e == nil {
		return false
	}
	var parsed struct {
		Modalities struct {
			Input []string `json:"input"`
		} `json:"modalities"`
		Architecture struct {
			InputModalities []string `json:"input_modalities"`
		} `json:"architecture"`
	}
	if err := json.Unmarshal(e.raw, &parsed); err != nil {
		return false
	}
	for _, m := range parsed.Modalities.Input {
		if m == "image" {
			return true
		}
	}
	for _, m := range parsed.Architecture.InputModalities {
		if m == "image" {
			return true
		}
	}
	return false
}

// takesImagesFor reports whether model takes images: the routed entry's
// modalities when the entry reports one, else CHAT_VISION_MODELS.
func (s *server) takesImagesFor(routed routedSeat, model string) bool {
	if routed.entry != nil {
		var probe struct {
			Modalities   json.RawMessage `json:"modalities"`
			Architecture json.RawMessage `json:"architecture"`
		}
		if err := json.Unmarshal(routed.entry.raw, &probe); err == nil &&
			(len(probe.Modalities) > 0 || len(probe.Architecture) > 0) {
			return entryTakesImages(routed.entry)
		}
	}
	return s.cfg.TakesImages(model)
}

// ---- matching ----------------------------------------------------------------

// savedRoles returns the saved thread's roles in thread order, skipping
// streaming rows and rows that do not count: error rows, stopped rows
// with empty text, and thinking and system rows, which omnichat.Load
// never replays into Messages. A stopped row with text counts as an
// assistant row.
func savedRoles(thread []ThreadItem) []string {
	var roles []string
	for _, item := range thread {
		if item.Status == "streaming" || item.Status == "error" {
			continue
		}
		if item.Status == "stopped" && strings.TrimSpace(item.Body) == "" {
			continue
		}
		role := item.Role
		if role == "" {
			role = "user"
		}
		if role == "thinking" || role == "system" {
			continue
		}
		roles = append(roles, role)
	}
	return roles
}

// matchConversation checks the request's messages against the saved roles.
// It returns the request messages after the matched part, or ok=false when
// the saved roles are not a prefix of the request roles.
func matchConversation(msgs []convMessage, thread []ThreadItem) (newMsgs []convMessage, ok bool) {
	saved := savedRoles(thread)
	for i, role := range saved {
		if i >= len(msgs) || msgs[i].Role != role {
			return nil, false
		}
	}
	return msgs[len(saved):], true
}

// ---- image resolution --------------------------------------------------------

// resolveOmniFileForProvider fetches a user message's omni-file: parts as
// the caller and returns the images plus one-line notes for the rest.
func (s *server) resolveOmniFileForProvider(callCtx context.Context, userID, model string, takesImages bool, m *convMessage) ([]provider.Image, string) {
	if !m.hasParts {
		return nil, ""
	}
	var images []provider.Image
	var notes []string
	count := 0
	for _, p := range m.parts {
		if p.Type != "image_url" || p.ImageURL == nil {
			continue
		}
		id, isOmni := strings.CutPrefix(p.ImageURL.URL, "omni-file:")
		if !isOmni {
			continue
		}
		if !takesImages {
			notes = append(notes, fmt.Sprintf("[image %s not sent: model %s does not take images]", id, model))
			continue
		}
		if count >= 8 {
			notes = append(notes, fmt.Sprintf("[image %s not sent: more than 8 images]", id))
			continue
		}
		count++
		if s.images == nil {
			log.Printf("chat: openai image %s: no image source", id)
			notes = append(notes, fmt.Sprintf("[image %s could not be read]", id))
			continue
		}
		data, err := s.images.Fetch(callCtx, userID, id)
		if err != nil {
			log.Printf("chat: openai image %s: %v", id, err)
			notes = append(notes, fmt.Sprintf("[image %s could not be read]", id))
			continue
		}
		images = append(images, provider.Image{MIME: http.DetectContentType(data), Data: data})
	}
	return images, strings.Join(notes, "\n")
}

// resolveOmniFileInFields rewrites omni-file: image_url parts in the
// request's messages to data: URIs for requests without a conversation,
// without saving anything. Unresolvable parts become a note text part.
func (s *server) resolveOmniFileInFields(ctx context.Context, fields map[string]json.RawMessage, userID string, routed routedSeat, model string) {
	raw, ok := fields["messages"]
	if !ok {
		return
	}
	msgs, err := parseConvMessages(raw)
	if err != nil || len(msgs) == 0 {
		return
	}
	callCtx, err := plugin.AsCaller(ctx)
	if err != nil {
		return
	}
	takesImages := s.takesImagesFor(routed, model)
	// Rebuild the messages array, preserving each raw message except
	// user messages with parts, which get rebuilt.
	var rawMsgs []json.RawMessage
	if err := json.Unmarshal(raw, &rawMsgs); err != nil {
		return
	}
	for i, rm := range rawMsgs {
		var probe struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(rm, &probe); err != nil || probe.Role != "user" {
			continue
		}
		var parts []convContentPart
		if err := json.Unmarshal(probe.Content, &parts); err != nil {
			continue
		}
		changed := false
		count := 0
		for j := range parts {
			p := &parts[j]
			if p.Type != "image_url" || p.ImageURL == nil {
				continue
			}
			id, isOmni := strings.CutPrefix(p.ImageURL.URL, "omni-file:")
			if !isOmni {
				continue
			}
			changed = true
			var note string
			switch {
			case !takesImages:
				note = fmt.Sprintf("[image %s not sent: model %s does not take images]", id, model)
			case count >= 8:
				note = fmt.Sprintf("[image %s not sent: more than 8 images]", id)
			default:
				count++
				if s.images == nil {
					note = fmt.Sprintf("[image %s could not be read]", id)
				} else if data, ferr := s.images.Fetch(callCtx, userID, id); ferr != nil {
					log.Printf("chat: openai image %s: %v", id, ferr)
					note = fmt.Sprintf("[image %s could not be read]", id)
				} else {
					p.ImageURL.URL = "data:" + http.DetectContentType(data) + ";base64," + base64.StdEncoding.EncodeToString(data)
				}
			}
			if note != "" {
				parts[j] = convContentPart{Type: "text", Text: note}
			}
		}
		if !changed {
			continue
		}
		// Rebuild this message object with the new content array.
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(rm, &obj); err != nil {
			continue
		}
		b, _ := json.Marshal(parts)
		obj["content"] = b
		nb, _ := json.Marshal(obj)
		rawMsgs[i] = nb
	}
	nb, _ := json.Marshal(rawMsgs)
	fields["messages"] = nb
}

// ---- saving new messages -----------------------------------------------------

func convToolName(msgs []convMessage, callID string) string {
	for _, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		for _, tc := range m.ToolCalls {
			if tc.ID == callID {
				return tc.Function.Name
			}
		}
	}
	return ""
}

// writeNewConvMessages saves the new messages in order. User messages are
// the caller's comments with attachments for omni-file: parts; tool
// messages are tool-result comments with turn rows (outcome ok).
func (s *server) writeNewConvMessages(callCtx, ctx context.Context, ticketID, groupID, userID string, full, newMsgs []convMessage, nextTurn int) (int, error) {
	for _, m := range newMsgs {
		switch m.Role {
		case "user":
			commentID, err := s.tickets.InsertPersonComment(callCtx, ticketID, groupID, userID, m.text)
			if err != nil {
				return nextTurn, err
			}
			for _, id := range m.omniFileIDs() {
				if err := s.tickets.InsertTicketAttachment(callCtx, ticketID, groupID, commentID, id, "screenshot"); err != nil {
					return nextTurn, err
				}
			}
			if _, err := s.tickets.InsertTurn(ctx, NewTurn{
				CommentID: commentID, TicketID: ticketID, GroupID: groupID,
				Turn: nextTurn, Role: "user", Status: "done",
			}); err != nil {
				return nextTurn, err
			}
			nextTurn++
		case "tool":
			out := cutToolOutput(m.text)
			commentID, err := s.tickets.InsertPersonComment(callCtx, ticketID, groupID, userID, out)
			if err != nil {
				return nextTurn, err
			}
			if _, err := s.tickets.InsertTurn(ctx, NewTurn{
				CommentID: commentID, TicketID: ticketID, GroupID: groupID,
				Turn: nextTurn, Role: "tool", Status: "done",
				ToolCallID: m.ToolCallID, ToolName: convToolName(full, m.ToolCallID),
				ToolOutput: out, ToolOutcome: "ok",
			}); err != nil {
				return nextTurn, err
			}
			nextTurn++
		}
	}
	return nextTurn, nil
}

// convProviderMessages builds the provider request from the request's
// messages, resolving omni-file: images (notes appended to the text).
func (s *server) convProviderMessages(callCtx context.Context, userID, model string, takesImages bool, msgs []convMessage) []provider.Message {
	var out []provider.Message
	for i := range msgs {
		m := &msgs[i]
		pm := provider.Message{Role: m.Role, Content: m.text, ToolCallID: m.ToolCallID}
		for _, tc := range m.ToolCalls {
			pm.ToolCalls = append(pm.ToolCalls, provider.ToolCall{
				ID: tc.ID, Type: tc.Type,
				Function: provider.FunctionCall{Name: tc.Function.Name, Arguments: tc.Function.Arguments},
			})
		}
		if m.Role == "user" {
			images, note := s.resolveOmniFileForProvider(callCtx, userID, model, takesImages, m)
			pm.Images = images
			if note != "" {
				if pm.Content != "" {
					pm.Content += "\n"
				}
				pm.Content += note
			}
		}
		out = append(out, pm)
	}
	return out
}

func parseConvTools(raw json.RawMessage) []provider.Tool {
	if len(raw) == 0 {
		return nil
	}
	var rawTools []struct {
		Type     string `json:"type"`
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &rawTools); err != nil {
		return nil
	}
	var out []provider.Tool
	for _, rt := range rawTools {
		var params any
		if len(rt.Function.Parameters) > 0 {
			_ = json.Unmarshal(rt.Function.Parameters, &params)
		}
		out = append(out, provider.Tool{
			Type: rt.Type,
			Function: provider.ToolFunction{
				Name: rt.Function.Name, Description: rt.Function.Description, Parameters: params,
			},
		})
	}
	return out
}

// ---- saved turn provider -----------------------------------------------------

type convWireMessage struct {
	Role       string             `json:"role"`
	Content    any                `json:"content"`
	ToolCalls  []convWireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string             `json:"tool_call_id,omitempty"`
}

type convWireToolCall struct {
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type convWireRequest struct {
	Model           string            `json:"model"`
	Messages        []convWireMessage `json:"messages"`
	Tools           []provider.Tool   `json:"tools,omitempty"`
	Stream          bool              `json:"stream"`
	StreamOptions   map[string]bool   `json:"stream_options,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
}

func convWireMessages(messages []provider.Message) []convWireMessage {
	out := make([]convWireMessage, 0, len(messages))
	for _, m := range messages {
		var content any = m.Content
		if len(m.Images) > 0 {
			parts := []any{}
			if m.Content != "" {
				parts = append(parts, map[string]any{"type": "text", "text": m.Content})
			}
			for _, img := range m.Images {
				parts = append(parts, map[string]any{
					"type":      "image_url",
					"image_url": map[string]any{"url": "data:" + img.MIME + ";base64," + base64.StdEncoding.EncodeToString(img.Data)},
				})
			}
			content = parts
		}
		wm := convWireMessage{Role: m.Role, Content: content}
		for _, tc := range m.ToolCalls {
			typ := tc.Type
			if typ == "" {
				typ = "function"
			}
			var call convWireToolCall
			call.ID, call.Type = tc.ID, typ
			call.Function.Name, call.Function.Arguments = tc.Function.Name, tc.Function.Arguments
			wm.ToolCalls = append(wm.ToolCalls, call)
		}
		if m.Role == "tool" {
			wm.ToolCallID = m.ToolCallID
		}
		out = append(out, wm)
	}
	return out
}

// convProvider issues the upstream call for a saved turn and streams it
// through readConvStream, teeing raw data payloads to the openAIStream when
// the request was streamed. The call's context is the turn's, never the
// stream's cancellable one, so cancel and the idle rule end only the
// client-facing stream.
type convProvider struct {
	endpoint        string
	apiKey          string
	userAgent       string
	header          string
	reasoningEffort string
	http            *http.Client
	stream          *openAIStream // nil for a non-streamed request
	done            chan provider.Result
	doneErr         error
}

func (p *convProvider) Chat(ctx context.Context, model string, messages []provider.Message, tools []provider.Tool, sessionID string, onUpdate func(text, reasoning string)) (provider.Result, error) {
	// fail reports err to a waiting non-streamed handler without blocking,
	// so it always returns even when Chat fails before the stream read.
	fail := func(err error) (provider.Result, error) {
		if p.done != nil {
			p.doneErr = err
			select {
			case p.done <- provider.Result{}:
			default:
			}
		}
		return provider.Result{}, err
	}
	reqBody, err := json.Marshal(convWireRequest{
		Model:           model,
		Messages:        convWireMessages(messages),
		Tools:           tools,
		Stream:          true,
		StreamOptions:   map[string]bool{"include_usage": true},
		ReasoningEffort: provider.SentReasoningEffort(p.reasoningEffort),
	})
	if err != nil {
		return fail(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.endpoint, "/")+"/chat/completions", bytes.NewReader(reqBody))
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	if p.userAgent != "" {
		req.Header.Set("User-Agent", p.userAgent)
	}
	if p.header != "" && sessionID != "" {
		req.Header.Set(p.header, sessionID)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fail(fmt.Errorf("chat: model endpoint %s: %s", resp.Status, strings.TrimSpace(string(raw))))
	}
	res, err := readConvStream(resp.Body, p.stream, onUpdate)
	if p.done != nil {
		p.doneErr = err
		select {
		case p.done <- res:
		default:
		}
	}
	return res, err
}

func readConvStream(body io.Reader, st *openAIStream, onUpdate func(text, reasoning string)) (provider.Result, error) {
	var res provider.Result
	toolByIndex := map[int]*provider.ToolCall{}
	var toolOrder []int
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		if st != nil {
			st.append(payload)
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          *string `json:"content"`
					Reasoning        *string `json:"reasoning"`
					ReasoningContent *string `json:"reasoning_content"`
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
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if chunk.Error != nil {
			return provider.Result{}, fmt.Errorf("chat: %s", chunk.Error.Message)
		}
		if chunk.Usage != nil {
			res.InputTokens = chunk.Usage.PromptTokens
			res.OutputTokens = chunk.Usage.CompletionTokens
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
					call = &provider.ToolCall{}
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
		if onUpdate != nil {
			onUpdate(res.Content, res.Reasoning)
		}
	}
	if err := sc.Err(); err != nil {
		return provider.Result{}, fmt.Errorf("chat: read stream: %w", err)
	}
	for _, idx := range toolOrder {
		call := *toolByIndex[idx]
		if call.Type == "" {
			call.Type = "function"
		}
		res.ToolCalls = append(res.ToolCalls, call)
	}
	if st != nil {
		st.finish()
	}
	return res, nil
}

// ---- the saved completions handler -------------------------------------------

// openAICompletionsSaved handles chat.openai.completions when conversation
// names a Conversations ticket. fields holds the client's request object
// (already alias- and effort-adjusted by the caller).
func (s *server) openAICompletionsSaved(ctx context.Context, fields map[string]json.RawMessage, routed routedSeat, upstreamModel string, stream bool) ([]byte, error) {
	if s.tickets == nil {
		// No ticket store: the conversation value is only a session header.
		return nil, errNoTicketStore
	}
	userID, _, err := caller(ctx)
	if err != nil {
		return openAIError(401, err.Error(), "authentication_error", "unauthenticated"), nil
	}
	callCtx, err := plugin.AsCaller(ctx)
	if err != nil {
		return openAIError(401, "chat: the ticket path answers only a request with a caller token", "authentication_error", "unauthenticated"), nil
	}
	ticketID := ""
	// The conversation id arrives via the completionsRequest, stashed in
	// fields by openAICompletions under a private key.
	if raw, ok := fields["__conversation"]; ok {
		_ = json.Unmarshal(raw, &ticketID)
	}
	ticket, err := s.tickets.ReadTicket(callCtx, ticketID)
	if err != nil {
		return openAIError(502, err.Error(), "server_error", "upstream_error"), nil
	}
	if ticket == nil || ticket.Kind != ticketKindConversations {
		return openAIError(404, "conversation not found", "invalid_request_error", "conversation_not_found"), nil
	}
	stateName, err := s.tickets.TicketStateName(ctx, ticket.StateID)
	if err != nil {
		return openAIError(502, err.Error(), "server_error", "upstream_error"), nil
	}
	hasStreaming, maxTurn, err := s.tickets.TurnState(ctx, ticketID)
	if err != nil {
		return openAIError(502, err.Error(), "server_error", "upstream_error"), nil
	}
	if stateName == ticketStateRunning || hasStreaming {
		return openAIError(409, "conversation is busy", "invalid_request_error", "conversation_busy"), nil
	}
	msgs, err := parseConvMessages(fields["messages"])
	if err != nil {
		return openAIError(400, "messages must be an array", "invalid_request_error", "invalid_request"), nil
	}
	thread, err := s.tickets.ListThread(ctx, ticketID)
	if err != nil {
		return openAIError(502, err.Error(), "server_error", "upstream_error"), nil
	}
	newMsgs, ok := matchConversation(msgs, thread)
	if !ok {
		return openAIError(409, "conversation does not match the saved thread", "invalid_request_error", "conversation_mismatch"), nil
	}
	for _, m := range newMsgs {
		if m.Role == "assistant" {
			return openAIError(409, "a new assistant message is not saved", "invalid_request_error", "conversation_mismatch"), nil
		}
	}
	nextTurn := maxTurn + 1
	if len(newMsgs) > 0 {
		if nextTurn, err = s.writeNewConvMessages(callCtx, ctx, ticketID, ticket.GroupID, userID, msgs, newMsgs, nextTurn); err != nil {
			return openAIError(502, err.Error(), "server_error", "upstream_error"), nil
		}
	}
	// The reply comment and its streaming turn row, as the ticket path
	// creates them.
	pluginUserID, err := s.tickets.PluginUserID(ctx)
	if err != nil {
		return openAIError(502, err.Error(), "server_error", "upstream_error"), nil
	}
	replyID, err := s.tickets.InsertPersonComment(ctx, ticketID, ticket.GroupID, pluginUserID, "")
	if err != nil {
		return openAIError(502, err.Error(), "server_error", "upstream_error"), nil
	}
	tools := parseConvTools(fields["tools"])
	tier := ""
	if routed.strong {
		tier = tierStrong
	}
	seat := turnSeat{model: upstreamModel, seat: routed.seat, tier: tier}
	requestID := s.turnRequestID(ctx, userID, "", tools, seat)
	replyTurnID, err := s.tickets.InsertTurn(ctx, NewTurn{
		CommentID: replyID, TicketID: ticketID, GroupID: ticket.GroupID,
		Turn: nextTurn, Role: "assistant", Status: "streaming",
		Model: upstreamModel, Tier: tier, RequestID: requestID,
	})
	if err != nil {
		return openAIError(502, err.Error(), "server_error", "upstream_error"), nil
	}
	if err := s.tickets.MoveTicketState(ctx, ticketID, ticket.Kind, ticketStateRunning); err != nil {
		return openAIError(502, err.Error(), "server_error", "upstream_error"), nil
	}
	if err := s.tickets.SetTicketModel(ctx, ticketID, upstreamModel); err != nil {
		log.Printf("chat: openai conversation %s: ticket model write: %v", replyID, err)
	}
	takesImages := s.takesImagesFor(routed, upstreamModel)
	messages := s.convProviderMessages(callCtx, userID, upstreamModel, takesImages, msgs)
	prov := &convProvider{
		endpoint:        routed.seat.Endpoint,
		apiKey:          routed.seat.APIKey,
		userAgent:       s.cfg.UserAgent,
		header:          routed.seat.SessionHeader,
		reasoningEffort: routed.seat.ReasoningEffort,
		http:            &http.Client{},
	}
	seat.provider = prov
	timeout := time.Duration(s.cfg.TurnTimeoutSecs) * time.Second
	if timeout <= 0 {
		timeout = 600 * time.Second
	}
	turnCtx, cancel := context.WithTimeout(s.baseCtx(), timeout)
	s.mu.Lock()
	if s.cancel == nil {
		s.cancel = map[string]context.CancelFunc{}
	}
	s.cancel[replyID] = cancel
	s.mu.Unlock()
	if stream {
		st := &openAIStream{id: freshSessionID(), owner: userID, cancel: func() {}, ctx: turnCtx, lastPoll: time.Now(), saved: true}
		st.cond = syncNewCond(st)
		prov.stream = st
		s.openaiMu.Lock()
		if s.streams == nil {
			s.streams = map[string]*openAIStream{}
		}
		s.streams[st.id] = st
		s.openaiMu.Unlock()
		s.startIdleWatchdog()
		go s.runTicketTurn(turnCtx, replyID, replyTurnID, ticketID, userID, billingGroupOf(ctx), seat, messages, tools, ticket.Kind)
		reply, _ := json.Marshal(map[string]any{"status": 200, "stream_id": st.id})
		return reply, nil
	}
	prov.done = make(chan provider.Result, 1)
	turnDone := make(chan struct{})
	go func() {
		defer close(turnDone)
		s.runTicketTurn(turnCtx, replyID, replyTurnID, ticketID, userID, billingGroupOf(ctx), seat, messages, tools, ticket.Kind)
	}()
	var res provider.Result
	select {
	case res = <-prov.done:
	case <-turnDone:
		// runTicketTurn ended without calling Chat (or without sending on
		// done); answer an upstream error rather than wait forever.
		if prov.doneErr != nil {
			return openAIError(502, prov.doneErr.Error(), "server_error", "upstream_error"), nil
		}
		return openAIError(502, "chat: upstream did not answer", "server_error", "upstream_error"), nil
	case <-turnCtx.Done():
		if prov.doneErr != nil {
			return openAIError(502, prov.doneErr.Error(), "server_error", "upstream_error"), nil
		}
		return openAIError(502, "chat: upstream did not answer", "server_error", "upstream_error"), nil
	}
	if prov.doneErr != nil {
		return openAIError(502, prov.doneErr.Error(), "server_error", "upstream_error"), nil
	}
	body := map[string]any{
		"id":      "chatcmpl-" + replyID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   upstreamModel,
		"choices": []map[string]any{{
			"index":         0,
			"message":       convChoiceMessage(res),
			"finish_reason": res.FinishReason,
		}},
		"usage": map[string]any{
			"prompt_tokens":     res.InputTokens,
			"completion_tokens": res.OutputTokens,
			"total_tokens":      res.InputTokens + res.OutputTokens,
		},
	}
	raw, _ := json.Marshal(body)
	return openAIStatusBody(200, raw), nil
}

func convChoiceMessage(res provider.Result) map[string]any {
	msg := map[string]any{"role": "assistant", "content": res.Content}
	if len(res.ToolCalls) > 0 {
		var calls []map[string]any
		for _, tc := range res.ToolCalls {
			typ := tc.Type
			if typ == "" {
				typ = "function"
			}
			calls = append(calls, map[string]any{
				"id": tc.ID, "type": typ,
				"function": map[string]any{"name": tc.Function.Name, "arguments": tc.Function.Arguments},
			})
		}
		msg["tool_calls"] = calls
	}
	return msg
}

// ---- chat.conversation.stop --------------------------------------------------

func (s *server) conversationStop(ctx context.Context, body []byte) ([]byte, error) {
	if s.tickets == nil {
		return nil, fmt.Errorf("chat: ticket path is not configured")
	}
	userID, _, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	var req struct {
		TicketID string `json:"ticket_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.TicketID == "" {
		return []byte("{}"), nil
	}
	callCtx, err := plugin.AsCaller(ctx)
	if err != nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "chat: the ticket path answers only a request with a caller token")
	}
	ticket, err := s.tickets.ReadTicket(callCtx, req.TicketID)
	if err != nil {
		return nil, err
	}
	if ticket == nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "chat: ticket %s not found", req.TicketID)
	}
	thread, err := s.tickets.ListThread(ctx, req.TicketID)
	if err != nil {
		return nil, err
	}
	for _, item := range thread {
		if item.Status == "streaming" && item.TurnID != "" {
			_, err := s.turnStopTicket(ctx, turnStopRequest{MessageID: item.CommentID, TicketID: req.TicketID}, userID)
			if err != nil {
				return nil, err
			}
			return []byte("{}"), nil
		}
	}
	return []byte("{}"), nil
}

func syncNewCond(st *openAIStream) *sync.Cond {
	return sync.NewCond(&st.mu)
}
