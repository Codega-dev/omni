package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni/plugin"
)

type fakeUpstream struct {
	mux *http.ServeMux
	srv *httptest.Server

	mu         sync.Mutex
	modelHits  int
	compHits   int
	lastAuth   string
	lastBody   []byte
	lastHeader map[string]string
}

func newFakeUpstream(t *testing.T, modelsBody string, modelsStatus int, compHandler http.HandlerFunc) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{mux: http.NewServeMux()}
	f.mux.HandleFunc("/models", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.modelHits++
		f.mu.Unlock()
		if modelsStatus != 200 {
			w.WriteHeader(modelsStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(modelsBody))
	})
	f.mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, 0, 1024)
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			body = append(body, buf[:n]...)
			if err != nil {
				break
			}
		}
		f.mu.Lock()
		f.compHits++
		f.lastAuth = r.Header.Get("Authorization")
		f.lastBody = body
		f.lastHeader = map[string]string{}
		for k, vs := range r.Header {
			if len(vs) > 0 {
				f.lastHeader[k] = vs[0]
			}
		}
		f.mu.Unlock()
		if compHandler != nil {
			compHandler(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","model":"m","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":2}}}`))
	})
	f.srv = httptest.NewServer(f.mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeUpstream) hits() (models, comps int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.modelHits, f.compHits
}

func (f *fakeUpstream) last() (auth string, body []byte, hdr map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastAuth, f.lastBody, f.lastHeader
}

func openAICtx(user string) context.Context {
	return humanCtx(user, "g1", &unlimited, &unlimited)
}

func decodeStatusBody(t *testing.T, raw []byte) (int, json.RawMessage) {
	t.Helper()
	var env struct {
		Status   int             `json:"status"`
		Body     json.RawMessage `json:"body"`
		StreamID string          `json:"stream_id"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode reply: %v (%s)", err, raw)
	}
	return env.Status, env.Body
}

func TestOpenAIModels_BothServersUnchangedAndFiltered(t *testing.T) {
	d := newFakeUpstream(t, `{"object":"list","data":[{"id":"d-1","object":"model","owned_by":"d","name":"D One","extra":1},{"id":"d-2","object":"model","owned_by":"d"},{"id":"d-3","object":"model","owned_by":"d"}]}`, 200, nil)
	s := newFakeUpstream(t, `{"object":"list","data":[{"id":"s-1","object":"model","owned_by":"s","name":"S One"},{"id":"s-2","object":"model","owned_by":"s"},{"id":"s-3","object":"model","owned_by":"s"}]}`, 200, nil)
	cfg := Config{
		Default:         Seat{Endpoint: d.srv.URL, Model: "d-1", APIKey: "dk"},
		Strong:          Seat{Endpoint: s.srv.URL, Model: "s-1", APIKey: "sk"},
		TurnTimeoutSecs: 10, UserAgent: "test-ua",
	}
	srv := &server{store: newFakeStore(), cfg: cfg, rootCtx: context.Background()}
	raw, err := srv.openAIModels(openAICtx("u1"), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	status, body := decodeStatusBody(t, raw)
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	var list struct {
		Object string            `json:"object"`
		Data   []json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal(body, &list)
	if len(list.Data) != 6 {
		t.Fatalf("got %d entries: %s", len(list.Data), body)
	}
	if !strings.Contains(string(list.Data[0]), `"extra":1`) || !strings.Contains(string(list.Data[0]), `"name":"D One"`) {
		t.Errorf("first entry not passed through: %s", list.Data[0])
	}

	// With CHAT_MODELS set, only named ids plus the two seat models.
	cfg.Models = "d-2=D Two,s-2=S Two"
	srv.cfg = cfg
	raw, err = srv.openAIModels(openAICtx("u1"), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_, body = decodeStatusBody(t, raw)
	_ = json.Unmarshal(body, &list)
	if len(list.Data) != 4 {
		t.Fatalf("filtered: got %d entries: %s", len(list.Data), body)
	}
	ids := []string{}
	for _, e := range list.Data {
		var h struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(e, &h)
		ids = append(ids, h.ID)
	}
	for _, want := range []string{"d-1", "d-2", "s-1", "s-2"} {
		found := false
		for _, id := range ids {
			if id == want {
				found = true
			}
		}
		if !found {
			t.Errorf("filtered list missing %s: %v", want, ids)
		}
	}
	for _, drop := range []string{"d-3", "s-3"} {
		for _, id := range ids {
			if id == drop {
				t.Errorf("filtered list should drop %s: %v", drop, ids)
			}
		}
	}
}

func modelIDs(t *testing.T, raw []byte) []string {
	t.Helper()
	_, body := decodeStatusBody(t, raw)
	var list struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	ids := make([]string, 0, len(list.Data))
	for _, e := range list.Data {
		var h struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(e, &h)
		ids = append(ids, h.ID)
	}
	return ids
}

// TestOpenAIModels_ConfiguredLabelIsTheName: a label in CHAT_MODELS is
// the name clients show, whether the server answers (with or without a
// name of its own) or not. The entry's other fields stay, and an id
// listed without a label keeps the server's name.
func TestOpenAIModels_ConfiguredLabelIsTheName(t *testing.T) {
	type entry struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Extra int    `json:"extra"`
	}
	list := func(endpoint string) map[string]entry {
		t.Helper()
		srv := &server{store: newFakeStore(), rootCtx: context.Background(), cfg: Config{
			Default:         Seat{Endpoint: endpoint, Model: "alias"},
			Models:          "alias=Real Name (local),named=Ours,plain",
			TurnTimeoutSecs: 10,
		}}
		raw, err := srv.openAIModels(openAICtx("u1"), []byte(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		_, body := decodeStatusBody(t, raw)
		var got struct {
			Data []entry `json:"data"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("decode: %v (%s)", err, body)
		}
		out := map[string]entry{}
		for _, e := range got.Data {
			out[e.ID] = e
		}
		return out
	}
	up := newFakeUpstream(t, `{"object":"list","data":[{"id":"alias","extra":7},{"id":"named","name":"Theirs"},{"id":"plain","name":"Server Name"}]}`, 200, nil)
	got := list(up.srv.URL)
	for id, want := range map[string]entry{
		"alias": {ID: "alias", Name: "Real Name (local)", Extra: 7},
		"named": {ID: "named", Name: "Ours"},
		"plain": {ID: "plain", Name: "Server Name"},
	} {
		if got[id] != want {
			t.Errorf("%s = %+v, want %+v", id, got[id], want)
		}
	}
	down := newFakeUpstream(t, `{}`, 500, nil)
	if got := list(down.srv.URL)["alias"].Name; got != "Real Name (local)" {
		t.Errorf("name with the server down = %q, want the configured label", got)
	}
}

func TestOpenAIModels_DefaultModelFirst(t *testing.T) {
	d := newFakeUpstream(t, `{"object":"list","data":[{"id":"b","object":"model"},{"id":"a","object":"model"},{"id":"c","object":"model"}]}`, 200, nil)
	s := newFakeUpstream(t, `{"object":"list","data":[{"id":"x","object":"model"},{"id":"y","object":"model"}]}`, 200, nil)
	cfg := Config{
		Default:         Seat{Endpoint: d.srv.URL, Model: "a"},
		Strong:          Seat{Endpoint: s.srv.URL, Model: "x"},
		TurnTimeoutSecs: 10,
	}
	srv := &server{store: newFakeStore(), cfg: cfg, rootCtx: context.Background()}
	raw, err := srv.openAIModels(openAICtx("u1"), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := modelIDs(t, raw), []string{"a", "b", "c", "x", "y"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ids = %v, want %v", got, want)
	}
	// Filtered: the two configured models are admitted and the default
	// stays first.
	cfg.Models = "b,x"
	srv.cfg = cfg
	raw, err = srv.openAIModels(openAICtx("u1"), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := modelIDs(t, raw), []string{"a", "b", "x"}; !reflect.DeepEqual(got, want) {
		t.Errorf("filtered ids = %v, want %v", got, want)
	}
}

func TestOpenAICompletions_StrongIsModelNotFound(t *testing.T) {
	d := newFakeUpstream(t, `{"object":"list","data":[{"id":"d-1","object":"model"}]}`, 200, nil)
	s := newFakeUpstream(t, `{"object":"list","data":[{"id":"s-1","object":"model"}]}`, 200, nil)
	cfg := Config{
		Default:         Seat{Endpoint: d.srv.URL, Model: "d-1"},
		Strong:          Seat{Endpoint: s.srv.URL, Model: "s-1"},
		TurnTimeoutSecs: 10,
	}
	srv := &server{store: newFakeStore(), cfg: cfg, rootCtx: context.Background()}
	body, _ := json.Marshal(map[string]any{
		"request": map[string]any{"model": "strong", "messages": []any{}},
	})
	raw, err := srv.openAICompletions(openAICtx("u1"), body)
	if err != nil {
		t.Fatal(err)
	}
	status, b := decodeStatusBody(t, raw)
	if status != 404 || !strings.Contains(string(b), `"code":"model_not_found"`) ||
		!strings.Contains(string(b), `model 'strong' not found`) {
		t.Errorf("strong: status %d body %s", status, b)
	}
}

func TestOpenAIModels_FallbackAndCache(t *testing.T) {
	d := newFakeUpstream(t, ``, 500, nil)
	cfg := Config{
		Default:         Seat{Endpoint: d.srv.URL, Model: "d-model", APIKey: "dk"},
		Models:          "d-model=D Model,other=Other",
		TurnTimeoutSecs: 10,
	}
	srv := &server{store: newFakeStore(), cfg: cfg, rootCtx: context.Background()}
	raw, _ := srv.openAIModels(openAICtx("u1"), []byte(`{}`))
	_, body := decodeStatusBody(t, raw)
	var list struct {
		Data []json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal(body, &list)
	if len(list.Data) != 2 {
		t.Fatalf("fallback got %d: %s", len(list.Data), body)
	}
	var first struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	_ = json.Unmarshal(list.Data[0], &first)
	if first.ID != "d-model" || first.Object != "model" || first.OwnedBy != strings.TrimPrefix(d.srv.URL, "http://") {
		t.Errorf("fallback entry = %+v", first)
	}
	var second struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	_ = json.Unmarshal(list.Data[1], &second)
	if second.ID != "other" || second.Name != "Other" {
		t.Errorf("fallback CHAT_MODELS entry = %+v", second)
	}
	_, err := srv.openAIModels(openAICtx("u1"), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if hits, _ := d.hits(); hits != 1 {
		t.Errorf("models hits = %d, want 1 (cached)", hits)
	}
}

func TestOpenAICompletions_RoutingAndAliases(t *testing.T) {
	d := newFakeUpstream(t, `{"object":"list","data":[{"id":"d-1","object":"model"}]}`, 200, nil)
	s := newFakeUpstream(t, `{"object":"list","data":[{"id":"s-only","object":"model"}]}`, 200, nil)
	cfg := Config{
		Default:         Seat{Endpoint: d.srv.URL, Model: "d-1", APIKey: "dk", SessionHeader: "x-sess"},
		Strong:          Seat{Endpoint: s.srv.URL, Model: "s-model", APIKey: "sk", SessionHeader: "x-sess"},
		TurnTimeoutSecs: 10,
	}
	srv := &server{store: newFakeStore(), cfg: cfg, rootCtx: context.Background()}
	call := func(model, conv string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"request":      map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "hi"}}},
			"conversation": conv,
		})
		raw, err := srv.openAICompletions(openAICtx("u1"), body)
		if err != nil {
			t.Fatal(err)
		}
		if status, _ := decodeStatusBody(t, raw); status != 200 {
			t.Fatalf("model %s: status %d: %s", model, status, raw)
		}
	}
	call("s-only", "conv-1")
	if auth, _, hdr := s.last(); auth != "Bearer sk" || hdr["X-Sess"] != "conv-1" {
		t.Errorf("strong-only: auth=%q hdr=%v", auth, hdr)
	}
	call("default", "")
	if _, body, _ := d.last(); !strings.Contains(string(body), `"model":"d-1"`) {
		t.Errorf("default alias body: %s", body)
	}
}

func TestOpenAICompletions_BodyChanges(t *testing.T) {
	var got []byte
	var mu sync.Mutex
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 0, 1024)
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			b = append(b, buf[:n]...)
			if err != nil {
				break
			}
		}
		mu.Lock()
		got = b
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer up.Close()
	mk := func(effort string) *server {
		return &server{store: newFakeStore(), cfg: Config{
			Default:         Seat{Endpoint: up.URL, Model: "m1", ReasoningEffort: effort},
			TurnTimeoutSecs: 10,
		}, rootCtx: context.Background()}
	}
	call := func(srv *server, req map[string]any) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"request": req})
		raw, err := srv.openAICompletions(openAICtx("u1"), body)
		if err != nil {
			t.Fatal(err)
		}
		if status, _ := decodeStatusBody(t, raw); status != 200 {
			t.Fatalf("status %d: %s", status, raw)
		}
	}
	decode := func() map[string]any {
		var m map[string]any
		if err := json.Unmarshal(got, &m); err != nil {
			t.Fatalf("decode upstream body: %v (%s)", err, got)
		}
		return m
	}
	wantEqual := func(want map[string]any) {
		t.Helper()
		gotMap := decode()
		if len(gotMap) != len(want) {
			t.Fatalf("upstream keys = %v, want %v (body %s)", gotMap, want, got)
		}
		for k, v := range want {
			wb, _ := json.Marshal(v)
			gb, _ := json.Marshal(gotMap[k])
			if string(wb) != string(gb) {
				t.Errorf("upstream %q = %s, want %s (body %s)", k, gb, wb, got)
			}
		}
	}
	rich := map[string]any{
		"model": "m1", "temperature": 0.5, "max_tokens": 42,
		"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "hi"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AA=="}}}}},
		"tools":    []any{map[string]any{"type": "function", "function": map[string]any{"name": "f"}}},
	}
	// Client effort kept, everything else unchanged.
	req := copyReq(rich)
	req["reasoning_effort"] = "high"
	call(mk("medium"), req)
	wantEqual(req)
	// Seat effort added when absent, everything else unchanged.
	call(mk("medium"), rich)
	want := copyReq(rich)
	want["reasoning_effort"] = "medium"
	wantEqual(want)
	// default seat effort adds none.
	call(mk("default"), rich)
	wantEqual(rich)
}

func copyReq(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func TestOpenAICompletions_UnknownModelAndQuota(t *testing.T) {
	d := newFakeUpstream(t, `{"object":"list","data":[{"id":"d-1"}]}`, 200, nil)
	cfg := Config{Default: Seat{Endpoint: d.srv.URL, Model: "d-1"}, TurnTimeoutSecs: 10}
	srv := &server{store: newFakeStore(), cfg: cfg, rootCtx: context.Background()}
	body, _ := json.Marshal(map[string]any{"request": map[string]any{"model": "nope", "messages": []any{}}})
	raw, _ := srv.openAICompletions(openAICtx("u1"), body)
	status, b := decodeStatusBody(t, raw)
	if status != 404 || !strings.Contains(string(b), `"code":"model_not_found"`) {
		t.Errorf("unknown model: status %d body %s", status, b)
	}
	over := plugin.Quota{MaxAISpendCents: 100, AISpendCentsMonth: 100}
	raw, _ = srv.openAICompletions(humanCtx("u1", "g1", &over, nil), body)
	status, b = decodeStatusBody(t, raw)
	if status != 429 || !strings.Contains(string(b), "quota") {
		t.Errorf("over quota: status %d body %s", status, b)
	}
	if _, comps := d.hits(); comps != 0 {
		t.Errorf("upstream completions = %d, want 0", comps)
	}
	// Non-human caller: 401.
	raw, _ = srv.openAICompletions(plugin.WithIdentity(context.Background(), plugin.Identity{Kind: "plugin", UserID: "p"}), body)
	if status, _ := decodeStatusBody(t, raw); status != 401 {
		t.Errorf("non-human status %d", status)
	}
}

func TestOpenAICompletions_StreamNext(t *testing.T) {
	payloads := []string{
		`{"choices":[{"delta":{"content":"he"},"finish_reason":null}]}`,
		`{"choices":[{"delta":{"content":"llo"},"finish_reason":null}]}`,
		`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":1}}}`,
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl := w.(http.Flusher)
		for _, p := range payloads {
			fmt.Fprintf(w, "data: %s\n\n", p)
			fl.Flush()
			time.Sleep(10 * time.Millisecond)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer up.Close()
	cfg := Config{Default: Seat{Endpoint: up.URL, Model: "m1"}, TurnTimeoutSecs: 10}
	srv := &server{store: newFakeStore(), cfg: cfg, rootCtx: context.Background()}
	body, _ := json.Marshal(map[string]any{"request": map[string]any{"model": "m1", "stream": true, "messages": []any{}}})
	raw, err := srv.openAICompletions(openAICtx("u1"), body)
	if err != nil {
		t.Fatal(err)
	}
	var start struct {
		Status   int    `json:"status"`
		StreamID string `json:"stream_id"`
	}
	_ = json.Unmarshal(raw, &start)
	if start.Status != 200 || start.StreamID == "" {
		t.Fatalf("stream start: %s", raw)
	}
	next := func(after int) (ev []string, n int, done bool) {
		b, _ := json.Marshal(map[string]any{"stream_id": start.StreamID, "after": after})
		raw, err := srv.openAICompletionsNext(openAICtx("u1"), b)
		if err != nil {
			t.Fatal(err)
		}
		var r struct {
			Events []string `json:"events"`
			Next   int      `json:"next"`
			Done   bool     `json:"done"`
		}
		_ = json.Unmarshal(raw, &r)
		return r.Events, r.Next, r.Done
	}
	// Accumulate across calls: next returns as soon as events are
	// available, so collect until done, then check order and usage.
	var all []string
	after := 0
	var done bool
	for calls := 0; calls < 10 && !done; calls++ {
		ev, n, d := next(after)
		all = append(all, ev...)
		after, done = n, d
	}
	if !done || len(all) != 3 || !strings.Contains(all[0], `"he"`) || !strings.Contains(all[1], `"llo"`) || !strings.Contains(all[2], "prompt_tokens") {
		t.Fatalf("accumulated: %v done=%v", all, done)
	}
	// A further call after done answers done with no events.
	ev, _, done := next(after)
	if len(ev) != 0 || !done {
		t.Fatalf("post-done next: ev=%v done=%v", ev, done)
	}
	// Different caller sees unknown.
	b, _ := json.Marshal(map[string]any{"stream_id": start.StreamID, "after": 0})
	raw, _ = srv.openAICompletionsNext(openAICtx("other"), b)
	var r struct {
		Events []string `json:"events"`
		Done   bool     `json:"done"`
	}
	_ = json.Unmarshal(raw, &r)
	if len(r.Events) != 0 || !r.Done {
		t.Errorf("other caller: %+v", r)
	}
}

func TestOpenAICompletions_CancelAndIdle(t *testing.T) {
	started := make(chan struct{}, 4)
	upstreamCancelled := make(chan struct{}, 4)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		started <- struct{}{}
		<-r.Context().Done()
		upstreamCancelled <- struct{}{}
	}))
	waitUpstreamCancelled := func(timeout time.Duration) {
		t.Helper()
		select {
		case <-upstreamCancelled:
		case <-time.After(timeout):
			t.Fatal("upstream request context not cancelled")
		}
	}
	defer up.Close()
	cfg := Config{Default: Seat{Endpoint: up.URL, Model: "m1"}, TurnTimeoutSecs: 30}
	srv := &server{store: newFakeStore(), cfg: cfg, rootCtx: context.Background()}
	start := func() string {
		body, _ := json.Marshal(map[string]any{"request": map[string]any{"model": "m1", "stream": true, "messages": []any{}}})
		raw, err := srv.openAICompletions(openAICtx("u1"), body)
		if err != nil {
			t.Fatal(err)
		}
		var s struct {
			StreamID string `json:"stream_id"`
		}
		_ = json.Unmarshal(raw, &s)
		return s.StreamID
	}
	// Cancel.
	id := start()
	<-started
	cancelBody, _ := json.Marshal(map[string]any{"stream_id": id})
	raw, err := srv.openAICompletionsCancel(openAICtx("u1"), cancelBody)
	if err != nil || string(raw) != `{}` {
		t.Fatalf("cancel: %s err=%v", raw, err)
	}
	waitUpstreamCancelled(3 * time.Second)
	// Idle: set a short idle period for this test.
	old := openaiStreamIdle
	openaiStreamIdle = 50 * time.Millisecond
	defer func() { openaiStreamIdle = old }()
	// The watchdog ticks every second; allow it time to fire.
	id = start()
	<-started // second upstream request is in flight
	deadline := time.Now().Add(4 * time.Second)
	for {
		srv.openaiMu.Lock()
		_, alive := srv.streams[id]
		srv.openaiMu.Unlock()
		if !alive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("idle stream not cancelled")
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitUpstreamCancelled(3 * time.Second)
}

func TestOpenAICompletions_SpendEntryAndSeatPrices(t *testing.T) {
	// Entry prices, on a big usage: (1000000-500000)*2 + 500000*0.5 + 1000000*4
	// = 1000000+250000+4000000 = 5250000 per million => 525 cents.
	d := newFakeUpstream(t, `{"object":"list","data":[{"id":"priced","object":"model","cost":{"text":{"input":{"price":2,"cache":{"read":0.5}},"output":{"price":4}}}}]}`, 200, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":1000000,"completion_tokens":1000000,"prompt_tokens_details":{"cached_tokens":500000}}}`))
	})
	cfg := Config{Default: Seat{Endpoint: d.srv.URL, Model: "plain", InputPricePerMillion: 3, CachedInputPricePerMillion: 1, OutputPricePerMillion: 6}, TurnTimeoutSecs: 10}
	store := newFakeStore()
	srv := &server{store: store, cfg: cfg, rootCtx: context.Background()}
	body, _ := json.Marshal(map[string]any{"request": map[string]any{"model": "priced", "messages": []any{}}})
	raw, err := srv.openAICompletions(openAICtx("u1"), body)
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := decodeStatusBody(t, raw); status != 200 {
		t.Fatalf("status %d: %s", status, raw)
	}
	if len(store.spend) != 1 || store.spend[0].amount != 525 {
		t.Fatalf("entry-price spend = %+v, want one of 525", store.spend)
	}
	// Seat prices with a big usage upstream.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":1000000,"completion_tokens":1000000,"prompt_tokens_details":{"cached_tokens":500000}}}`))
	}))
	defer up.Close()
	cfg2 := Config{Default: Seat{Endpoint: up.URL, Model: "m1", InputPricePerMillion: 2, CachedInputPricePerMillion: 1, OutputPricePerMillion: 3}, TurnTimeoutSecs: 10}
	store2 := newFakeStore()
	srv2 := &server{store: store2, cfg: cfg2, rootCtx: context.Background()}
	body2, _ := json.Marshal(map[string]any{"request": map[string]any{"model": "m1", "messages": []any{}}})
	raw, err = srv2.openAICompletions(openAICtx("u1"), body2)
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := decodeStatusBody(t, raw); status != 200 {
		t.Fatalf("status %d: %s", status, raw)
	}
	// (500000*2 + 500000*1 + 1000000*3)/1e6 = 4.5 USD = 450 cents.
	if len(store2.spend) != 1 || store2.spend[0].amount != 450 {
		t.Fatalf("spend = %+v, want one of 450", store2.spend)
	}
}
