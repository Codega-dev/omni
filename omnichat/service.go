package omnichat

import (
	"context"
	"fmt"
	"sync"

	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/llmchat"
)

// Service is one chat tab's backend: it implements inputs.ChatService
// over one llmchat.Session bound to omni's /v1, with conversations
// stored through a Store. One Service per tab.
//
// **invariant:** the session's X-Omni-Conversation header names the
// current conversation, set when a conversation is created or
// opened and cleared on Reset. Respond creates a conversation on
// first use, publishes it to subscribers, and, when its context is
// cancelled, stops the saved turn.
type Service struct {
	cfg    Config
	store  *Store
	client *llmchat.Client
	sess   *llmchat.Session

	mu        sync.Mutex
	convID    string
	lastModel string
	subs      []func(id, title string)
	encoder   *uploadEncoder
}

// NewService returns a Service for cfg.
var _ inputs.ChatService = (*Service)(nil)

func NewService(cfg Config) *Service {
	client := llmchat.NewClient(cfg.base() + "/v1")
	client.SetBearer(cfg.Bearer)
	s := &Service{
		cfg:    cfg,
		store:  NewStore(cfg),
		client: client,
		sess:   llmchat.NewSession(client),
	}
	s.encoder = &uploadEncoder{cfg: cfg}
	s.sess.SetAttachmentEncoder(s.encoder)
	return s
}

// SetSystem sets the system prompt sent first on every request.
func (s *Service) SetSystem(text string) { s.sess.SetSystem(text) }

// SetTools sets the tool source offered to the model.
func (s *Service) SetTools(src llmchat.ToolSource) { s.sess.SetTools(src) }

// SetApprover sets the approver asked before NeedsApproval tool calls.
func (s *Service) SetApprover(a llmchat.Approver) { s.sess.SetApprover(a) }

// SetMaxSteps sets the round limit; 0 means llmchat.DefaultMaxSteps.
func (s *Service) SetMaxSteps(n int) { s.sess.SetMaxSteps(n) }

// SetDefaultModel sets the model used when a request carries none.
func (s *Service) SetDefaultModel(id string) { s.sess.SetDefaultModel(id) }

// ConversationID returns the current conversation's id, empty until
// one exists.
func (s *Service) ConversationID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.convID
}

// SubscribeConversationOpened registers fn to be called with the id
// and title when Respond creates a conversation. It returns an
// unsubscribe handle.
func (s *Service) SubscribeConversationOpened(fn func(id, title string)) func() {
	s.mu.Lock()
	s.subs = append(s.subs, fn)
	idx := len(s.subs) - 1
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if idx < len(s.subs) && s.subs[idx] != nil {
			s.subs[idx] = nil
		}
	}
}

func (s *Service) publishOpened(id, title string) {
	s.mu.Lock()
	subs := append([]func(id, title string){}, s.subs...)
	s.mu.Unlock()
	for _, fn := range subs {
		if fn != nil {
			fn(id, title)
		}
	}
}

// Open loads stored conversation id, primes the session with its
// messages, and returns the rows to show.
func (s *Service) Open(ctx context.Context, id string) ([]inputs.ChatMessage, error) {
	h, err := s.store.Load(ctx, id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.convID = id
	s.mu.Unlock()
	s.sess.SetHeader("X-Omni-Conversation", id)
	s.sess.SetMessages(h.Messages)
	return h.Rows, nil
}

// Reset forgets the conversation, so the next message starts a new
// one.
func (s *Service) Reset() {
	s.mu.Lock()
	s.convID = ""
	s.mu.Unlock()
	s.sess.SetHeader("X-Omni-Conversation", "")
	s.sess.Reset()
}

// Decide answers a server approval for proposalID on the current
// conversation: mci.chat.approve with the verdict, never remembered.
func (s *Service) Decide(ctx context.Context, proposalID string, allow bool) error {
	s.mu.Lock()
	id := s.convID
	s.mu.Unlock()
	if id == "" {
		return fmt.Errorf("omnichat: Decide with no conversation")
	}
	return pluginCall(ctx, s.cfg.Transport, "mci.chat.approve",
		map[string]any{
			"ticketId":   id,
			"proposalId": proposalID,
			"allow":      allow,
			"remember":   false,
		}, nil)
}

// Stop calls chat.conversation.stop for the current conversation;
// nil when there is none. For an mci/ model it calls mci.chat.stop
// instead, with the ticket id.
func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	id := s.convID
	s.mu.Unlock()
	if id == "" {
		return nil
	}
	if s.lastModelIsMCI() {
		return pluginCall(ctx, s.cfg.Transport, "mci.chat.stop",
			map[string]any{"ticketId": id}, nil)
	}
	return pluginCall(ctx, s.cfg.Transport, "chat.conversation.stop",
		map[string]any{"ticket_id": id}, nil)
}

func (s *Service) lastModelIsMCI() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return isMCIModel(s.lastModel)
}

// Respond answers req. With no conversation yet it creates one
// titled from the message's first line and publishes it. It sets
// the X-Omni-Conversation header and delegates to the session. When
// the context is cancelled it also calls Stop, so pressing Stop in
// the Chat stops the saved turn.
func (s *Service) Respond(ctx context.Context, req inputs.ChatRequest, sink func(inputs.ChatChunk)) error {
	s.mu.Lock()
	id := s.convID
	s.mu.Unlock()
	if id == "" {
		title := TitleOf(req.Text)
		created, err := s.store.Create(ctx, title)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.convID = created
		s.mu.Unlock()
		s.sess.SetHeader("X-Omni-Conversation", created)
		s.publishOpened(created, title)
		id = created
	}
	model := req.Context.Get(inputs.ChatContextModel)
	s.mu.Lock()
	s.lastModel = model
	s.mu.Unlock()
	// A request without a model falls back to the session default; the
	// watcher only needs to know whether the resolved model is mci/.
	// When unset here the session errors with "no model is chosen"
	// before any subscription would matter, so treat it as non-mci.
	if isMCIModel(model) {
		return s.respondMCI(ctx, req, sink, id, model)
	}
	err := s.sess.Respond(ctx, req, sink)
	if ctx.Err() != nil {
		// Best effort: stop the saved turn with a live context.
		_ = s.Stop(context.Background())
	}
	return err
}

func (s *Service) respondMCI(ctx context.Context, req inputs.ChatRequest, sink func(inputs.ChatChunk), convID, model string) error {
	w := newLiveWatcher(s.cfg, s.store, convID, model, sink)
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w.start(wctx)
	err := s.sess.Respond(ctx, req, w.intercept)
	cancel()
	if ctx.Err() != nil {
		_ = s.Stop(context.Background())
	}
	return err
}

// uploadEncoder uploads image attachments through Transport.Upload
// and sends them as omni-file:<file id>.
type uploadEncoder struct{ cfg Config }

func (e *uploadEncoder) EncodeAttachment(ctx context.Context, a inputs.ChatAttachment) (string, error) {
	if e.cfg.Transport == nil {
		return "", fmt.Errorf("omnichat: no Transport to upload attachment %s", a.Name)
	}
	id, err := e.cfg.Transport.Upload(ctx, a.Name, a.MIME, a.Data)
	if err != nil {
		return "", err
	}
	return "omni-file:" + id, nil
}
