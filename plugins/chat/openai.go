package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"example.com/omni/plugin"
)

// The chat.openai.* handlers serve omni's /v1 routes: they proxy to the
// seats' model servers as OpenAI-compatible endpoints, listing each
// server's models and forwarding completion requests with only the
// seat-level changes (model alias, reasoning effort, usage option).
// They write no ticket, comment or turn rows; the conversation value is
// used only for the session header.

var (
	// openaiModelCacheTTL is how long a server's /models answer is kept.
	openaiModelCacheTTL = 60 * time.Second
	// openaiNextWait bounds how long completions.next waits for new events.
	openaiNextWait = 20 * time.Second
	// openaiStreamIdle is how long a stream may go unpolled before the
	// upstream call is cancelled.
	openaiStreamIdle = 60 * time.Second
)

// openAIErrorBody is the OpenAI-shaped error payload.
type openAIErrorBody struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error"`
}

func openAIError(status int, message, typ, code string) []byte {
	var b openAIErrorBody
	b.Error.Message = message
	b.Error.Type = typ
	b.Error.Code = code
	reply, _ := json.Marshal(struct {
		Status int             `json:"status"`
		Body   openAIErrorBody `json:"body"`
	}{Status: status, Body: b})
	return reply
}

func openAIStatusBody(status int, body []byte) []byte {
	raw := json.RawMessage(body)
	if !json.Valid(raw) {
		s, _ := json.Marshal(string(body))
		raw = json.RawMessage(s)
	}
	reply, _ := json.Marshal(struct {
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}{Status: status, Body: raw})
	return reply
}

// ---- model lists -----------------------------------------------------------

type modelEntryRaw struct {
	raw json.RawMessage
	id  string
}

type modelListCache struct {
	fetchedAt time.Time
	entries   []modelEntryRaw
	failed    bool
}

type seatInfo struct {
	seat   Seat
	strong bool
}

func (s *server) seats() []seatInfo {
	out := []seatInfo{{seat: s.cfg.Default}}
	if s.cfg.StrongConfigured() {
		out = append(out, seatInfo{seat: s.cfg.Strong, strong: true})
	}
	return out
}

func (s *server) httpClient() *http.Client {
	return &http.Client{}
}

func (s *server) baseCtx() context.Context {
	if s.rootCtx != nil {
		return s.rootCtx
	}
	return context.Background()
}

// fetchSeatModels returns the cached or freshly fetched /models entries for
// one seat's endpoint, and whether the fetch failed. force bypasses the cache.
func (s *server) fetchSeatModels(ctx context.Context, seat Seat, force bool) ([]modelEntryRaw, bool) {
	endpoint := strings.TrimRight(strings.TrimSpace(seat.Endpoint), "/")
	if endpoint == "" {
		return nil, true
	}
	s.openaiMu.Lock()
	defer s.openaiMu.Unlock()
	if s.modelCache == nil {
		s.modelCache = map[string]*modelListCache{}
	}
	if !force {
		if c, ok := s.modelCache[endpoint]; ok && time.Since(c.fetchedAt) < openaiModelCacheTTL {
			return c.entries, c.failed
		}
	}
	entries, failed := s.fetchModelsUpstream(ctx, seat)
	s.modelCache[endpoint] = &modelListCache{fetchedAt: time.Now(), entries: entries, failed: failed}
	return entries, failed
}

func (s *server) fetchModelsUpstream(ctx context.Context, seat Seat) ([]modelEntryRaw, bool) {
	endpoint := strings.TrimRight(strings.TrimSpace(seat.Endpoint), "/")
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint+"/models", nil)
	if err != nil {
		return nil, true
	}
	if seat.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+seat.APIKey)
	}
	if s.cfg.UserAgent != "" {
		req.Header.Set("User-Agent", s.cfg.UserAgent)
	}
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return nil, true
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, true
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, true
	}
	var parsed struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, true
	}
	entries := make([]modelEntryRaw, 0, len(parsed.Data))
	for _, raw := range parsed.Data {
		var head struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &head)
		entries = append(entries, modelEntryRaw{raw: raw, id: head.ID})
	}
	return entries, false
}

func endpointHost(endpoint string) string {
	if u, err := url.Parse(strings.TrimSpace(endpoint)); err == nil && u.Host != "" {
		return u.Host
	}
	return ""
}

func fallbackEntry(id, name, host string) json.RawMessage {
	m := map[string]any{"id": id, "object": "model", "owned_by": host}
	if name != "" {
		m["name"] = name
	}
	b, _ := json.Marshal(m)
	return b
}

// modelLabels maps a model id to the label CHAT_MODELS gives it. An id
// listed without a label of its own has no entry.
func modelLabels(cfg Config) map[string]string {
	labels := map[string]string{}
	for _, e := range offeredModels(cfg) {
		if e.Label != e.ID {
			labels[e.ID] = e.Label
		}
	}
	return labels
}

// withName returns a server's model entry with its name set to the
// configured label, every other field as the server sent it. A server
// may list a model under an alias that says nothing about what runs
// there; the label in CHAT_MODELS is the operator's name for it. An
// empty label, or an entry that is not an object, is returned as is.
func withName(raw json.RawMessage, label string) json.RawMessage {
	if label == "" {
		return raw
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return raw
	}
	name, err := json.Marshal(label)
	if err != nil {
		return raw
	}
	fields["name"] = name
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}

func (s *server) allowedModelIDs() (map[string]bool, bool) {
	if strings.TrimSpace(s.cfg.Models) == "" {
		return nil, false
	}
	allowed := map[string]bool{}
	for _, e := range offeredModels(s.cfg) {
		allowed[e.ID] = true
	}
	if s.cfg.Default.Model != "" {
		allowed[s.cfg.Default.Model] = true
	}
	if s.cfg.Strong.Model != "" {
		allowed[s.cfg.Strong.Model] = true
	}
	return allowed, true
}

func (s *server) openAIModels(ctx context.Context, _ []byte) ([]byte, error) {
	if _, _, err := caller(ctx); err != nil {
		return openAIError(401, err.Error(), "authentication_error", "unauthenticated"), nil
	}
	allowed, filtering := s.allowedModelIDs()
	labels := modelLabels(s.cfg)
	var data []json.RawMessage
	seenEndpoints := map[string]bool{}
	for idx, si := range s.seats() {
		endpoint := strings.TrimRight(strings.TrimSpace(si.seat.Endpoint), "/")
		entries, failed := s.fetchSeatModels(s.baseCtx(), si.seat, false)
		if failed {
			host := endpointHost(si.seat.Endpoint)
			data = append(data, fallbackEntry(si.seat.Model, labels[si.seat.Model], host))
			if !si.strong {
				for _, e := range offeredModels(s.cfg) {
					if e.ID == si.seat.Model {
						continue
					}
					data = append(data, fallbackEntry(e.ID, e.Label, host))
				}
			}
			continue
		}
		if seenEndpoints[endpoint] {
			continue
		}
		seenEndpoints[endpoint] = true
		var seatData []json.RawMessage
		for _, e := range entries {
			if filtering && !allowed[e.id] {
				continue
			}
			seatData = append(seatData, withName(e.raw, labels[e.id]))
		}
		// The default server's configured model leads the list; its
		// other entries follow in the order the server gave.
		if idx == 0 && s.cfg.Default.Model != "" {
			for i, raw := range seatData {
				var head struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(raw, &head)
				if head.ID == s.cfg.Default.Model {
					if i > 0 {
						reordered := make([]json.RawMessage, 0, len(seatData))
						reordered = append(reordered, seatData[i])
						reordered = append(reordered, seatData[:i]...)
						reordered = append(reordered, seatData[i+1:]...)
						seatData = reordered
					}
					break
				}
			}
		}
		data = append(data, seatData...)
	}
	if data == nil {
		data = []json.RawMessage{}
	}
	body, _ := json.Marshal(struct {
		Object string            `json:"object"`
		Data   []json.RawMessage `json:"data"`
	}{Object: "list", Data: data})
	return openAIStatusBody(200, body), nil
}

// ---- routing ---------------------------------------------------------------

type routedSeat struct {
	seat   Seat
	strong bool
	entry  *modelEntryRaw // nil when the id was a seat model / alias
}

func (s *server) routeModel(model string, forceRefresh bool) (routedSeat, bool) {
	findEntry := func(si seatInfo, id string) *modelEntryRaw {
		entries, failed := s.fetchSeatModels(s.baseCtx(), si.seat, false)
		if failed {
			return nil
		}
		for i := range entries {
			if entries[i].id == id {
				e := entries[i]
				return &e
			}
		}
		return nil
	}
	if model == "default" {
		return routedSeat{seat: s.cfg.Default, entry: findEntry(seatInfo{seat: s.cfg.Default}, s.cfg.Default.Model)}, true
	}
	if model == s.cfg.Default.Model {
		return routedSeat{seat: s.cfg.Default, entry: findEntry(seatInfo{seat: s.cfg.Default}, model)}, true
	}
	if s.cfg.StrongConfigured() && model == s.cfg.Strong.Model {
		return routedSeat{seat: s.cfg.Strong, strong: true, entry: findEntry(seatInfo{seat: s.cfg.Strong, strong: true}, model)}, true
	}
	lookup := func(force bool) (routedSeat, bool) {
		for _, si := range s.seats() {
			entries, failed := s.fetchSeatModels(s.baseCtx(), si.seat, force)
			if failed {
				continue
			}
			for i := range entries {
				if entries[i].id == model {
					e := entries[i]
					return routedSeat{seat: si.seat, strong: si.strong, entry: &e}, true
				}
			}
		}
		return routedSeat{}, false
	}
	if r, ok := lookup(forceRefresh); ok {
		return r, true
	}
	if !forceRefresh {
		if r, ok := lookup(true); ok {
			return r, true
		}
	}
	return routedSeat{}, false
}

// ---- pricing ---------------------------------------------------------------

type modelCost struct {
	input, cached, output float64
	has                   bool
}

func costFromEntry(e *modelEntryRaw) modelCost {
	if e == nil {
		return modelCost{}
	}
	var parsed struct {
		Cost struct {
			Text struct {
				Input struct {
					Price float64 `json:"price"`
				} `json:"input"`
				Output struct {
					Price float64 `json:"price"`
				} `json:"output"`
			} `json:"text"`
			Input struct {
				Cache struct {
					Read float64 `json:"read"`
				} `json:"cache"`
			} `json:"input"`
		} `json:"cost"`
	}
	// The OpenCode Go shape puts cache.read under cost.text.input.cache.read.
	var alt struct {
		Cost struct {
			Text struct {
				Input struct {
					Price float64 `json:"price"`
					Cache struct {
						Read float64 `json:"read"`
					} `json:"cache"`
				} `json:"input"`
				Output struct {
					Price float64 `json:"price"`
				} `json:"output"`
			} `json:"text"`
		} `json:"cost"`
	}
	if err := json.Unmarshal(e.raw, &alt); err != nil {
		return modelCost{}
	}
	c := modelCost{input: alt.Cost.Text.Input.Price, cached: alt.Cost.Text.Input.Cache.Read, output: alt.Cost.Text.Output.Price}
	_ = parsed
	if c.input == 0 && c.cached == 0 && c.output == 0 {
		return modelCost{}
	}
	c.has = true
	return c
}

// priced is the seat with the prices of the model itself, where its server tells them.
func (r routedSeat) priced() Seat {
	seat := r.seat
	if c := costFromEntry(r.entry); c.has {
		seat.InputPricePerMillion, seat.CachedInputPricePerMillion, seat.OutputPricePerMillion = c.input, c.cached, c.output
	}
	return seat
}

func (s *server) recordOpenAISpend(userID, billingGroupID string, usage *usageInfo, r routedSeat) {
	if usage == nil || s.store == nil {
		return
	}
	seat := r.priced()
	cost := priceCents(usage.PromptTokens, usage.CachedTokens, usage.CompletionTokens, seat)
	if cost > 0 {
		if err := s.store.RecordAISpend(s.baseCtx(), userID, billingGroupID, cost); err != nil {
			log.Printf("chat: openai: report ai spend: %v", err)
		}
	}
}

type usageInfo struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	CachedTokens     int `json:"cached_tokens"`
}

func usageFromJSON(raw []byte) *usageInfo {
	var parsed struct {
		Usage *struct {
			PromptTokens        int `json:"prompt_tokens"`
			CompletionTokens    int `json:"completion_tokens"`
			PromptTokensDetails *struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Usage == nil {
		return nil
	}
	u := &usageInfo{PromptTokens: parsed.Usage.PromptTokens, CompletionTokens: parsed.Usage.CompletionTokens}
	if parsed.Usage.PromptTokensDetails != nil {
		u.CachedTokens = parsed.Usage.PromptTokensDetails.CachedTokens
	}
	return u
}

// ---- completions -----------------------------------------------------------

type completionsRequest struct {
	Request      json.RawMessage `json:"request"`
	Conversation string          `json:"conversation"`
}

func freshSessionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("session-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func (s *server) openAICompletions(ctx context.Context, body []byte) ([]byte, error) {
	userID, billingGroupID, err := caller(ctx)
	if err != nil {
		return openAIError(401, err.Error(), "authentication_error", "unauthenticated"), nil
	}
	if qerr := aiQuotaRefused(ctx); qerr != nil {
		code := plugin.CodeRateLimited
		if cerr, ok := qerr.(interface{ Code() string }); ok {
			code = cerr.Code()
		}
		_ = code
		return openAIError(429, qerr.Error(), "rate_limit_error", "quota_exceeded"), nil
	}
	var req completionsRequest
	if err := json.Unmarshal(body, &req); err != nil || len(req.Request) == 0 {
		return openAIError(400, "request is required", "invalid_request_error", "invalid_request"), nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(req.Request, &fields); err != nil {
		return openAIError(400, "request must be a JSON object", "invalid_request_error", "invalid_request"), nil
	}
	var model string
	if raw, ok := fields["model"]; ok {
		_ = json.Unmarshal(raw, &model)
	}
	if strings.TrimSpace(model) == "" {
		return openAIError(400, "model is required", "invalid_request_error", "invalid_request"), nil
	}
	stream := false
	if raw, ok := fields["stream"]; ok {
		_ = json.Unmarshal(raw, &stream)
	}
	routed, ok := s.routeModel(model, false)
	if !ok {
		return openAIError(404, fmt.Sprintf("model '%s' not found", model), "invalid_request_error", "model_not_found"), nil
	}
	// Mutate the client's body: model alias, reasoning effort, stream usage.
	upstreamModel := model
	if model == "default" {
		upstreamModel = routed.seat.Model
	}
	if upstreamModel != model {
		b, _ := json.Marshal(upstreamModel)
		fields["model"] = b
	}
	if _, has := fields["reasoning_effort"]; !has {
		if effort := routed.seat.ReasoningEffort; effort != "" && effort != "default" {
			b, _ := json.Marshal(effort)
			fields["reasoning_effort"] = b
		}
	}
	if stream {
		var opts map[string]any
		if raw, ok := fields["stream_options"]; ok {
			_ = json.Unmarshal(raw, &opts)
		}
		if opts == nil {
			opts = map[string]any{}
		}
		opts["include_usage"] = true
		b, _ := json.Marshal(opts)
		fields["stream_options"] = b
	}
	if req.Conversation != "" {
		conv, _ := json.Marshal(req.Conversation)
		fields["__conversation"] = conv
		saved, err := s.openAICompletionsSaved(ctx, fields, routed, upstreamModel, stream)
		if err != nil && err == errNoTicketStore {
			delete(fields, "__conversation")
			// fall through: no ticket store, conversation is a header only
		} else {
			return saved, err
		}
	} else {
		delete(fields, "__conversation")
	}
	s.resolveOmniFileInFields(ctx, fields, userID, routed, upstreamModel)
	upstreamBody, _ := json.Marshal(fields)
	sessionID := req.Conversation
	if sessionID == "" {
		sessionID = freshSessionID()
	}
	timeout := time.Duration(s.cfg.TurnTimeoutSecs) * time.Second
	if timeout <= 0 {
		timeout = 600 * time.Second
	}
	upCtx, cancel := context.WithTimeout(s.baseCtx(), timeout)
	httpReq, err := http.NewRequestWithContext(upCtx, http.MethodPost,
		strings.TrimRight(strings.TrimSpace(routed.seat.Endpoint), "/")+"/chat/completions", bytes.NewReader(upstreamBody))
	if err != nil {
		cancel()
		return openAIError(502, "failed to build upstream request", "server_error", "upstream_error"), nil
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if routed.seat.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+routed.seat.APIKey)
	}
	if s.cfg.UserAgent != "" {
		httpReq.Header.Set("User-Agent", s.cfg.UserAgent)
	}
	if routed.seat.SessionHeader != "" && sessionID != "" {
		httpReq.Header.Set(routed.seat.SessionHeader, sessionID)
	}
	resp, err := s.httpClient().Do(httpReq)
	if err != nil {
		cancel()
		return openAIError(502, "upstream request failed", "server_error", "upstream_error"), nil
	}
	if !stream {
		defer resp.Body.Close()
		defer cancel()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			s.recordOpenAISpend(userID, billingGroupID, usageFromJSON(raw), routed)
		}
		return openAIStatusBody(resp.StatusCode, raw), nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		cancel()
		return openAIStatusBody(resp.StatusCode, raw), nil
	}
	streamID := freshSessionID()
	st := &openAIStream{id: streamID, owner: userID, cancel: cancel, ctx: upCtx, lastPoll: time.Now()}
	st.cond = sync.NewCond(&st.mu)
	s.openaiMu.Lock()
	if s.streams == nil {
		s.streams = map[string]*openAIStream{}
	}
	s.streams[streamID] = st
	s.openaiMu.Unlock()
	s.startIdleWatchdog()
	go s.pumpStream(st, resp.Body, userID, billingGroupID, routed)
	reply, _ := json.Marshal(map[string]any{"status": 200, "stream_id": streamID})
	return reply, nil
}

func (s *server) pumpStream(st *openAIStream, body io.ReadCloser, userID, billingGroupID string, routed routedSeat) {
	defer body.Close()
	defer st.finish()
	defer st.cancel()
	var lastUsage *usageInfo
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
		if u := usageFromJSON([]byte(payload)); u != nil {
			lastUsage = u
		}
		st.append(payload)
	}
	if err := sc.Err(); err != nil {
		if st.ctx.Err() != nil {
			// Cancelled (idle, cancel, or turn timeout): end quietly.
		} else {
			st.appendError(fmt.Sprintf("upstream stream failed: %v", err))
		}
	}
	if lastUsage != nil {
		s.recordOpenAISpend(userID, billingGroupID, lastUsage, routed)
	}
}

// ---- streams ---------------------------------------------------------------

type openAIStream struct {
	id       string
	owner    string
	cancel   context.CancelFunc
	ctx      context.Context
	mu       sync.Mutex
	cond     *sync.Cond
	events   []string // events[base..] are numbers base+1..nextSeq
	base     int
	nextSeq  int
	done     bool
	lastPoll time.Time
	saved    bool // a conversation turn: cancel/idle end only the stream
}

func (st *openAIStream) append(payload string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.nextSeq++
	st.events = append(st.events, payload)
	st.cond.Broadcast()
}

func (st *openAIStream) appendError(message string) {
	var b openAIErrorBody
	b.Error.Message = message
	b.Error.Type = "server_error"
	b.Error.Code = "upstream_error"
	raw, _ := json.Marshal(b)
	st.append(string(raw))
}

// fail gives the stream of a turn that failed err as its last event. A turn that was
// stopped, or a nil stream, has nobody to tell.
func (st *openAIStream) fail(ctx context.Context, err error) {
	if st == nil {
		return
	}
	if ctx.Err() != context.Canceled {
		st.appendError(err.Error())
	}
}

func (st *openAIStream) finish() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.done = true
	st.cond.Broadcast()
}

func (s *server) lookupStream(id, userID string) *openAIStream {
	s.openaiMu.Lock()
	defer s.openaiMu.Unlock()
	st, ok := s.streams[id]
	if !ok || st.owner != userID {
		return nil
	}
	return st
}

func (s *server) removeStream(id string) {
	s.openaiMu.Lock()
	if s.streams != nil {
		delete(s.streams, id)
	}
	s.openaiMu.Unlock()
}

func (s *server) openAICompletionsNext(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		StreamID string `json:"stream_id"`
		After    int    `json:"after"`
	}
	_ = json.Unmarshal(body, &req)
	userID := ""
	if id, ok := plugin.IdentityFromContext(ctx); ok {
		userID = id.UserID
	}
	st := s.lookupStream(req.StreamID, userID)
	if st == nil {
		reply, _ := json.Marshal(map[string]any{"events": []string{}, "next": req.After, "done": true})
		return reply, nil
	}
	deadline := time.Now().Add(openaiNextWait)
	st.mu.Lock()
	st.lastPoll = time.Now()
	if req.After < st.base {
		req.After = st.base
	}
	// One timer for the whole wait: a single goroutine broadcasts once
	// when it fires, and exits via timerDone if we return early.
	timer := time.NewTimer(time.Until(deadline))
	timerDone := make(chan struct{})
	go func() {
		select {
		case <-timer.C:
			st.cond.Broadcast()
		case <-timerDone:
		}
	}()
	for st.nextSeq <= req.After && !st.done && time.Now().Before(deadline) {
		st.cond.Wait()
		if req.After < st.base {
			req.After = st.base
		}
	}
	timer.Stop()
	close(timerDone)
	ev := []string{}
	for i := req.After; i < st.nextSeq; i++ {
		ev = append(ev, st.events[i-st.base])
	}
	if st.nextSeq > st.base {
		st.events = append([]string{}, st.events[st.nextSeq-st.base:]...)
		st.base = st.nextSeq
	}
	next := st.nextSeq
	if next < req.After {
		next = req.After
	}
	done := st.done
	st.mu.Unlock()
	if done {
		s.removeStream(req.StreamID)
	}
	reply, _ := json.Marshal(map[string]any{"events": ev, "next": next, "done": done})
	return reply, nil
}

func (s *server) openAICompletionsCancel(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		StreamID string `json:"stream_id"`
	}
	_ = json.Unmarshal(body, &req)
	userID := ""
	if id, ok := plugin.IdentityFromContext(ctx); ok {
		userID = id.UserID
	}
	if st := s.lookupStream(req.StreamID, userID); st != nil {
		if !st.saved {
			st.cancel()
		}
		s.removeStream(req.StreamID)
	}
	return []byte("{}"), nil
}

// idleWatchdog cancels streams unpolled for openaiStreamIdle. Started
// lazily from openAICompletions when the first stream is created.
func (s *server) startIdleWatchdog() {
	s.openaiMu.Lock()
	if s.idleWatchdogStarted {
		s.openaiMu.Unlock()
		return
	}
	s.idleWatchdogStarted = true
	s.openaiMu.Unlock()
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for range ticker.C {
			s.openaiMu.Lock()
			var idle []*openAIStream
			var finished []string
			for _, st := range s.streams {
				st.mu.Lock()
				last := st.lastPoll
				done := st.done
				st.mu.Unlock()
				if done {
					finished = append(finished, st.id)
				} else if time.Since(last) >= openaiStreamIdle {
					idle = append(idle, st)
				}
			}
			s.openaiMu.Unlock()
			for _, id := range finished {
				s.removeStream(id)
			}
			for _, st := range idle {
				if !st.saved {
					st.cancel()
				}
				s.removeStream(st.id)
			}
		}
	}()
}
