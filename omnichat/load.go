package omnichat

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/llmchat"
)

// Load reads conversation id's thread and turns it into a History.
// Thread order is turn order: comments sorted by their turn row's
// turn, then by createdAt, then by comment id. A comment with no
// turn row is a plain user message.
//
// The Messages shape drops thinking and tool rows' display facts:
// an assistant row carries its text and tool calls, a tool row
// carries its output under the call id, and a user row carries its
// text. The Rows shape keeps everything the Chat shows: thinking
// rows, assistant rows, and tool rows whose Meta["status"] comes
// from the turn's tool outcome. An assistant row whose status is
// error contributes nothing to Messages when its text is empty, and
// a stopped assistant row contributes its text when non-empty (the
// llmchat.Session keeps a partial reply the same way); Rows keeps
// every row except error rows with no text.
func (s *Store) Load(ctx context.Context, id string) (History, error) {
	comments, err := s.threadComments(ctx, id)
	if err != nil {
		return History{}, err
	}
	turns, err := s.threadTurns(ctx, id)
	if err != nil {
		return History{}, err
	}
	turnByComment := map[string]threadTurn{}
	for _, t := range turns {
		turnByComment[t.CommentID] = t
	}
	items := make([]threadItem, 0, len(comments))
	for _, c := range comments {
		it := threadItem{comment: c}
		if t, ok := turnByComment[c.ID]; ok {
			it.turn = &t
		}
		items = append(items, it)
	}
	sort.SliceStable(items, func(i, j int) bool {
		ti, tj := items[i].turn, items[j].turn
		if ti != nil && tj != nil && ti.Turn != tj.Turn {
			return ti.Turn < tj.Turn
		}
		if ti != nil && tj == nil {
			return true
		}
		if ti == nil && tj != nil {
			return false
		}
		if !items[i].comment.CreatedAt.Equal(items[j].comment.CreatedAt) {
			return items[i].comment.CreatedAt.Before(items[j].comment.CreatedAt)
		}
		return items[i].comment.ID < items[j].comment.ID
	})

	var h History
	for _, it := range items {
		role := "user"
		status := ""
		if it.turn != nil {
			role = it.turn.Role
			status = it.turn.Status
		}
		text := it.comment.Body
		switch role {
		case "user":
			h.Messages = append(h.Messages, llmchat.Message{Role: "user", Content: text})
			h.Rows = append(h.Rows, inputs.ChatMessage{
				ID: it.comment.ID, Role: inputs.ChatRoleUser, Text: text,
			})
		case "assistant":
			if status == "error" && strings.TrimSpace(text) == "" {
				continue
			}
			var calls []llmchat.ToolCall
			if it.turn != nil && strings.TrimSpace(it.turn.ToolCalls) != "" {
				calls = parseToolCalls(it.turn.ToolCalls)
			}
			h.Messages = append(h.Messages, llmchat.Message{
				Role: "assistant", Content: text, ToolCalls: calls,
			})
			h.Rows = append(h.Rows, inputs.ChatMessage{
				ID: it.comment.ID, Role: inputs.ChatRoleAssistant, Text: text,
			})
		case "thinking":
			if strings.TrimSpace(text) == "" {
				continue
			}
			h.Rows = append(h.Rows, inputs.ChatMessage{
				ID: it.comment.ID, Role: inputs.ChatRoleThinking, Text: text,
			})
		case "tool":
			if it.turn == nil {
				continue
			}
			h.Messages = append(h.Messages, llmchat.Message{
				Role: "tool", Content: it.turn.ToolOutput, ToolCallID: it.turn.ToolCallID,
			})
			row := inputs.ChatMessage{
				ID:     it.comment.ID,
				Role:   inputs.ChatRoleTool,
				Text:   it.turn.ToolName,
				Detail: it.turn.ToolOutput,
				Meta:   map[string]string{"status": toolStatus(it.turn.ToolOutcome)},
			}
			if it.turn.ToolName == "mutate" {
				if filed := filedIDs(it.turn.ToolOutput); filed != "" {
					row.Meta[MetaFiled] = filed
				}
			}
			h.Rows = append(h.Rows, row)
		case "system":
			if strings.TrimSpace(text) == "" {
				continue
			}
			h.Rows = append(h.Rows, inputs.ChatMessage{
				ID: it.comment.ID, Role: inputs.ChatRoleSystem, Text: text,
			})
		}
	}
	return h, nil
}

// parseToolCalls decodes a stored tool_calls JSON array. Stored
// calls use the OpenAI wire shape ({id, type, function:{name,
// arguments}}); a flat {id, name, arguments} shape is accepted too.
func parseToolCalls(raw string) []llmchat.ToolCall {
	var wire []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		return nil
	}
	out := make([]llmchat.ToolCall, 0, len(wire))
	for _, w := range wire {
		name, args := w.Function.Name, w.Function.Arguments
		if name == "" {
			name, args = w.Name, w.Arguments
		}
		out = append(out, llmchat.ToolCall{ID: w.ID, Name: name, Arguments: args})
	}
	return out
}

func toolStatus(outcome string) string {
	switch outcome {
	case "ok":
		return "done"
	case "error":
		return "error"
	case "declined":
		return "declined"
	case "running":
		return "running"
	}
	return "done"
}

type threadComment struct {
	ID        string
	Body      string
	CreatedAt time.Time
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

type threadTurn struct {
	ID          string
	CommentID   string
	Turn        int
	Role        string
	Status      string
	ToolCalls   string
	ToolCallID  string
	ToolName    string
	ToolOutput  string
	ToolOutcome string
}

type threadItem struct {
	comment threadComment
	turn    *threadTurn
}

func (s *Store) threadComments(ctx context.Context, ticketID string) ([]threadComment, error) {
	var out struct {
		Rows []struct {
			ID        string `json:"id"`
			Body      string `json:"body"`
			CreatedAt string `json:"createdAt"`
		} `json:"ticketComments"`
	}
	if err := s.cfg.Transport.Query(ctx,
		`query($t: UUID!) { ticketComments(filter: {ticketId: {_eq: $t}}) { id body createdAt } }`,
		map[string]any{"t": ticketID}, &out); err != nil {
		return nil, fmt.Errorf("omnichat: load conversation: %w", err)
	}
	rows := make([]threadComment, 0, len(out.Rows))
	for _, r := range out.Rows {
		rows = append(rows, threadComment{ID: r.ID, Body: r.Body, CreatedAt: parseTime(r.CreatedAt)})
	}
	return rows, nil
}

func (s *Store) threadTurns(ctx context.Context, ticketID string) ([]threadTurn, error) {
	var out struct {
		Rows []struct {
			ID          string          `json:"id"`
			CommentID   string          `json:"commentId"`
			Turn        int             `json:"turn"`
			Role        string          `json:"role"`
			Status      string          `json:"status"`
			ToolCalls   json.RawMessage `json:"toolCalls"`
			ToolCallID  string          `json:"toolCallId"`
			ToolName    string          `json:"toolName"`
			ToolOutput  string          `json:"toolOutput"`
			ToolOutcome string          `json:"toolOutcome"`
		} `json:"ticketCommentTurns"`
	}
	if err := s.cfg.Transport.Query(ctx,
		`query($t: UUID!) { ticketCommentTurns(filter: {ticketId: {_eq: $t}}) { id commentId turn role status toolCalls toolCallId toolName toolOutput toolOutcome } }`,
		map[string]any{"t": ticketID}, &out); err != nil {
		return nil, fmt.Errorf("omnichat: load conversation turns: %w", err)
	}
	rows := make([]threadTurn, 0, len(out.Rows))
	for _, r := range out.Rows {
		rows = append(rows, threadTurn{
			ID: r.ID, CommentID: r.CommentID, Turn: r.Turn, Role: r.Role,
			Status: r.Status, ToolCalls: string(r.ToolCalls), ToolCallID: r.ToolCallID,
			ToolName: r.ToolName, ToolOutput: r.ToolOutput, ToolOutcome: r.ToolOutcome,
		})
	}
	return rows, nil
}
