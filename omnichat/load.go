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
// Messages is built with the plugin's matching rule (savedRoles in
// plugins/chat): every row whose turn status is streaming is left
// out, every row whose turn status is error is left out whatever
// its text (assistant and tool rows alike), and every stopped row
// whose text is empty after trimming is left out. A stopped row
// with text stays as an assistant message holding that text. The
// Messages shape also drops thinking and system rows entirely: an
// assistant row carries its text and tool calls, a tool row carries
// its output under the call id, and a user row carries its text.
// Rows is the display shape and may keep error rows with text and
// stopped rows for display; it keeps thinking, assistant, system
// and tool rows (a tool row's Meta["status"] comes from the turn's
// tool outcome), except error rows with no text.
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
	pictures := s.threadPictures(ctx, id)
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
	arguments := map[string]string{} // of the calls so far, by id
	for _, it := range items {
		role := "user"
		status := ""
		if it.turn != nil {
			role = it.turn.Role
			status = it.turn.Status
		}
		text := it.comment.Body
		// Messages replay rule: no streaming rows, no error rows
		// whatever their text, and no empty stopped rows. Rows keeps
		// display rows, including error and stopped rows.
		inMessages := status != "streaming" && status != "error" &&
			!(status == "stopped" && strings.TrimSpace(text) == "")
		switch role {
		case "user":
			if inMessages {
				h.Messages = append(h.Messages, llmchat.Message{Role: "user", Content: text})
			}
			h.Rows = append(h.Rows, inputs.ChatMessage{
				ID: it.comment.ID, Role: inputs.ChatRoleUser, Text: text,
				Attachments: pictures[it.comment.ID],
			})
		case "assistant":
			if status == "error" && strings.TrimSpace(text) == "" {
				continue
			}
			if inMessages {
				var calls []llmchat.ToolCall
				if it.turn != nil && strings.TrimSpace(it.turn.ToolCalls) != "" {
					calls = parseToolCalls(it.turn.ToolCalls)
				}
				for _, c := range calls {
					arguments[c.ID] = c.Arguments
				}
				h.Messages = append(h.Messages, llmchat.Message{
					Role: "assistant", Content: text, ToolCalls: calls,
				})
			}
			if strings.TrimSpace(text) == "" && it.turn != nil && len(parseToolCalls(it.turn.ToolCalls)) > 0 {
				continue // it only called tools, whose rows follow
			}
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
			if inMessages {
				h.Messages = append(h.Messages, llmchat.Message{
					Role: "tool", Content: it.turn.ToolOutput, ToolCallID: it.turn.ToolCallID,
				})
			}
			// A tool that ran at the client is stored with its result only.
			if a := strings.TrimSpace(it.turn.ToolArgs); a == "" || a == "null" {
				it.turn.ToolArgs = arguments[it.turn.ToolCallID]
			}
			h.Rows = append(h.Rows, toolRow(it.comment.ID, it.turn))
		case "approval":
			if it.turn == nil {
				continue
			}
			h.Rows = append(h.Rows, approvalRow(it.comment.ID, it.comment.Resolution, it.turn))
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

// toolDetail builds the Detail of a tool row: arguments and output,
// each only when present.
func toolDetail(args, output string) string {
	args = strings.TrimSpace(args)
	output = strings.TrimSpace(output)
	switch {
	case args != "" && output != "":
		return args + "\n" + output
	case args != "":
		return args
	default:
		return output
	}
}

// toolRow builds the display row for a stored tool turn. The status
// comes from the tool outcome; filed ids, when the output created
// rows, ride in Meta[MetaFiled].
func toolRow(commentID string, t *threadTurn) inputs.ChatMessage {
	row := inputs.ChatMessage{
		ID:     commentID,
		Role:   inputs.ChatRoleTool,
		Text:   t.ToolName,
		Detail: toolDetail(t.ToolArgs, t.ToolOutput),
		Meta:   map[string]string{"status": toolStatus(t.ToolOutcome)},
	}
	if t.ToolName == "mutate" {
		if filed := filedIDs(t.ToolOutput); filed != "" {
			row.Meta[MetaFiled] = filed
		}
	}
	return row
}

// decisionFromResolution maps a comment's resolution to the decision
// an approval row carries: "" while pending, "allow" for accepted,
// "deny" for rejected.
func decisionFromResolution(res string) string {
	switch res {
	case "accepted":
		return "allow"
	case "rejected":
		return "deny"
	}
	return ""
}

// approvalRow builds the display row for a stored approval turn. The
// text is the proposal summary (or name); the detail is the proposal
// detail. Meta carries the proposal id and the decision.
func approvalRow(commentID, resolution string, t *threadTurn) inputs.ChatMessage {
	text := t.ProposalSummary
	if text == "" {
		text = t.ProposalName
	}
	return inputs.ChatMessage{
		ID:     commentID,
		Role:   inputs.ChatRoleApproval,
		Text:   text,
		Detail: t.ProposalDetail,
		Meta: map[string]string{
			"proposal": t.ProposalID,
			"decision": decisionFromResolution(resolution),
		},
	}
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
	ID         string
	Body       string
	Resolution string
	CreatedAt  time.Time
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

type threadTurn struct {
	ID              string
	CommentID       string
	Turn            int
	Role            string
	Status          string
	ToolCalls       string
	ToolCallID      string
	ToolName        string
	ToolArgs        string
	ToolOutput      string
	ToolOutcome     string
	ProposalID      string
	ProposalName    string
	ProposalSummary string
	ProposalDetail  string
}

type threadItem struct {
	comment threadComment
	turn    *threadTurn
}

func (s *Store) threadComments(ctx context.Context, ticketID string) ([]threadComment, error) {
	var out struct {
		Rows []struct {
			ID         string `json:"id"`
			Body       string `json:"body"`
			Resolution string `json:"resolution"`
			CreatedAt  string `json:"createdAt"`
		} `json:"ticketComments"`
	}
	if err := s.cfg.Transport.Query(ctx,
		`query($t: UUID!) { ticketComments(filter: {ticketId: {_eq: $t}}) { id body resolution createdAt } }`,
		map[string]any{"t": ticketID}, &out); err != nil {
		return nil, fmt.Errorf("omnichat: load conversation: %w", err)
	}
	rows := make([]threadComment, 0, len(out.Rows))
	for _, r := range out.Rows {
		rows = append(rows, threadComment{ID: r.ID, Body: r.Body, Resolution: r.Resolution, CreatedAt: parseTime(r.CreatedAt)})
	}
	return rows, nil
}

// threadPictures names the pictures sent with each comment, by its id. The plugin sends
// them to the model again from the thread, so the row shows that they are there and no
// more. A conversation whose pictures cannot be listed opens without them.
func (s *Store) threadPictures(ctx context.Context, ticketID string) map[string][]inputs.ChatAttachment {
	var out struct {
		Rows []struct {
			CommentID string `json:"commentId"`
			Kind      string `json:"kind"`
		} `json:"ticketAttachments"`
	}
	if err := s.cfg.Transport.Query(ctx,
		`query($t: UUID!) { ticketAttachments(filter: {ticketId: {_eq: $t}}) { commentId kind } }`,
		map[string]any{"t": ticketID}, &out); err != nil {
		return nil
	}
	pictures := map[string][]inputs.ChatAttachment{}
	for _, r := range out.Rows {
		if r.Kind == "screenshot" {
			name := fmt.Sprintf("Picture %d", len(pictures[r.CommentID])+1)
			pictures[r.CommentID] = append(pictures[r.CommentID], inputs.ChatAttachment{Name: name})
		}
	}
	return pictures
}

func (s *Store) threadTurns(ctx context.Context, ticketID string) ([]threadTurn, error) {
	var out struct {
		Rows []struct {
			ID              string          `json:"id"`
			CommentID       string          `json:"commentId"`
			Turn            int             `json:"turn"`
			Role            string          `json:"role"`
			Status          string          `json:"status"`
			ToolCalls       json.RawMessage `json:"toolCalls"`
			ToolCallID      string          `json:"toolCallId"`
			ToolName        string          `json:"toolName"`
			ToolArgs        json.RawMessage `json:"toolArgs"`
			ToolOutput      string          `json:"toolOutput"`
			ToolOutcome     string          `json:"toolOutcome"`
			ProposalID      string          `json:"proposalId"`
			ProposalName    string          `json:"proposalName"`
			ProposalSummary string          `json:"proposalSummary"`
			ProposalDetail  string          `json:"proposalDetail"`
		} `json:"ticketCommentTurns"`
	}
	if err := s.cfg.Transport.Query(ctx,
		`query($t: UUID!) { ticketCommentTurns(filter: {ticketId: {_eq: $t}}) { id commentId turn role status toolCalls toolCallId toolName toolArgs toolOutput toolOutcome proposalId proposalName proposalSummary proposalDetail } }`,
		map[string]any{"t": ticketID}, &out); err != nil {
		return nil, fmt.Errorf("omnichat: load conversation turns: %w", err)
	}
	rows := make([]threadTurn, 0, len(out.Rows))
	for _, r := range out.Rows {
		rows = append(rows, threadTurn{
			ID: r.ID, CommentID: r.CommentID, Turn: r.Turn, Role: r.Role,
			Status: r.Status, ToolCalls: string(r.ToolCalls), ToolCallID: r.ToolCallID,
			ToolName: r.ToolName, ToolArgs: string(r.ToolArgs),
			ToolOutput: r.ToolOutput, ToolOutcome: r.ToolOutcome,
			ProposalID: r.ProposalID, ProposalName: r.ProposalName,
			ProposalSummary: r.ProposalSummary, ProposalDetail: r.ProposalDetail,
		})
	}
	return rows, nil
}
