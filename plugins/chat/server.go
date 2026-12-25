package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-chat/internal/provider"
	"example.com/omni/plugin"
)

// progressWriteInterval is how often the worker rewrites the streaming
// row's in-place text: often enough to feel live, seldom enough to stay
// cheap.
const progressWriteInterval = 300 * time.Millisecond

// interruptedByRestart is the error text the startup sweep stamps on rows
// still streaming from before the restart.
const interruptedByRestart = "interrupted by a restart"

// server holds the shared components every handler uses.
//
// **invariant:** rootCtx outlives every request context, so a turn a
// handler starts and does not wait for is not cancelled when the handler
// returns.
//
// **invariant:** strong is nil unless cfg.StrongConfigured; resolveSeat is
// the only reader of either provider field.
type server struct {
	store Store
	// tickets is the ticket path's persistence: the Conversations
	// ticket, its comment thread, the turn rows and the attachments.
	// Nil when a test fakes only the session path; ticket handlers
	// report an internal error in that case, and the restart sweep
	// tolerates it.
	tickets TicketStore
	// imports is the conversations import's persistence: the old
	// transcript tables' reads and the copy's writes beyond
	// TicketStore's methods. Nil when the ticket path is not
	// configured, like tickets.
	imports  importStore
	provider provider.Provider // the default seat
	strong   provider.Provider // the strong seat; nil when not configured
	images   imageSource
	cfg      Config
	rootCtx  context.Context

	mu     sync.Mutex
	cancel map[string]context.CancelFunc // row id → turn cancel; a session message id or a ticket reply comment id
	// importMu guards importLocks, and importLocks holds one mutex per
	// person: two imports for one person run one after the other
	// inside the plugin process.
	importMu    sync.Mutex
	importLocks map[string]*sync.Mutex
	// requests maps (person, digest) to a ChatTurnRequests row id so a
	// conversation's later turns do not query again. Guarded by mu;
	// cleared when it reaches turnRequestCacheCap.
	requests map[turnRequestKey]string
	// publish issues the publish mutation for the turn's stream deltas.
	// It is the plugin connection's mutate in production and a recorder
	// (or nil) in tests.
	publish func(ctx context.Context, query string, vars map[string]any, into any) error
	// voice serves transcribe: the controller holding the model, nil
	// when no voice source was configured.
	voice *voiceController
	// openaiMu guards the chat.openai.* state: the per-endpoint /models
	// cache and the live completion streams.
	openaiMu            sync.Mutex
	modelCache          map[string]*modelListCache
	streams             map[string]*openAIStream
	idleWatchdogStarted bool
}

// turnRequestKey keys the request-row cache: rows are per person.
type turnRequestKey struct{ userID, digest string }

// turnRequestCacheCap bounds the request-row cache; a full cache is
// cleared rather than evicted entry by entry.
const turnRequestCacheCap = 1024

// ---- seats -----------------------------------------------------------------

// tierStrong names the strong seat on the wire.
const tierStrong = "strong"

// knownTiers lists every tier other than the default, in the order
// chat.models reports them.
var knownTiers = []string{tierStrong}

// Refusal codes for a turn that asks for a seat or model the plugin does
// not serve.
const (
	codeTierUnavailable = "TIER_UNAVAILABLE"
	codeModelNotOffered = "MODEL_NOT_OFFERED"
)

// turnSeat is a resolved seat: the provider a turn runs on, the model it
// asks for, the seat whose prices the turn is charged at, and the tier
// that names it ("" for the default seat).
type turnSeat struct {
	provider provider.Provider
	model    string
	seat     Seat
	tier     string
}

// resolveSeat decides which seat serves a turn asking for tier and model.
// Tier "" is the default seat: model, when given, must be the default
// model or one listed in CHAT_MODELS. Tier "strong" is the strong seat
// with its own model; a model sent with it is refused. A tier that is
// unknown or not configured is refused TIER_UNAVAILABLE.
//
// **invariant:** chat.models and chat.turn.start both decide through this
// function, so the tiers a client is told and the turns the plugin accepts
// cannot drift.
func (s *server) resolveSeat(tier, model string) (turnSeat, error) {
	tier = strings.TrimSpace(tier)
	model = strings.TrimSpace(model)
	switch tier {
	case "":
		if model == "" {
			model = s.cfg.Default.Model
		}
		if !s.offersModel(model) {
			return turnSeat{}, plugin.Refusef(codeModelNotOffered, "chat: model %q is not offered", model)
		}
		return turnSeat{provider: s.provider, model: model, seat: s.cfg.Default}, nil
	case tierStrong:
		if s.strong == nil || !s.cfg.StrongConfigured() {
			return turnSeat{}, plugin.Refusef(codeTierUnavailable, "chat: tier %q is not configured on this deployment", tier)
		}
		if model != "" {
			return turnSeat{}, plugin.Refusef(codeModelNotOffered, "chat: tier %q picks its own model; do not send model with it", tier)
		}
		return turnSeat{provider: s.strong, model: s.cfg.Strong.Model, seat: s.cfg.Strong, tier: tierStrong}, nil
	default:
		return turnSeat{}, plugin.Refusef(codeTierUnavailable, "chat: unknown tier %q", tier)
	}
}

// offersModel reports whether model is the default seat's model or one
// listed in CHAT_MODELS.
func (s *server) offersModel(model string) bool {
	if model == s.cfg.Default.Model {
		return true
	}
	for _, m := range offeredModels(s.cfg) {
		if m.ID == model {
			return true
		}
	}
	return false
}

// ---- chat.models -----------------------------------------------------------

// modelEntry is one model offered to clients.
type modelEntry struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// offeredModels parses the configured comma list of id=label pairs. A
// bare id labels itself. The default model is always usable even when it
// is not listed.
func offeredModels(cfg Config) []modelEntry {
	var out []modelEntry
	for _, part := range strings.Split(cfg.Models, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, label := part, part
		if i := strings.IndexByte(part, '='); i >= 0 {
			id = strings.TrimSpace(part[:i])
			label = strings.TrimSpace(part[i+1:])
			if label == "" {
				label = id
			}
		}
		if id == "" {
			continue
		}
		out = append(out, modelEntry{ID: id, Label: label})
	}
	return out
}

// models answers chat.models: the default model, the offered list, and
// every tier a turn may ask for. tiers is always an array, [] when the
// deployment has none.
func (s *server) models(_ context.Context, _ []byte) ([]byte, error) {
	tiers := []string{}
	for _, tier := range knownTiers {
		if _, err := s.resolveSeat(tier, ""); err == nil {
			tiers = append(tiers, tier)
		}
	}
	vision := s.cfg.VisionModels
	if vision == nil {
		vision = []string{}
	}
	visionTiers := []string{}
	for _, tier := range tiers {
		seat, err := s.resolveSeat(tier, "")
		if err == nil && s.cfg.TakesImages(seat.model) {
			visionTiers = append(visionTiers, tier)
		}
	}
	return json.Marshal(map[string]any{
		"default":       s.cfg.Default.Model,
		"models":        offeredModels(s.cfg),
		"tiers":         tiers,
		"vision":        vision,
		"vision_tiers":  visionTiers,
		"voice":         s.voiceLoaded(),
		"voice_message": s.voiceMessage(),
	})
}

// voiceLoaded reports whether the speech model is loaded.
func (s *server) voiceLoaded() bool {
	if s.voice == nil {
		return false
	}
	return s.voice.IsLoaded()
}

// voiceMessage is chat.models' voice_message: empty when voice works,
// otherwise why it does not.
func (s *server) voiceMessage() string {
	if s.voice == nil {
		return "voice is off: set CHAT_VOICE_DOWNLOAD = true to let the plugin download the model"
	}
	return s.voice.Reason()
}

// ---- identity, quota --------------------------------------------------------

// caller resolves the server-vouched caller: a human with a user id,
// never a plugin, never the server, never the request body. The plugin
// calls omni as itself and bypasses @personal, so every handler checks
// ownership against this id and stamps it on every row it writes.
func caller(ctx context.Context) (userID, billingGroupID string, err error) {
	id, ok := plugin.IdentityFromContext(ctx)
	if !ok || id.Kind != "human" || id.UserID == "" {
		return "", "", plugin.Refusef(plugin.CodeNotAllowed, "chat: this handler answers only a signed-in human")
	}
	return id.UserID, id.BillingGroupID, nil
}

// aiQuotaRefused denies a turn while EITHER the user axis OR the
// billing-group axis is over, as search does before its summariser call.
// A missing envelope (ok == false) is unlimited; a negative limit is
// unlimited; zero denies even at zero usage.
func aiQuotaRefused(ctx context.Context) error {
	if q, ok := plugin.QuotaFromContext(ctx); ok && q.AIOver() {
		return plugin.Refusef(plugin.CodeRateLimited, "chat: ai quota exceeded: monthly limit of %d cents reached", q.MaxAISpendCents)
	}
	if q, ok := plugin.GroupQuotaFromContext(ctx); ok && q.AIOver() {
		return plugin.Refusef(plugin.CodeRateLimited, "chat: ai group quota exceeded: monthly limit of %d cents reached", q.MaxAISpendCents)
	}
	return nil
}

// ---- chat.turn.start ---------------------------------------------------------

type turnTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type turnStartRequest struct {
	// Exactly one of SessionID and TicketID names what the turn runs
	// on: a chat session, or a Conversations ticket's thread.
	SessionID   string           `json:"session_id"`
	TicketID    string           `json:"ticket_id"`
	Content     string           `json:"content"`
	Attachments []turnAttachment `json:"attachments"`
	ToolResults []turnToolResult `json:"tool_results"`
	Model       string           `json:"model"`
	Tier        string           `json:"tier"`
	System      string           `json:"system"`
	Tools       []turnTool       `json:"tools"`
}

// turnAttachment is one file riding along with the person's ticket
// message; Name is the file's display name, MIME its declared type.
type turnAttachment struct {
	FileID string `json:"file_id"`
	Name   string `json:"name"`
	MIME   string `json:"mime"`
}

// turnToolResult is one tool call's outcome the client hands the ticket
// path back; Outcome is ok, error or declined.
type turnToolResult struct {
	ToolCallID string `json:"tool_call_id"`
	ToolName   string `json:"tool_name"`
	Output     string `json:"output"`
	Outcome    string `json:"outcome"`
}

func (s *server) turnStart(ctx context.Context, body []byte) ([]byte, error) {
	var req turnStartRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.SessionID) == "" && strings.TrimSpace(req.TicketID) == "" {
		return nil, fmt.Errorf("chat: exactly one of session_id and ticket_id is required")
	}
	if strings.TrimSpace(req.SessionID) != "" && strings.TrimSpace(req.TicketID) != "" {
		return nil, fmt.Errorf("chat: session_id and ticket_id are mutually exclusive")
	}
	if strings.TrimSpace(req.TicketID) != "" {
		return s.turnStartTicket(ctx, req)
	}
	userID, _, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	if err := aiQuotaRefused(ctx); err != nil {
		return nil, err
	}
	seat, err := s.resolveSeat(req.Tier, req.Model)
	if err != nil {
		return nil, err
	}

	sess, err := s.store.GetSession(ctx, req.SessionID)
	if err != nil {
		return nil, err
	}
	if sess == nil || sess.UserID != userID {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "chat: session not found")
	}

	hasStreaming, maxSeq, err := s.store.SessionState(ctx, req.SessionID)
	if err != nil {
		return nil, err
	}
	if hasStreaming {
		return nil, plugin.Refusef("BUSY", "chat: session %s already has a streaming turn", req.SessionID)
	}

	rows, err := s.store.ListSessionMessages(ctx, req.SessionID)
	if err != nil {
		return nil, err
	}

	extras := s.rowImages(ctx, rows, seat.model, userID)
	messages := requestMessages(s.cfg.SystemPrompt, req.System, rows, extras)
	tools := requestTools(req.Tools)
	requestID := s.turnRequestID(ctx, userID, req.System, tools, seat)

	// The row names its model and seat from the moment it exists, so a
	// turn that later fails, is stopped or is interrupted still says
	// which model it ran on.
	msgID, err := s.store.CreateMessage(ctx, NewMessage{
		SessionID: req.SessionID,
		UserID:    userID,
		Seq:       maxSeq + 1,
		Role:      "assistant",
		Status:    "streaming",
		Model:     seat.model,
		Tier:      seat.tier,
		RequestID: requestID,
	})
	if err != nil {
		return nil, err
	}

	// The session remembers the model its last turn used. The record is
	// a convenience for the client, so a failed write does not fail the
	// turn.
	if err := s.store.SetSessionModel(ctx, req.SessionID, seat.model); err != nil {
		log.Printf("chat: turn %s: session model write: %v", msgID, err)
	}

	turnCtx, cancel := context.WithTimeout(s.rootCtx, time.Duration(s.cfg.TurnTimeoutSecs)*time.Second)
	s.mu.Lock()
	if s.cancel == nil {
		s.cancel = map[string]context.CancelFunc{}
	}
	s.cancel[msgID] = cancel
	s.mu.Unlock()

	go s.runTurn(turnCtx, msgID, req.SessionID, userID, billingGroupOf(ctx), seat, messages, tools)

	return json.Marshal(map[string]any{"message_id": msgID})
}

// turnRequestID returns the id of the ChatTurnRequests row recording what
// this turn sends besides the transcript, reusing the person's row with
// the same digest and creating one when there is none.
//
// **invariant:** the record is bookkeeping: any failure is logged and
// returns "", and the turn runs with request_id empty.
func (s *server) turnRequestID(ctx context.Context, userID, turnSystem string, tools []provider.Tool, seat turnSeat) string {
	rec, err := buildTurnRequest(s.cfg.SystemPrompt, turnSystem, tools, seat.seat.ReasoningEffort)
	if err != nil {
		log.Printf("chat: turn request record: %v", err)
		return ""
	}
	rec.UserID = userID
	key := turnRequestKey{userID: userID, digest: rec.Digest}

	s.mu.Lock()
	id, ok := s.requests[key]
	s.mu.Unlock()
	if ok {
		return id
	}

	id, err = s.store.FindTurnRequest(ctx, userID, rec.Digest)
	if err != nil {
		log.Printf("chat: turn request record: %v", err)
		return ""
	}
	if id == "" {
		if id, err = s.store.CreateTurnRequest(ctx, rec); err != nil {
			log.Printf("chat: turn request record: %v", err)
			return ""
		}
	}
	if id == "" {
		return ""
	}

	s.mu.Lock()
	if s.requests == nil || len(s.requests) >= turnRequestCacheCap {
		s.requests = map[turnRequestKey]string{}
	}
	s.requests[key] = id
	s.mu.Unlock()
	return id
}

// billingGroupOf reads the server-vouched billing group for spend
// stamping. Empty means no billing group: the AiCalls row stamps NULL.
func billingGroupOf(ctx context.Context) string {
	id, ok := plugin.IdentityFromContext(ctx)
	if !ok {
		return ""
	}
	return id.BillingGroupID
}

// rowImages builds what each user row sends besides its text: fetched
// images for image attachments the seat's model takes, and one-line notes
// for the rest. Attachments with any other MIME type are ignored. Every
// image problem becomes a note; a turn never fails for an image.
func (s *server) rowImages(ctx context.Context, rows []ChatMessage, model, userID string) map[string]rowExtras {
	callerCtx, err := plugin.AsCaller(ctx)
	if err != nil {
		callerCtx = nil
	}
	extras := map[string]rowExtras{}
	for _, row := range rows {
		if row.Role != "user" {
			continue
		}
		var ex rowExtras
		for _, att := range row.Attachments {
			if !strings.HasPrefix(att.MIME, "image/") {
				continue
			}
			if !s.cfg.TakesImages(model) {
				ex.Notes = append(ex.Notes, fmt.Sprintf("[image %s not sent: model %s does not take images]", att.Name, model))
				continue
			}
			if len(ex.Images) >= 8 {
				ex.Notes = append(ex.Notes, fmt.Sprintf("[image %s not sent: more than 8 images]", att.Name))
				continue
			}
			if err != nil || s.images == nil {
				if err != nil {
					log.Printf("chat: turn image %s: no caller to read as: %v", att.FileID, err)
				} else {
					log.Printf("chat: turn image %s: no image source", att.FileID)
				}
				ex.Notes = append(ex.Notes, fmt.Sprintf("[image %s could not be read]", att.Name))
				continue
			}
			data, ferr := s.images.Fetch(callerCtx, userID, att.FileID)
			if ferr != nil {
				log.Printf("chat: turn image %s: %v", att.FileID, ferr)
				ex.Notes = append(ex.Notes, fmt.Sprintf("[image %s could not be read]", att.Name))
				continue
			}
			ex.Images = append(ex.Images, provider.Image{MIME: att.MIME, Data: data})
		}
		if len(ex.Images) > 0 || len(ex.Notes) > 0 {
			extras[row.ID] = ex
		}
	}
	return extras
}

// rowExtras is what a user row sends besides its text: fetched images and
// one-line notes for images that were not sent.
type rowExtras struct {
	Images []provider.Image
	Notes  []string
}

// requestMessages builds the provider request: the configured system
// prompt followed by the turn's own system text, then every transcript
// row in seq order in the OpenAI shape.
func requestMessages(configuredSystem, turnSystem string, rows []ChatMessage, extras map[string]rowExtras) []provider.Message {
	var out []provider.Message
	if strings.TrimSpace(configuredSystem) != "" {
		out = append(out, provider.Message{Role: "system", Content: configuredSystem})
	}
	if strings.TrimSpace(turnSystem) != "" {
		out = append(out, provider.Message{Role: "system", Content: turnSystem})
	}
	for _, row := range rows {
		m := provider.Message{Role: row.Role, Content: row.Content}
		switch row.Role {
		case "assistant":
			if strings.TrimSpace(row.ToolCalls) != "" {
				var calls []provider.ToolCall
				if err := json.Unmarshal([]byte(row.ToolCalls), &calls); err == nil {
					m.ToolCalls = calls
				}
			}
		case "tool":
			m.ToolCallID = row.ToolCallID
		case "user":
			if ex, ok := extras[row.ID]; ok {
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
	return out
}

func requestTools(tools []turnTool) []provider.Tool {
	out := make([]provider.Tool, 0, len(tools))
	for _, t := range tools {
		if strings.TrimSpace(t.Name) == "" {
			continue
		}
		var params any
		if len(t.Parameters) > 0 {
			params = t.Parameters
		}
		out = append(out, provider.Tool{
			Function: provider.ToolFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
			},
		})
	}
	return out
}

// ---- the worker ---------------------------------------------------------------

// chunkEnvelope is one stream delta published on chat.<session_id>: one
// {stream_id, seq, delta, done:false} per throttled chunk, then a terminal
// {stream_id, seq, done:true} envelope. stream_id is the ChatMessages id
// the turn fills; seq numbers the turn's envelopes from 1; delta is the
// text the chunk adds since the previous envelope.
type chunkEnvelope struct {
	StreamID string `json:"stream_id"`
	Seq      int    `json:"seq"`
	Delta    string `json:"delta,omitempty"`
	Done     bool   `json:"done"`
}

// publishChunk emits one envelope on chat.<session_id> addressed to the
// session owner (publish recipientID), so only that user's live
// subscriptions receive it. The turn handler verified the caller owns the
// session and stamped user_id itself; the recipient is that same owner,
// stamped server-side. Delivery is best-effort: a failed publish is
// logged and the turn runs on, with the ChatMessages row as the
// transcript truth.
func (s *server) publishChunk(ctx context.Context, sessionID, userID string, env chunkEnvelope) {
	if s.publish == nil {
		return
	}
	var out struct {
		Publish bool `json:"publish"`
	}
	err := s.publish(ctx,
		`mutation($type: String!, $payload: JSON, $recipientID: ID) { publish(type: $type, payload: $payload, recipientID: $recipientID) }`,
		map[string]any{"type": "chat." + sessionID, "payload": env, "recipientID": userID},
		&out)
	if err != nil {
		log.Printf("chat: turn %s: publish chunk %d: %v", env.StreamID, env.Seq, err)
	}
}

// runTurn streams one turn into the assistant row, which turn.start
// created streaming and returned before this ran. It ends with exactly
// one terminal update: done with the text, tool calls, token counts and
// cost, or error with the message. A cancelled turn writes nothing —
// chat.turn.stop already marked the row stopped.
//
// Beside the row, the worker publishes the turn's stream deltas on
// chat.<session_id> addressed to the session owner: one chunk envelope
// per throttled tick and one terminal envelope with the terminal write.
// The row stays the transcript truth; the channel is live progress.
func (s *server) runTurn(ctx context.Context, messageID, sessionID, userID, billingGroupID string, seat turnSeat, messages []provider.Message, tools []provider.Tool) {
	var lastWrite time.Time
	seq := 0
	lastSent := ""
	// onUpdate rewrites the row's in-place text at most every 300 ms.
	// The final write below always lands, so no text is ever lost to
	// the throttle. Each rewrite that advances the text also publishes
	// one chunk envelope on the same throttle.
	onUpdate := func(text, reasoning string) {
		if time.Since(lastWrite) < progressWriteInterval {
			return
		}
		lastWrite = time.Now()
		if err := s.store.UpdateProgress(s.rootCtx, messageID, text, reasoning); err != nil {
			log.Printf("chat: turn %s: progress write: %v", messageID, err)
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
		s.publishChunk(s.rootCtx, sessionID, userID, chunkEnvelope{
			StreamID: messageID,
			Seq:      seq,
			Delta:    delta,
		})
	}

	res, err := seat.provider.Chat(ctx, seat.model, messages, tools, sessionID, onUpdate)

	// Ownership decides who writes the terminal state. chat.turn.stop
	// takes the entry, cancels, and marks the row stopped itself; a
	// worker that lost the entry writes nothing, so a late failure can
	// never overwrite stopped with error (or done). The winner deletes
	// the entry, so exactly one terminal write lands.
	s.mu.Lock()
	_, owned := s.cancel[messageID]
	if owned {
		delete(s.cancel, messageID)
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
		if werr := s.store.FailMessage(s.rootCtx, messageID, msg); werr != nil {
			log.Printf("chat: turn %s: fail write: %v", messageID, werr)
		}
		seq++
		s.publishChunk(s.rootCtx, sessionID, userID, chunkEnvelope{StreamID: messageID, Seq: seq, Done: true})
		return
	}
	cost := priceCents(res.InputTokens, res.CachedInputTokens, res.OutputTokens, seat.seat)

	var toolCallsJSON string
	if len(res.ToolCalls) > 0 {
		raw, err := json.Marshal(res.ToolCalls)
		if err != nil {
			if werr := s.store.FailMessage(s.rootCtx, messageID, fmt.Sprintf("chat: encode tool calls: %v", err)); werr != nil {
				log.Printf("chat: turn %s: fail write: %v", messageID, werr)
			}
			seq++
			s.publishChunk(s.rootCtx, sessionID, userID, chunkEnvelope{StreamID: messageID, Seq: seq, Done: true})
			return
		}
		toolCallsJSON = string(raw)
	}

	if werr := s.store.FinishMessage(s.rootCtx, messageID, res.Content, res.Reasoning, toolCallsJSON, res.InputTokens, res.CachedInputTokens, res.OutputTokens, cost, res.FinishReason); werr != nil {
		log.Printf("chat: turn %s: finish write: %v", messageID, werr)
		return
	}
	seq++
	s.publishChunk(s.rootCtx, sessionID, userID, chunkEnvelope{StreamID: messageID, Seq: seq, Done: true})

	if cost > 0 {
		if werr := s.store.RecordAISpend(s.rootCtx, userID, billingGroupID, cost); werr != nil {
			log.Printf("chat: turn %s: report ai spend: %v", messageID, werr)
		}
	}
}

// priceCents prices a turn in USD cents from its token counts at the
// seat's prices, the same unit as the search plugin's
// LLM_*_PRICE_PER_MILLION:
//
//	(input - cached) x input price + cached x cached price + output x output price
//
// A zero cached price charges cached tokens at the input price, so a
// deployment that sets none records what it recorded before cached tokens
// were counted. A cached count above the input count is clamped to it.
// Zero input and output prices record no spend.
func priceCents(inputTokens, cachedInputTokens, outputTokens int, seat Seat) int {
	if seat.InputPricePerMillion <= 0 && seat.OutputPricePerMillion <= 0 {
		return 0
	}
	cached := min(max(cachedInputTokens, 0), inputTokens)
	cachedPrice := seat.CachedInputPricePerMillion
	if cachedPrice <= 0 {
		cachedPrice = seat.InputPricePerMillion
	}
	costUSD := (float64(inputTokens-cached)/1_000_000)*seat.InputPricePerMillion +
		(float64(cached)/1_000_000)*cachedPrice +
		(float64(outputTokens)/1_000_000)*seat.OutputPricePerMillion
	return int(math.Round(costUSD * 100))
}

// ---- chat.turn.stop ---------------------------------------------------------------

type turnStopRequest struct {
	MessageID string `json:"message_id"`
	// TicketID names the ticket the message_id's reply comment sits
	// on; empty keeps today's session path.
	TicketID string `json:"ticket_id"`
}

func (s *server) turnStop(ctx context.Context, body []byte) ([]byte, error) {
	var req turnStopRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.MessageID) == "" {
		return nil, fmt.Errorf("chat: message_id is required")
	}
	userID, _, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.TicketID) != "" {
		return s.turnStopTicket(ctx, req, userID)
	}

	msg, err := s.store.GetMessage(ctx, req.MessageID)
	if err != nil {
		return nil, err
	}
	if msg == nil || msg.UserID != userID {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "chat: message not found")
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

	// Leave the row stopped with the text so far: the worker's last
	// progress write stands, and the worker itself writes nothing more
	// once its context is cancelled.
	if err := s.store.StopMessage(ctx, req.MessageID); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"ok": true})
}

// ---- restart sweep -----------------------------------------------------------------

// interruptStreaming marks every row still streaming as error. It runs
// once at startup, for turns a restart orphaned mid-stream.
func (s *server) interruptStreaming(ctx context.Context) {
	n, err := s.store.InterruptStreaming(ctx)
	if err != nil {
		log.Printf("chat: restart sweep: %v", err)
		return
	}
	if n > 0 {
		log.Printf("chat: restart sweep: marked %d streaming row(s) error", n)
	}
}
