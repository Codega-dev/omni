package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"example.com/omni-plugin-chat/internal/provider"
	"example.com/omni/plugin"
)

// The ticket turn worker: a turn runs on a Conversations ticket's
// thread. The plugin's reply comment and every TicketCommentTurns row
// are written under the plugin's own key; the streaming text lives in
// the reply turn row's draft_body until the terminal write puts the
// body on the comment exactly once.
//
// **invariant:** the stop path and the worker together write the reply
// comment's body exactly once: whoever takes the cancel-map entry writes
// it, and the other writes nothing.

const (
	// ticketKindConversations is the Conversations kind's discriminator,
	// the lower-cased ticket block name; the workflow states idle,
	// running and archived are that kind's converged workflow.
	ticketKindConversations = "conversations"
	ticketStateIdle         = "idle"
	ticketStateRunning      = "running"
	ticketStateArchived     = "archived"

	// toolOutputCap is the 64 KiB a tool result's text is cut to, the
	// size the turn row's tool_output column is documented to hold.
	toolOutputCap = 64 << 10

	// ticketInterruptedByRestart is the error text the restart sweep
	// stamps on turn rows still streaming from before the restart.
	ticketInterruptedByRestart = "interrupted by restart"

	// unansweredToolCall is the text the ticket path answers an
	// assistant tool call with when no tool row in the thread ever
	// carried its result: the provider requires an answer for every
	// call, and the row that would have carried it never landed.
	unansweredToolCall = "No result: the call did not finish."
)

// ---- chat.conversation.create ---------------------------------------------------

// conversationCreate files a Conversations ticket for a new chat, as
// the caller: the create names no state, so the ticket starts in the
// workflow's idle state; the title is the request's or "New chat"; the
// model rides on the ticket for the first turn to resolve.
func (s *server) conversationCreate(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Title   string `json:"title"`
		Model   string `json:"model"`
		GroupID string `json:"group_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if s.tickets == nil {
		return nil, fmt.Errorf("chat: ticket path is not configured")
	}
	if _, _, err := caller(ctx); err != nil {
		return nil, err
	}
	callCtx, err := plugin.AsCaller(ctx)
	if err != nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "chat: this handler answers only a request with a caller token")
	}
	groupID, err := s.tickets.EnsurePersonalGroup(callCtx, req.GroupID)
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "New chat"
	}
	ticketID, err := s.tickets.CreateTicket(callCtx, NewTicket{GroupID: groupID, Title: title, Model: req.Model})
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"ticket_id": ticketID})
}

// cutToolOutput cuts a tool result's text to the turn's 64 KiB cap.
func cutToolOutput(s string) string {
	if len(s) <= toolOutputCap {
		return s
	}
	return s[:toolOutputCap]
}

// ---- the ticket turn worker --------------------------------------------------------

// runTicketTurn streams one turn into the reply comment's turn row,
// which the completion handler created streaming before this ran. It
// ends with exactly one terminal write: the comment's body once — the
// final text, or the text so far on error — and the row done with the
// tool calls, token counts, cost and finish reason, or error with the
// message, the draft cleared in the same pass. A cancelled turn writes
// nothing — the stop path already wrote the body from the last draft.
//
// Every terminal path the worker owns — done, provider error, encode
// failure, finish failure — ends a Conversations ticket on the
// workflow's End turn edge, so no path leaves the ticket stranded in
// running.
func (s *server) runTicketTurn(ctx context.Context, replyCommentID, turnID, ticketID, userID, billingGroupID string, seat turnSeat, messages []provider.Message, tools []provider.Tool, ticketKind string) {
	var lastWrite time.Time
	var latestText string
	// onUpdate rewrites the turn row's draft at most every 300 ms.
	// The final write below always lands, so no text is ever lost to
	// the throttle.
	onUpdate := func(text, reasoning string) {
		latestText = text
		if time.Since(lastWrite) < progressWriteInterval {
			return
		}
		lastWrite = time.Now()
		if err := s.tickets.UpdateTurnDraft(s.rootCtx, turnID, text, reasoning); err != nil {
			log.Printf("chat: ticket turn %s: progress write: %v", replyCommentID, err)
		}
	}

	res, err := seat.provider.Chat(ctx, seat.model, messages, tools, ticketID, onUpdate)

	// Ownership decides who writes the terminal state. The stop path
	// takes the entry, cancels, and writes the body from the last draft
	// itself; a worker that lost the entry writes nothing, so a late
	// failure can never overwrite stopped with error (or done). The
	// winner deletes the entry, so exactly one terminal write lands.
	s.mu.Lock()
	_, owned := s.cancel[replyCommentID]
	if owned {
		delete(s.cancel, replyCommentID)
	}
	s.mu.Unlock()
	if !owned {
		return
	}

	if err != nil {
		msg := err.Error()
		if ctx.Err() == context.DeadlineExceeded {
			msg = fmt.Sprintf("chat: turn timed out after %d seconds", s.cfg.TurnTimeoutSecs)
		}
		if werr := s.tickets.FailTurn(s.rootCtx, turnID, replyCommentID, latestText, msg); werr != nil {
			log.Printf("chat: ticket turn %s: fail write: %v", replyCommentID, werr)
		}
		s.endTicketState(ticketKind, ticketID, replyCommentID)
		return
	}
	cost := priceCents(res.InputTokens, res.CachedInputTokens, res.OutputTokens, seat.seat)

	var toolCallsJSON string
	if len(res.ToolCalls) > 0 {
		raw, err := json.Marshal(res.ToolCalls)
		if err != nil {
			if werr := s.tickets.FailTurn(s.rootCtx, turnID, replyCommentID, latestText, fmt.Sprintf("chat: encode tool calls: %v", err)); werr != nil {
				log.Printf("chat: ticket turn %s: fail write: %v", replyCommentID, werr)
			}
			s.endTicketState(ticketKind, ticketID, replyCommentID)
			return
		}
		toolCallsJSON = string(raw)
	}

	if werr := s.tickets.FinishTurn(s.rootCtx, TurnFinish{
		TurnID:            turnID,
		CommentID:         replyCommentID,
		Body:              res.Content,
		ToolCallsJSON:     toolCallsJSON,
		InputTokens:       res.InputTokens,
		CachedInputTokens: res.CachedInputTokens,
		OutputTokens:      res.OutputTokens,
		CostCents:         cost,
		FinishReason:      res.FinishReason,
	}); werr != nil {
		log.Printf("chat: ticket turn %s: finish write: %v", replyCommentID, werr)
		s.endTicketState(ticketKind, ticketID, replyCommentID)
		return
	}

	if cost > 0 {
		if werr := s.store.RecordAISpend(s.rootCtx, userID, billingGroupID, cost); werr != nil {
			log.Printf("chat: ticket turn %s: report ai spend: %v", replyCommentID, werr)
		}
	}
	s.endTicketState(ticketKind, ticketID, replyCommentID)
}

// endTicketState ends a Conversations ticket on the workflow's End turn
// edge, crossed under the plugin's key. Every terminal path the worker
// owns calls it, so a ticket is never left in running once its turn is
// over. A failed move is logged, not fatal: the turn's terminal write
// has already landed.
func (s *server) endTicketState(ticketKind, ticketID, replyCommentID string) {
	if ticketKind != ticketKindConversations {
		return
	}
	if err := s.tickets.MoveTicketState(s.rootCtx, ticketID, ticketKind, ticketStateIdle); err != nil {
		log.Printf("chat: ticket turn %s: move to idle: %v", replyCommentID, err)
	}
}

// turnStopRequest names the reply comment whose turn the stop path stops.
type turnStopRequest struct {
	MessageID string `json:"message_id"`
	TicketID  string `json:"ticket_id"`
}

// ---- stop, ticket path ---------------------------------------------------

// turnStopTicket stops the turn whose reply comment is message_id on
// the ticket. It reads the ticket as the caller and refuses NOT_ALLOWED
// when the caller cannot see it, reads the turn row under the plugin's
// key and refuses NOT_ALLOWED when that row names no turn on this
// ticket — the stop path never touches a turn on another ticket — then
// cancels the worker, writes the body once from the last draft under
// the plugin's key, ends the row stopped with the draft cleared, and
// moves a Conversations ticket back to idle.
//
// **invariant:** the stop path and the worker write the body exactly
// once: stop writes only when it took the cancel-map entry. When it did
// not, the worker (or the restart sweep) owns the terminal write, and
// writing here too would land the body twice.
func (s *server) turnStopTicket(ctx context.Context, req turnStopRequest, userID string) ([]byte, error) {
	if s.tickets == nil {
		return nil, fmt.Errorf("chat: ticket path is not configured")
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
	turn, err := s.tickets.GetTurnByComment(ctx, req.MessageID)
	if err != nil {
		return nil, err
	}
	if turn == nil || turn.TicketID != req.TicketID {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "chat: message %s is not a turn on ticket %s", req.MessageID, req.TicketID)
	}

	s.mu.Lock()
	cancel, ok := s.cancel[req.MessageID]
	if ok {
		delete(s.cancel, req.MessageID)
	}
	s.mu.Unlock()
	if ok {
		cancel()
	}
	if !ok {
		return json.Marshal(map[string]any{"ok": true})
	}

	if err := s.tickets.StopTurn(ctx, turn.ID, req.MessageID, turn.DraftBody); err != nil {
		return nil, err
	}
	if ticket.Kind == ticketKindConversations {
		if err := s.tickets.MoveTicketState(ctx, req.TicketID, ticket.Kind, ticketStateIdle); err != nil {
			return nil, err
		}
	}
	return json.Marshal(map[string]any{"ok": true})
}

// ---- restart sweep -----------------------------------------------------------------

// interruptTicketTurns is the ticket path's restart sweep: every turn
// row a restart orphaned mid-stream whose comment the plugin's own user
// wrote writes its comment's body once from the last draft, ends error
// with "interrupted by restart", clears the draft, and a Conversations
// ticket moves from running back to idle. A row whose comment has
// another author is left as it is, and its ticket is not moved. It runs
// once at startup.
func (s *server) interruptTicketTurns(ctx context.Context) {
	if s.tickets == nil {
		return
	}
	rows, err := s.tickets.StreamingTurns(ctx)
	if err != nil {
		log.Printf("chat: restart sweep: streaming turns: %v", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	pluginUser, err := s.tickets.PluginUserID(ctx)
	if err != nil {
		log.Printf("chat: restart sweep: plugin user: %v", err)
		return
	}
	ended := 0
	for _, row := range rows {
		if row.AuthorID != pluginUser {
			continue
		}
		if werr := s.tickets.FailTurn(ctx, row.ID, row.CommentID, row.DraftBody, ticketInterruptedByRestart); werr != nil {
			log.Printf("chat: restart sweep: turn %s: %v", row.ID, werr)
		}
		kind, err := s.tickets.TicketKind(ctx, row.TicketID)
		if err != nil {
			log.Printf("chat: restart sweep: ticket %s kind: %v", row.TicketID, err)
			continue
		}
		if kind == ticketKindConversations {
			if err := s.tickets.MoveTicketState(ctx, row.TicketID, kind, ticketStateIdle); err != nil {
				log.Printf("chat: restart sweep: ticket %s move to idle: %v", row.TicketID, err)
			}
		}
		ended++
	}
	if ended > 0 {
		log.Printf("chat: restart sweep: marked %d streaming ticket turn(s) error", ended)
	}
}
