package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/eventbus"
)

// Load tests for the subscription path, end to end: real WebSocket
// clients over loopback, the real handler, the real schema resolvers and
// the real Hub. They answer "can omni serve N subscribers on every table"
// with numbers rather than an argument.
//
// They skip under -short. OMNI_LOAD_CLIENTS overrides the client count
// (default 1000) for a heavier local run.

const loadTables = 20

func loadClients() int {
	if v, err := strconv.Atoi(os.Getenv("OMNI_LOAD_CLIENTS")); err == nil && v > 0 {
		return v
	}
	return 1000
}

// loadServer builds a schema of loadTables plain tables and serves it.
func loadServer(t testing.TB) (*httptest.Server, *eventbus.Hub) {
	t.Helper()
	var dsl strings.Builder
	for i := 0; i < loadTables; i++ {
		fmt.Fprintf(&dsl, "table T%02d {\n  id uuid pk\n  name text\n}\n", i)
	}
	schemaIR, err := parser.Parse("load.dsl", []byte(dsl.String()))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	hub := eventbus.NewHub()
	gqlSchema, err := BuildGraphQLSchema(schemaIR, &stubSource{rows: map[string][]map[string]any{}}, hubAdapter{hub}, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	srv := httptest.NewServer(NewWebSocketHandler(gqlSchema, func(*http.Request) bool { return true }))
	t.Cleanup(srv.Close)
	return srv, hub
}

// loadClient is one subscriber: it counts events and records the
// publish-to-receive latency of each.
type loadClient struct {
	conn      *websocket.Conn
	received  atomic.Int64
	completed atomic.Bool // the server ended the subscription (dropped)
	mu        sync.Mutex
	latencies []time.Duration
}

func dialLoadClient(t testing.TB, url string, sent *sync.Map) *loadClient {
	t.Helper()
	dialer := websocket.Dialer{Subprotocols: []string{subprotocol}, HandshakeTimeout: 30 * time.Second}
	conn, _, err := dialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c := &loadClient{conn: conn}
	if err := conn.WriteJSON(wsMessage{Type: msgConnectionInit}); err != nil {
		t.Fatalf("init: %v", err)
	}
	var ack wsMessage
	if err := conn.ReadJSON(&ack); err != nil || ack.Type != msgConnectionAck {
		t.Fatalf("ack: %v %q", err, ack.Type)
	}
	// Every table: the bulk field with no types.
	payload, _ := json.Marshal(subscribePayload{Query: `subscription { events { resourceID } }`})
	if err := conn.WriteJSON(wsMessage{ID: "1", Type: msgSubscribe, Payload: payload}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	go func() {
		for {
			var m wsMessage
			if err := conn.ReadJSON(&m); err != nil {
				return
			}
			switch m.Type {
			case msgNext:
				now := time.Now()
				var res struct {
					Data struct {
						Events struct {
							ResourceID string `json:"resourceID"`
						} `json:"events"`
					} `json:"data"`
				}
				_ = json.Unmarshal(m.Payload, &res)
				if at, ok := sent.Load(res.Data.Events.ResourceID); ok {
					c.mu.Lock()
					c.latencies = append(c.latencies, now.Sub(at.(time.Time)))
					c.mu.Unlock()
				}
				c.received.Add(1)
			case msgComplete, msgError:
				c.completed.Store(true)
			}
		}
	}()
	return c
}

func loadPercentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(float64(len(sorted)-1) * p)
	return sorted[i]
}

// runLoad connects n clients subscribed to every table, publishes events
// round-robin across the tables with gap between them, and reports
// delivery completeness and latency.
func runLoad(t *testing.T, n, events int, gap time.Duration) (clients []*loadClient, all []time.Duration) {
	srv, hub := loadServer(t)
	url := strings.Replace(srv.URL, "http://", "ws://", 1)
	var sent sync.Map

	start := time.Now()
	clients = make([]*loadClient, n)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 64) // bounded dial concurrency
	for i := range clients {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			clients[i] = dialLoadClient(t, url, &sent)
		}(i)
	}
	wg.Wait()
	t.Cleanup(func() {
		for _, c := range clients {
			c.conn.Close()
		}
	})
	want := n * loadTables
	waitUntil(t, 60*time.Second, func() bool { return hub.SubscriberCount() == want })
	t.Logf("%d clients connected and subscribed to %d tables (%d hub entries) in %v", n, loadTables, want, time.Since(start).Round(time.Millisecond))

	pubStart := time.Now()
	for i := 0; i < events; i++ {
		id := "e" + strconv.Itoa(i)
		table := fmt.Sprintf("t%02d", i%loadTables)
		sent.Store(id, time.Now())
		hub.Publish(eventbus.Event{EventType: table + ".updated", ResourceType: table, ResourceID: id, OccurredAt: time.Now()})
		if gap > 0 {
			time.Sleep(gap)
		}
	}
	pubTook := time.Since(pubStart)

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		done := true
		for _, c := range clients {
			if c.received.Load() < int64(events) && !c.completed.Load() {
				done = false
				break
			}
		}
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, c := range clients {
		c.mu.Lock()
		all = append(all, c.latencies...)
		c.mu.Unlock()
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	t.Logf("published %d events in %v; %d deliveries; latency p50=%v p99=%v max=%v",
		events, pubTook.Round(time.Millisecond), len(all),
		loadPercentile(all, 0.5).Round(time.Microsecond), loadPercentile(all, 0.99).Round(time.Microsecond),
		loadPercentile(all, 1).Round(time.Microsecond))
	return clients, all
}

// TestLoad_ThousandSubscribersOnEveryTable is the headline: n clients,
// each subscribed to all loadTables tables, receive every one of a
// steady stream of events — no drops, no early completes — within a
// bounded latency.
func TestLoad_ThousandSubscribersOnEveryTable(t *testing.T) {
	if testing.Short() {
		t.Skip("load test; runs without -short")
	}
	n, events := loadClients(), 100
	// 50 events per second across the tables, each to every client: 50,000
	// deliveries a second, both ends of every socket in this one process.
	clients, lat := runLoad(t, n, events, 20*time.Millisecond)

	short, dropped := 0, 0
	for _, c := range clients {
		if c.completed.Load() {
			dropped++
		}
		if c.received.Load() != int64(events) {
			short++
		}
	}
	if dropped > 0 || short > 0 {
		t.Fatalf("%d of %d clients were dropped and %d did not receive all %d events", dropped, n, short, events)
	}
	if p99 := loadPercentile(lat, 0.99); p99 > 2*time.Second {
		t.Errorf("p99 delivery latency %v exceeds 2s at %d subscribers", p99, n)
	}
}

// TestLoad_BurstShowsTheSlowSubscriberPolicy publishes a burst with no
// pacing. The hub's policy is to drop a subscriber whose buffer is full
// rather than block the publisher; this test does not demand zero drops,
// it reports how many occur so the policy's cost at this scale is a
// number, and checks the invariant that a dropped client is TOLD (its
// subscription completes) rather than silently starved.
func TestLoad_BurstShowsTheSlowSubscriberPolicy(t *testing.T) {
	if testing.Short() {
		t.Skip("load test; runs without -short")
	}
	n, events := loadClients(), 2000
	// 100 events per table back to back: far past the 32-event buffer of
	// any client that cannot keep up, so the drop policy runs.
	clients, _ := runLoad(t, n, events, 0)
	full, dropped, starved := 0, 0, 0
	for _, c := range clients {
		switch {
		case c.received.Load() == int64(events):
			full++
		case c.completed.Load():
			dropped++
		default:
			starved++
		}
	}
	t.Logf("burst of %d events to %d clients: %d complete, %d dropped and told, %d short without being told", events, n, full, dropped, starved)
	if starved > 0 {
		t.Errorf("%d clients missed events without their subscription ending; a dropped subscriber must be told so it can resync", starved)
	}
}

// BenchmarkHub_PublishAtScale measures one Publish with 1000 subscribers
// on each of 20 resource types (20k entries), the hub shape the load test
// produces. Subscribers drain in the background.
func BenchmarkHub_PublishAtScale(b *testing.B) {
	hub := eventbus.NewHub()
	var cancels []func()
	for i := 0; i < 1000; i++ {
		for tbl := 0; tbl < loadTables; tbl++ {
			ch, cancel := hub.Subscribe(fmt.Sprintf("t%02d", tbl))
			cancels = append(cancels, cancel)
			go func() {
				for range ch {
				}
			}()
		}
	}
	defer func() {
		for _, c := range cancels {
			c()
		}
	}()
	e := eventbus.Event{EventType: "t00.updated", ResourceType: "t00", ResourceID: "x"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hub.Publish(e)
	}
}
