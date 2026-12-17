package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"example.com/omni-plugin-chat/internal/provider"
	"example.com/omni/plugin"
)

// The ticket path of chat.turn.start and chat.turn.stop: the turn runs
// on a Conversations ticket's thread instead of a chat session. The
// person's message and any tool results are TicketComments rows written
// as the caller; the plugin's reply comment and every TicketCommentTurns
// row are written under the plugin's own key; the streaming text lives
// in the reply turn row's draft_body until the turn's terminal write
// puts the body on the comment exactly once.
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

// ---- chat.turn.start, ticket path -------------------------------------------------

// turnStartTicket is chat.turn.start with ticket_id. It refuses as
// caller() does, refuses without a caller token, then reads the ticket
// as the caller: an unreadable ticket is NOT_ALLOWED, an archived
// Conversations ticket is ARCHIVED, and a running one — or any ticket
// with a streaming turn row — is BUSY. The tool results and the
// person's message are comments as the caller; the reply comment and
// every turn row are the plugin's; the turn itself runs in a goroutine
// exactly as the session path's does.
func (s *server) turnStartTicket(ctx context.Context, req turnStartRequest) ([]byte, error) {
	if s.tickets == nil {
		return nil, fmt.Errorf("chat: ticket path is not configured")
	}
	userID, _, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	callCtx, err := plugin.AsCaller(ctx)
	if err != nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "chat: the ticket path answers only a request with a caller token")
	}
	if err := aiQuotaRefused(ctx); err != nil {
		return nil, err
	}
	seat, err := s.resolveSeat(req.Tier, req.Model)
	if err != nil {
		return nil, err
	}

	ticket, err := s.tickets.ReadTicket(callCtx, req.TicketID)
	if err != nil {
		return nil, err
	}
	if ticket == nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "chat: ticket %s not found", req.TicketID)
	}
	// The thread is the plugin's to read, and the caller's grant need
	// not reach the workflow tables, so the state name resolves
	// plugin-side.
	stateName, err := s.tickets.TicketStateName(ctx, ticket.StateID)
	if err != nil {
		return nil, err
	}
	isConversations := ticket.Kind == ticketKindConversations
	if isConversations {
		switch stateName {
		case ticketStateArchived:
			return nil, plugin.Refusef("ARCHIVED", "chat: ticket %s is archived", req.TicketID)
		case ticketStateRunning:
			return nil, plugin.Refusef("BUSY", "chat: ticket %s is already running a turn", req.TicketID)
		}
	}
	hasStreaming, maxTurn, err := s.tickets.TurnState(ctx, req.TicketID)
	if err != nil {
		return nil, err
	}
	if hasStreaming {
		return nil, plugin.Refusef("BUSY", "chat: ticket %s already has a streaming turn", req.TicketID)
	}
	// Every new comment below takes the next number in order.
	nextTurn := maxTurn + 1

	// The tool results come first: each is the person's comment
	// carrying the output, cut to the cap, with its turn row beside it.
	tools := requestTools(req.Tools)
	for _, tr := range req.ToolResults {
		out := cutToolOutput(tr.Output)
		commentID, err := s.tickets.InsertPersonComment(callCtx, req.TicketID, ticket.GroupID, userID, out)
		if err != nil {
			return nil, err
		}
		_, err = s.tickets.InsertTurn(ctx, NewTurn{
			CommentID:   commentID,
			TicketID:    req.TicketID,
			GroupID:     ticket.GroupID,
			Turn:        nextTurn,
			Role:        "tool",
			Status:      "done",
			ToolCallID:  tr.ToolCallID,
			ToolName:    tr.ToolName,
			ToolOutput:  out,
			ToolOutcome: tr.Outcome,
		})
		if err != nil {
			return nil, err
		}
		nextTurn++
	}

	// The person's message, with the files that ride along with it.
	if strings.TrimSpace(req.Content) != "" || len(req.Attachments) > 0 {
		commentID, err := s.tickets.InsertPersonComment(callCtx, req.TicketID, ticket.GroupID, userID, req.Content)
		if err != nil {
			return nil, err
		}
		for _, att := range req.Attachments {
			kind := "other"
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(att.MIME)), "image/") {
				kind = "screenshot"
			}
			if err := s.tickets.InsertTicketAttachment(callCtx, req.TicketID, ticket.GroupID, commentID, att.FileID, kind); err != nil {
				return nil, err
			}
		}
		_, err = s.tickets.InsertTurn(ctx, NewTurn{
			CommentID: commentID,
			TicketID:  req.TicketID,
			GroupID:   ticket.GroupID,
			Turn:      nextTurn,
			Role:      "user",
			Status:    "done",
		})
		if err != nil {
			return nil, err
		}
		nextTurn++
	}

	// The reply comment: group audience, the plugin's user as author,
	// empty body until the turn's terminal write. Its turn row streams.
	pluginUserID, err := s.tickets.PluginUserID(ctx)
	if err != nil {
		return nil, err
	}
	replyID, err := s.tickets.InsertPersonComment(ctx, req.TicketID, ticket.GroupID, pluginUserID, "")
	if err != nil {
		return nil, err
	}
	requestID := s.turnRequestID(ctx, userID, req.System, tools, seat)
	replyTurnID, err := s.tickets.InsertTurn(ctx, NewTurn{
		CommentID: replyID,
		TicketID:  req.TicketID,
		GroupID:   ticket.GroupID,
		Turn:      nextTurn,
		Role:      "assistant",
		Status:    "streaming",
		Model:     seat.model,
		Tier:      seat.tier,
		RequestID: requestID,
	})
	if err != nil {
		return nil, err
	}

	// The ticket remembers the model its next turn should run, and a
	// Conversations ticket crosses Start turn into running for the
	// duration. A failed model write is a convenience loss, logged not
	// fatal; a failed state move fails the turn start.
	if isConversations {
		if err := s.tickets.MoveTicketState(ctx, req.TicketID, ticket.Kind, ticketStateRunning); err != nil {
			return nil, err
		}
		if err := s.tickets.SetTicketModel(ctx, req.TicketID, seat.model); err != nil {
			log.Printf("chat: turn %s: ticket model write: %v", replyID, err)
		}
	}

	// The thread is the context: a comment without a turn row is a user
	// message, a turn row names its comment's role, and the reply row
	// being built is not context. Images are read as the caller.
	thread, err := s.tickets.ListThread(ctx, req.TicketID)
	if err != nil {
		return nil, err
	}
	extras := s.ticketRowImages(callCtx, thread, seat.model, userID)
	messages := ticketThreadMessages(s.cfg.SystemPrompt, req.System, thread, extras, replyID)

	turnCtx, cancel := context.WithTimeout(s.rootCtx, time.Duration(s.cfg.TurnTimeoutSecs)*time.Second)
	s.mu.Lock()
	if s.cancel == nil {
		s.cancel = map[string]context.CancelFunc{}
	}
	s.cancel[replyID] = cancel
	s.mu.Unlock()

	go s.runTicketTurn(turnCtx, replyID, replyTurnID, req.TicketID, userID, billingGroupOf(ctx), seat, messages, tools, ticket.Kind)

	return json.Marshal(map[string]any{"message_id": replyID, "ticket_id": req.TicketID})
}

// cutToolOutput cuts a tool result's text to the turn's 64 KiB cap.
func cutToolOutput(s string) string {
	if len(s) <= toolOutputCap {
		return s
	}
	return s[:toolOutputCap]
}

// ticketRowImages reads the image files riding along with the thread's
// user comments, as the caller — the same grant the session path's
// rowImages reads under. A TicketAttachments row carries no MIME, so the
// fetched bytes decide: http.DetectContentType names what arrived.
func (s *server) ticketRowImages(callCtx context.Context, thread []ThreadItem, model, userID string) map[string]rowExtras {
	extras := map[string]rowExtras{}
	for _, item := range thread {
		if !isUserComment(item) {
			continue
		}
		var ex rowExtras
		for _, att := range item.Attachments {
			if att.Kind != "screenshot" {
				continue
			}
			if !s.cfg.TakesImages(model) {
				ex.Notes = append(ex.Notes, fmt.Sprintf("[image %s not sent: model %s does not take images]", att.FileID, model))
				continue
			}
			if len(ex.Images) >= 8 {
				ex.Notes = append(ex.Notes, fmt.Sprintf("[image %s not sent: more than 8 images]", att.FileID))
				continue
			}
			if s.images == nil {
				log.Printf("chat: turn image %s: no image source", att.FileID)
				ex.Notes = append(ex.Notes, fmt.Sprintf("[image %s could not be read]", att.FileID))
				continue
			}
			data, ferr := s.images.Fetch(callCtx, userID, att.FileID)
			if ferr != nil {
				log.Printf("chat: turn image %s: %v", att.FileID, ferr)
				ex.Notes = append(ex.Notes, fmt.Sprintf("[image %s could not be read]", att.FileID))
				continue
			}
			ex.Images = append(ex.Images, provider.Image{MIME: http.DetectContentType(data), Data: data})
		}
		if len(ex.Images) > 0 || len(ex.Notes) > 0 {
			extras[item.CommentID] = ex
		}
	}
	return extras
}

// isUserComment reports whether a thread item is the person's message:
// a comment no turn row names, or one whose turn row is a user row.
func isUserComment(item ThreadItem) bool {
	return item.Role == "" || item.Role == "user"
}

// ticketThreadMessages builds the provider request from the thread, in
// comment order: a comment without a turn row is a user message, a turn
// row names its comment's role, and the reply comment being streamed is
// not context. Images and their notes come from extras, keyed by the
// comment id.
//
// Every tool call of an assistant message that no tool row anywhere in
// the thread answers is answered with a synthetic tool message — the
// text above — so the provider never sees a call without an answer.
// The owed answers ride after the assistant message and the tool rows
// that follow it; nothing is written to the store for them.
func ticketThreadMessages(configuredSystem, turnSystem string, thread []ThreadItem, extras map[string]rowExtras, replyCommentID string) []provider.Message {
	var out []provider.Message
	if strings.TrimSpace(configuredSystem) != "" {
		out = append(out, provider.Message{Role: "system", Content: configuredSystem})
	}
	if strings.TrimSpace(turnSystem) != "" {
		out = append(out, provider.Message{Role: "system", Content: turnSystem})
	}
	// The calls a tool row anywhere in the thread answers, including a
	// row the context skips.
	answered := map[string]bool{}
	for _, item := range thread {
		if item.Role == "tool" && item.ToolCallID != "" {
			answered[item.ToolCallID] = true
		}
	}
	// pending holds the answers owed to the assistant message just
	// added; they land before the next message that is not a tool row.
	var pending []provider.Message
	for _, item := range thread {
		if item.CommentID == replyCommentID || item.Status == "streaming" {
			continue
		}
		role := item.Role
		if role == "" {
			role = "user"
		}
		if role == "tool" {
			out = append(out, provider.Message{Role: "tool", Content: item.Body, ToolCallID: item.ToolCallID})
			continue
		}
		out = append(out, pending...)
		pending = nil
		m := provider.Message{Role: role, Content: item.Body}
		switch role {
		case "assistant":
			if strings.TrimSpace(item.ToolCalls) != "" {
				var calls []provider.ToolCall
				if err := json.Unmarshal([]byte(item.ToolCalls), &calls); err == nil {
					m.ToolCalls = calls
				}
			}
			for _, call := range m.ToolCalls {
				if call.ID != "" && !answered[call.ID] {
					pending = append(pending, provider.Message{Role: "tool", ToolCallID: call.ID, Content: unansweredToolCall})
				}
			}
		case "user":
			if ex, ok := extras[item.CommentID]; ok {
				for _, note := range ex.Notes {
					if m.Content == "" {
						m.Content = note
					} else {
						m.Content += "\n" + note
					}
				}
				m.Images = ex.Images
			}
		}
		out = append(out, m)
	}
	out = append(out, pending...)
	return out
}

// ---- the ticket turn worker --------------------------------------------------------

// runTicketTurn streams one turn into the reply comment's turn row,
// which turn.start created streaming and returned before this ran. It
// ends with exactly one terminal write: the comment's body once — the
// final text, or the text so far on error — and the row done with the
// tool calls, token counts, cost and finish reason, or error with the
// message, the draft cleared in the same pass. A cancelled turn writes
// nothing — chat.turn.stop already wrote the body from the last draft.
//
// Beside the row, the worker publishes the turn's stream deltas on
// chat.<ticket_id> addressed to the caller: one chunk envelope per
// throttled tick and one terminal envelope with the terminal write. The
// row stays the transcript truth; the channel is live progress. Every
// terminal path the worker owns — done, provider error, encode failure,
// finish failure — publishes the terminal envelope and ends a
// Conversations ticket on the workflow's End turn edge, so no path
// leaves the ticket stranded in running.
func (s *server) runTicketTurn(ctx context.Context, replyCommentID, turnID, ticketID, userID, billingGroupID string, seat turnSeat, messages []provider.Message, tools []provider.Tool, ticketKind string) {
	var lastWrite time.Time
	var latestText string
	seq := 0
	lastSent := ""
	// onUpdate rewrites the turn row's draft at most every 300 ms.
	// The final write below always lands, so no text is ever lost to
	// the throttle. Each rewrite that advances the text also publishes
	// one chunk envelope on the same throttle.
	onUpdate := func(text, reasoning string) {
		latestText = text
		if time.Since(lastWrite) < progressWriteInterval {
			return
		}
		lastWrite = time.Now()
		if err := s.tickets.UpdateTurnDraft(s.rootCtx, turnID, text, reasoning); err != nil {
			log.Printf("chat: ticket turn %s: progress write: %v", replyCommentID, err)
		}
		delta := text
		if strings.HasPrefix(text, lastSent) {
			delta = text[len(lastSent):]
		}
		if delta == "" {
			// Thinking-only progress: the row carries it, and there is
			// no new text to stream.
			return
		}
		lastSent = text
		seq++
		s.publishChunk(s.rootCtx, ticketID, userID, chunkEnvelope{
			StreamID: replyCommentID,
			Seq:      seq,
			Delta:    delta,
		})
	}

	res, err := seat.provider.Chat(ctx, seat.model, messages, tools, ticketID, onUpdate)

	// Ownership decides who writes the terminal state. chat.turn.stop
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
		seq++
		s.publishChunk(s.rootCtx, ticketID, userID, chunkEnvelope{StreamID: replyCommentID, Seq: seq, Done: true})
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
			seq++
			s.publishChunk(s.rootCtx, ticketID, userID, chunkEnvelope{StreamID: replyCommentID, Seq: seq, Done: true})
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
		seq++
		s.publishChunk(s.rootCtx, ticketID, userID, chunkEnvelope{StreamID: replyCommentID, Seq: seq, Done: true})
		s.endTicketState(ticketKind, ticketID, replyCommentID)
		return
	}

	if cost > 0 {
		if werr := s.store.RecordAISpend(s.rootCtx, userID, billingGroupID, cost); werr != nil {
			log.Printf("chat: ticket turn %s: report ai spend: %v", replyCommentID, werr)
		}
	}
	seq++
	s.publishChunk(s.rootCtx, ticketID, userID, chunkEnvelope{StreamID: replyCommentID, Seq: seq, Done: true})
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

// ---- chat.turn.stop, ticket path ---------------------------------------------------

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
// once at startup, next to interruptStreaming.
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
