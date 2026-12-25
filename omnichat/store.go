package omnichat

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/llmchat"
)

// Conversation is one chat conversation as the lists show it: a
// Conversations ticket. OpenScope and TabOrder say where a client
// has it open as a tab; empty scope means not open.
type Conversation struct {
	ID        string
	Title     string
	OpenScope string
	TabOrder  int
}

// History is one stored conversation, in the two shapes its
// consumers need. Messages is the conversation as the model must be
// sent it: user, assistant (with its tool calls) and tool messages,
// in thread order. Rows is what the Chat shows: person, assistant,
// thinking and tool rows in thread order, a tool row's
// Meta["status"] from its outcome.
type History struct {
	Messages []Message
	Rows     []ChatMessage
}

// Message is one conversation turn as sent to and received from the
// model: an alias for llmchat.Message.
type Message = llmchat.Message

// ChatMessage is one transcript row as the Chat shows it: an alias
// for inputs.ChatMessage.
type ChatMessage = inputs.ChatMessage

// Store reads and writes a person's conversations over a Transport.
// The zero value is not usable; use NewStore.
//
// **invariant:** the first List in one process for one person runs
// chat.conversations.import once and waits for it, shared across
// every Store built from the same Config (importedPersons).
type Store struct {
	cfg      Config
	imported *importOnce
}

// importOnce guards the one-time import per person, keyed by the
// person's bearer so two people on one Config value never share it.
type importOnce struct {
	mu sync.Mutex
	// done tracks import completion per bearer.
	done map[string]bool
}

func (o *importOnce) once(bearer string, fn func() error) error {
	o.mu.Lock()
	if o.done[bearer] {
		o.mu.Unlock()
		return nil
	}
	o.mu.Unlock()
	if err := fn(); err != nil {
		return err
	}
	o.mu.Lock()
	o.done[bearer] = true
	o.mu.Unlock()
	return nil
}

// NewStore returns a Store for cfg. Stores built from equal Config
// values share the one-time import.
func NewStore(cfg Config) *Store {
	return &Store{cfg: cfg, imported: sharedImport()}
}

var (
	importMu     sync.Mutex
	importShared *importOnce
)

func sharedImport() *importOnce {
	importMu.Lock()
	defer importMu.Unlock()
	if importShared == nil {
		importShared = &importOnce{done: map[string]bool{}}
	}
	return importShared
}

// Create files a new conversation titled title through
// chat.conversation.create and returns its id.
func (s *Store) Create(ctx context.Context, title string) (string, error) {
	var out struct {
		TicketID string `json:"ticket_id"`
	}
	if err := pluginCall(ctx, s.cfg.Transport, "chat.conversation.create",
		map[string]any{"title": title}, &out); err != nil {
		return "", err
	}
	if out.TicketID == "" {
		return "", fmt.Errorf("omnichat: chat.conversation.create: no ticket_id in reply")
	}
	return out.TicketID, nil
}

// List returns the person's ten most recently updated conversations
// that are not archived, newest first. The first call in one process
// imports the old chat sessions first.
func (s *Store) List(ctx context.Context) ([]Conversation, error) {
	if err := s.importOnce(ctx); err != nil {
		return nil, err
	}
	var out struct {
		Rows []ticketRow `json:"tickets"`
	}
	// Conversations are the conversations-kind tickets whose state
	// is not archived. The workflow state's name is resolved through
	// workflowStates by stateId; stateId _neq is not available for
	// the archived lookup, so filter on the state name below.
	q := `query($k: String!) { tickets(filter: {kind: {_eq: $k}}, orderBy: [{field: UPDATED_AT, direction: DESC}], limit: 10) { id title stateId openScope tabOrder } }`
	if err := s.cfg.Transport.Query(ctx, q, map[string]any{"k": "conversations"}, &out); err != nil {
		return nil, fmt.Errorf("omnichat: list conversations: %w", err)
	}
	archived := map[string]bool{}
	// Resolve which states are archived for the kind.
	var states struct {
		Rows []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"workflowStates"`
	}
	if err := s.cfg.Transport.Query(ctx,
		`query($k: String!) { workflowStates(filter: {ticketKind: {_eq: $k}}) { id name } }`,
		map[string]any{"k": "conversations"}, &states); err != nil {
		return nil, fmt.Errorf("omnichat: list conversation states: %w", err)
	}
	for _, st := range states.Rows {
		if st.Name == "archived" {
			archived[st.ID] = true
		}
	}
	var convs []Conversation
	for _, r := range out.Rows {
		if archived[r.StateID] {
			continue
		}
		convs = append(convs, conversationFromRow(r))
	}
	// The query already orders newest first; keep that order.
	return convs, nil
}

// ListOpen returns the conversations open in scope, in tab order.
func (s *Store) ListOpen(ctx context.Context, scope string) ([]Conversation, error) {
	var out struct {
		Rows []ticketRow `json:"tickets"`
	}
	q := `query($k: String!, $s: String!) { tickets(filter: {kind: {_eq: $k}, openScope: {_eq: $s}}, orderBy: [{field: TAB_ORDER, direction: ASC}]) { id title stateId openScope tabOrder } }`
	if err := s.cfg.Transport.Query(ctx, q, map[string]any{"k": "conversations", "s": scope}, &out); err != nil {
		return nil, fmt.Errorf("omnichat: list open conversations: %w", err)
	}
	convs := make([]Conversation, 0, len(out.Rows))
	for _, r := range out.Rows {
		convs = append(convs, conversationFromRow(r))
	}
	sort.SliceStable(convs, func(i, j int) bool { return convs[i].TabOrder < convs[j].TabOrder })
	return convs, nil
}

// SetOpen marks conversation id open in scope at position order.
// An empty scope closes it.
func (s *Store) SetOpen(ctx context.Context, id, scope string, order int) error {
	in := map[string]any{"openScope": scope, "tabOrder": order}
	var out struct {
		Update struct {
			ID string `json:"id"`
		} `json:"updateConversations"`
	}
	if err := s.cfg.Transport.Query(ctx,
		`mutation($id: ID!, $in: ConversationsUpdateInput!) { updateConversations(id: $id, input: $in) { id } }`,
		map[string]any{"id": id, "in": in}, &out); err != nil {
		return fmt.Errorf("omnichat: set open: %w", err)
	}
	return nil
}

// Rename sets conversation id's title.
func (s *Store) Rename(ctx context.Context, id, title string) error {
	var out struct {
		Update struct {
			ID string `json:"id"`
		} `json:"updateConversations"`
	}
	if err := s.cfg.Transport.Query(ctx,
		`mutation($id: ID!, $in: ConversationsUpdateInput!) { updateConversations(id: $id, input: $in) { id } }`,
		map[string]any{"id": id, "in": map[string]any{"title": title}}, &out); err != nil {
		return fmt.Errorf("omnichat: rename conversation: %w", err)
	}
	return nil
}

// Archive moves conversation id to the archived state. It is
// refused while a turn is streaming, with an error saying to stop
// the reply first.
func (s *Store) Archive(ctx context.Context, id string) error {
	// Refuse while a turn is streaming.
	var turns struct {
		Rows []struct {
			Status string `json:"status"`
		} `json:"ticketCommentTurns"`
	}
	if err := s.cfg.Transport.Query(ctx,
		`query($t: UUID!) { ticketCommentTurns(filter: {ticketId: {_eq: $t}}) { status } }`,
		map[string]any{"t": id}, &turns); err != nil {
		return fmt.Errorf("omnichat: archive conversation: %w", err)
	}
	for _, r := range turns.Rows {
		if r.Status == "streaming" {
			return fmt.Errorf("omnichat: conversation %s has a reply running; stop the reply first", id)
		}
	}
	stateID, err := s.stateID(ctx, "archived")
	if err != nil {
		return err
	}
	var out struct {
		Update struct {
			ID string `json:"id"`
		} `json:"updateConversations"`
	}
	if err := s.cfg.Transport.Query(ctx,
		`mutation($id: ID!, $in: ConversationsUpdateInput!) { updateConversations(id: $id, input: $in) { id } }`,
		map[string]any{"id": id, "in": map[string]any{"stateId": stateID}}, &out); err != nil {
		return fmt.Errorf("omnichat: archive conversation: %w", err)
	}
	return nil
}

func (s *Store) stateID(ctx context.Context, name string) (string, error) {
	var out struct {
		Rows []struct {
			ID string `json:"id"`
		} `json:"workflowStates"`
	}
	if err := s.cfg.Transport.Query(ctx,
		`query($k: String!, $n: String!) { workflowStates(filter: {ticketKind: {_eq: $k}, name: {_eq: $n}}) { id } }`,
		map[string]any{"k": "conversations", "n": name}, &out); err != nil {
		return "", fmt.Errorf("omnichat: resolve state %s: %w", name, err)
	}
	if len(out.Rows) == 0 {
		return "", fmt.Errorf("omnichat: no %s state for conversations", name)
	}
	return out.Rows[0].ID, nil
}

func (s *Store) importOnce(ctx context.Context) error {
	return s.imported.once(s.cfg.Bearer, func() error {
		return pluginCall(ctx, s.cfg.Transport, "chat.conversations.import", map[string]any{}, nil)
	})
}

type ticketRow struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	StateID   string `json:"stateId"`
	OpenScope string `json:"openScope"`
	TabOrder  int    `json:"tabOrder"`
}

func conversationFromRow(r ticketRow) Conversation {
	return Conversation{ID: r.ID, Title: r.Title, OpenScope: r.OpenScope, TabOrder: r.TabOrder}
}
