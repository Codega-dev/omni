package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-chat/internal/provider"
	"example.com/omni/plugin"
)

// ---- fakes -------------------------------------------------------------------

type spendRow struct {
	userID  string
	groupID string
	amount  int
}

type fakeStore struct {
	mu             sync.Mutex
	spend          []spendRow
	requests       map[string]TurnRequest // request row id → row
	findRequests   int
	turnRequestErr error // fails FindTurnRequest and CreateTurnRequest
}

func newFakeStore() *fakeStore { return &fakeStore{} }

func (f *fakeStore) FindTurnRequest(_ context.Context, userID, digest string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findRequests++
	if f.turnRequestErr != nil {
		return "", f.turnRequestErr
	}
	for id, r := range f.requests {
		if r.UserID == userID && r.Digest == digest {
			return id, nil
		}
	}
	return "", nil
}

func (f *fakeStore) CreateTurnRequest(_ context.Context, r TurnRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.turnRequestErr != nil {
		return "", f.turnRequestErr
	}
	if f.requests == nil {
		f.requests = map[string]TurnRequest{}
	}
	id := fmt.Sprintf("r-%d", len(f.requests)+1)
	f.requests[id] = r
	return id, nil
}

func (f *fakeStore) RecordAISpend(_ context.Context, userID, groupID string, amount int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spend = append(f.spend, spendRow{userID: userID, groupID: groupID, amount: amount})
	return nil
}

type fakeProvider struct {
	mu      sync.Mutex
	result  provider.Result
	err     error
	release chan struct{}
	// script stages one turn as sequential (text, reasoning) updates,
	// pausing gap between them so each lands past the worker's
	// throttle; then the turn returns result/err.
	script [][2]string
	gap    time.Duration
	calls  int

	cancelled bool

	lastModel    string
	lastMessages []provider.Message
	lastTools    []provider.Tool
	lastSession  string
}

func (f *fakeProvider) Chat(ctx context.Context, model string, messages []provider.Message, tools []provider.Tool, sessionID string, onUpdate func(text, reasoning string)) (provider.Result, error) {
	f.mu.Lock()
	f.calls++
	f.lastModel, f.lastMessages, f.lastTools, f.lastSession = model, messages, tools, sessionID
	rel := f.release
	script := f.script
	gap := f.gap
	f.mu.Unlock()
	for _, u := range script {
		if onUpdate != nil {
			onUpdate(u[0], u[1])
		}
		if gap > 0 {
			select {
			case <-time.After(gap):
			case <-ctx.Done():
				f.mu.Lock()
				f.cancelled = true
				f.mu.Unlock()
				return provider.Result{}, ctx.Err()
			}
		}
	}
	if rel != nil {
		if onUpdate != nil {
			onUpdate("partial", "th")
		}
		select {
		case <-rel:
		case <-ctx.Done():
			f.mu.Lock()
			f.cancelled = true
			f.mu.Unlock()
			return provider.Result{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.result, f.err
}

// ---- helpers -------------------------------------------------------------------

var unlimited = plugin.Quota{MaxStorageBytes: -1, MaxAISpendCents: -1}

// fakeImages is a stub imageSource: data maps file id to bytes, err fails
// every fetch when set.
type fakeImages struct {
	mu       sync.Mutex
	data     map[string][]byte
	err      error
	calls    int
	lastUser string
	lastFile string
}

func (f *fakeImages) Fetch(_ context.Context, userID, fileID string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastUser, f.lastFile = userID, fileID
	if f.err != nil {
		return nil, f.err
	}
	return f.data[fileID], nil
}

func (f *fakeImages) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func humanCtx(userID, billingGroup string, uq, gq *plugin.Quota) context.Context {
	ctx := plugin.WithIdentity(context.Background(), plugin.Identity{
		Kind: "human", UserID: userID, Email: userID + "@example.com", BillingGroupID: billingGroup,
	})
	if uq != nil {
		ctx = plugin.WithQuota(ctx, *uq)
	}
	if gq != nil {
		ctx = plugin.WithGroupQuota(ctx, *gq)
	}
	return ctx
}

func testConfig() Config {
	return Config{
		Default: Seat{
			Model: "cfg-model", SessionHeader: "x-opencode-session",
			InputPricePerMillion: 2, OutputPricePerMillion: 4,
		},
		SystemPrompt: "cfg-sys", TurnTimeoutSecs: 600,
	}
}

func newTestServer(store *fakeStore, prov *fakeProvider, cfg Config) *server {
	return &server{store: store, provider: prov, cfg: cfg, rootCtx: context.Background()}
}

func codedCode(err error) string {
	var ce *plugin.CodedError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}

// ---- chat.models ------------------------------------------------------------------

func TestModels_ReturnsDefaultAndList(t *testing.T) {
	cfg := testConfig()
	cfg.Models = "a=Alpha,b"
	srv := newTestServer(newFakeStore(), &fakeProvider{}, cfg)
	raw, err := srv.models(context.Background(), nil)
	if err != nil {
		t.Fatalf("models: %v", err)
	}
	var out struct {
		Default string       `json:"default"`
		Models  []modelEntry `json:"models"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Default != "cfg-model" {
		t.Errorf("default = %q", out.Default)
	}
	if len(out.Models) != 2 || out.Models[0] != (modelEntry{ID: "a", Label: "Alpha"}) || out.Models[1] != (modelEntry{ID: "b", Label: "b"}) {
		t.Errorf("models = %+v", out.Models)
	}
}

// ---- turn.start refusals ----------------------------------------------------------------

func TestPriceCents(t *testing.T) {
	seat := Seat{InputPricePerMillion: 2, CachedInputPricePerMillion: 0.5, OutputPricePerMillion: 4}
	// 1M input, 0.5M output, no cache: $2 + $2 = 400 cents.
	without := priceCents(1_000_000, 0, 500_000, seat)
	if without != 400 {
		t.Errorf("uncached = %d, want 400", without)
	}
	// 0.8M of the 1M cached: 0.2M x $2 + 0.8M x $0.5 + 0.5M x $4 = $2.80.
	with := priceCents(1_000_000, 800_000, 500_000, seat)
	if with != 280 || with >= without {
		t.Errorf("cached = %d, want 280 (less than %d)", with, without)
	}

	noCachedPrice := seat
	noCachedPrice.CachedInputPricePerMillion = 0
	if got := priceCents(1_000_000, 800_000, 500_000, noCachedPrice); got != without {
		t.Errorf("zero cached price = %d, want today's %d", got, without)
	}

	if got := priceCents(1_000_000, 800_000, 500_000, Seat{CachedInputPricePerMillion: 1}); got != 0 {
		t.Errorf("unpriced = %d, want 0", got)
	}

	// 5M cached of 1M input clamps to 1M, all at the cached price: $0.50 + $2.
	if got := priceCents(1_000_000, 5_000_000, 500_000, seat); got != 250 {
		t.Errorf("over-cached = %d, want 250", got)
	}
}

// ---- seats and tiers ----------------------------------------------------------------------------

// strongConfig is testConfig with a strong seat on its own endpoint,
// model, header and prices.
func strongConfig() Config {
	cfg := testConfig()
	cfg.Models = "listed=Listed"
	cfg.Strong = Seat{
		Endpoint: "https://strong.example/v1", Model: "strong-model", SessionHeader: "x-strong-session",
		InputPricePerMillion: 10, CachedInputPricePerMillion: 1, OutputPricePerMillion: 20,
	}
	return cfg
}

func TestModels_ReportsTiers(t *testing.T) {
	decode := func(t *testing.T, srv *server) (map[string]json.RawMessage, []string) {
		t.Helper()
		raw, err := srv.models(context.Background(), nil)
		if err != nil {
			t.Fatalf("models: %v", err)
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		var tiers []string
		if err := json.Unmarshal(out["tiers"], &tiers); err != nil {
			t.Fatalf("tiers: %v", err)
		}
		return out, tiers
	}

	t.Run("configured", func(t *testing.T) {
		srv := newTestServer(newFakeStore(), &fakeProvider{}, strongConfig())
		srv.strong = &fakeProvider{}
		_, tiers := decode(t, srv)
		if len(tiers) != 1 || tiers[0] != "strong" {
			t.Errorf("tiers = %v, want [strong]", tiers)
		}
	})
	t.Run("not configured", func(t *testing.T) {
		srv := newTestServer(newFakeStore(), &fakeProvider{}, testConfig())
		out, tiers := decode(t, srv)
		if string(out["tiers"]) != "[]" {
			t.Errorf("tiers = %s, want []", out["tiers"])
		}
		if len(tiers) != 0 {
			t.Errorf("tiers = %v", tiers)
		}
	})
}

func TestModelsListsVision(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		srv := newTestServer(newFakeStore(), &fakeProvider{}, testConfig())
		raw, err := srv.models(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if string(out["vision"]) != "[]" {
			t.Errorf("vision = %s, want []", out["vision"])
		}
		if string(out["vision_tiers"]) != "[]" {
			t.Errorf("vision_tiers = %s, want []", out["vision_tiers"])
		}
	})
	t.Run("configured", func(t *testing.T) {
		cfg := strongConfig()
		cfg.VisionModels = []string{"strong-model"}
		srv := newTestServer(newFakeStore(), &fakeProvider{}, cfg)
		srv.strong = &fakeProvider{}
		raw, err := srv.models(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Vision      []string `json:"vision"`
			VisionTiers []string `json:"vision_tiers"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Vision) != 1 || out.Vision[0] != "strong-model" {
			t.Errorf("vision = %v, want [strong-model]", out.Vision)
		}
		if len(out.VisionTiers) != 1 || out.VisionTiers[0] != "strong" {
			t.Errorf("vision_tiers = %v, want [strong]", out.VisionTiers)
		}
	})
}

// ---- stream deltas ------------------------------------------------------------

// TestTurnStart_PublishesOrderedDeltasAndTerminal pins the live channel
// beside the row: one chunk envelope per throttled tick on
// chat.<session_id> addressed to the session owner, then a terminal
// envelope, while the row still lands done with the full text.
