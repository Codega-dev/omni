package main

import (
	"context"
	"encoding/json"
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

// interruptedByRestart is the error text a restart sweep stamps on rows
// still streaming from before the restart.
const interruptedByRestart = "interrupted by a restart"

// server holds the shared components every handler uses.
//
// **invariant:** rootCtx outlives every request context, so a turn a
// handler starts and does not wait for is not cancelled when the handler
// returns.
//
// **invariant:** strong is nil unless cfg.StrongConfigured.
type server struct {
	store Store
	// tickets is the ticket path's persistence: the Conversations
	// ticket, its comment thread, the turn rows and the attachments.
	// Nil when a test fakes only the request-row store; ticket handlers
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
// unknown or not configured is not reported.
func (s *server) resolveSeat(tier, model string) (turnSeat, bool) {
	tier = strings.TrimSpace(tier)
	model = strings.TrimSpace(model)
	switch tier {
	case "":
		if model == "" {
			model = s.cfg.Default.Model
		}
		if !s.offersModel(model) {
			return turnSeat{}, false
		}
		return turnSeat{provider: s.provider, model: model, seat: s.cfg.Default}, true
	case tierStrong:
		if s.strong == nil || !s.cfg.StrongConfigured() || model != "" {
			return turnSeat{}, false
		}
		return turnSeat{provider: s.strong, model: s.cfg.Strong.Model, seat: s.cfg.Strong, tier: tierStrong}, true
	default:
		return turnSeat{}, false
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
// every tier a client may ask whether a seat is configured for. tiers is
// always an array, [] when the deployment has none.
func (s *server) models(_ context.Context, _ []byte) ([]byte, error) {
	tiers := []string{}
	for _, tier := range knownTiers {
		if _, ok := s.resolveSeat(tier, ""); ok {
			tiers = append(tiers, tier)
		}
	}
	vision := s.cfg.VisionModels
	if vision == nil {
		vision = []string{}
	}
	visionTiers := []string{}
	for _, tier := range tiers {
		if seat, ok := s.resolveSeat(tier, ""); ok && s.cfg.TakesImages(seat.model) {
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

// ---- the worker ---------------------------------------------------------------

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
