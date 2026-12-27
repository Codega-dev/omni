package omnichat

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// fakeTransport records calls and answers from canned data. Query
// handlers are registered by substring of the query text; the first
// registered handler whose needle appears answers. PluginCall
// answers by handler name; Upload returns a fixed id and counts.
type fakeTransport struct {
	mu         sync.Mutex
	queries    []fakeQuery
	plugins    map[string]func(body any) (json.RawMessage, error)
	uploadID   string
	uploads    int
	uploadSeen []uploadSeen
	subs       []fakeSub
	subHandler fakeSubHandler
}

type fakeSub struct {
	query string
	vars  map[string]any
}

type fakeSubHandler func(ctx context.Context, onEvent func(json.RawMessage)) error

type fakeQuery struct {
	needle string
	fn     func(vars map[string]any, into any) error
}

type uploadSeen struct {
	name, mime string
	data       []byte
}

func newFake() *fakeTransport {
	return &fakeTransport{plugins: map[string]func(body any) (json.RawMessage, error){}, uploadID: "file-1"}
}

func (f *fakeTransport) onQuery(needle string, fn func(vars map[string]any, into any) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, fakeQuery{needle, fn})
}

func (f *fakeTransport) onPlugin(handler string, fn func(body any) (json.RawMessage, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plugins[handler] = fn
}

func (f *fakeTransport) Query(_ context.Context, query string, vars map[string]any, into any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, q := range f.queries {
		if strings.Contains(query, q.needle) {
			return q.fn(vars, into)
		}
	}
	return fmt.Errorf("fakeTransport: no handler for query %q", query)
}

func (f *fakeTransport) PluginCall(_ context.Context, handler string, body any) (json.RawMessage, error) {
	f.mu.Lock()
	fn := f.plugins[handler]
	f.mu.Unlock()
	if fn == nil {
		return nil, fmt.Errorf("fakeTransport: no handler for plugin %s", handler)
	}
	return fn(body)
}

func (f *fakeTransport) onSubscribe(fn fakeSubHandler) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subHandler = fn
}

func (f *fakeTransport) Subscribe(ctx context.Context, query string, vars map[string]any, onEvent func(json.RawMessage)) error {
	f.mu.Lock()
	f.subs = append(f.subs, fakeSub{query: query, vars: vars})
	fn := f.subHandler
	f.mu.Unlock()
	if fn == nil {
		<-ctx.Done()
		return ctx.Err()
	}
	return fn(ctx, onEvent)
}

func (f *fakeTransport) subCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.subs)
}

func (f *fakeTransport) Upload(_ context.Context, name, mime string, data []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploads++
	f.uploadSeen = append(f.uploadSeen, uploadSeen{name, mime, data})
	return f.uploadID, nil
}

func mustJSON(t testingT, v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

type testingT interface {
	Fatalf(format string, args ...any)
}

// pluginRecorder counts calls per handler.
type pluginRecorder struct {
	mu     sync.Mutex
	counts map[string]int
	bodies map[string][]any
}

func newRecorder() *pluginRecorder {
	return &pluginRecorder{counts: map[string]int{}, bodies: map[string][]any{}}
}

func (r *pluginRecorder) record(handler string, body any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.counts[handler]++
	r.bodies[handler] = append(r.bodies[handler], body)
}

func (r *pluginRecorder) count(handler string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.counts[handler]
}
