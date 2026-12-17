package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni/plugin"
)

// gqlCall is one recorded GraphQL request: the document and its
// variables as they went over the wire.
type gqlCall struct {
	Query string         `json:"query"`
	Vars  map[string]any `json:"variables"`
}

// gqlFake is an httptest server that answers the GraphQL envelope and
// records every request. reply builds the full envelope for one call.
type gqlFake struct {
	mu    sync.Mutex
	calls []gqlCall
	reply func(call gqlCall) map[string]any
}

func (f *gqlFake) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var call gqlCall
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.calls = append(f.calls, call)
		reply := f.reply
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reply(call))
	}
}

func (f *gqlFake) recorded() []gqlCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]gqlCall(nil), f.calls...)
}

// newFakeStore builds a gqlStore against an httptest server answering
// the GraphQL envelope, with a client keyed "test-key".
func newFakeStore(t *testing.T, reply func(call gqlCall) map[string]any) (*gqlStore, *gqlFake) {
	t.Helper()
	fake := &gqlFake{reply: reply}
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	client, err := plugin.NewClient(plugin.Credentials{Endpoint: srv.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return newGQLStore(client), fake
}

func pointRows(offset, n int) []map[string]any {
	rows := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, map[string]any{
			"id":         fmt.Sprintf("p-%d", offset+i),
			"groupId":    "g1",
			"period":     "day",
			"day":        fmt.Sprintf("2026-01-%02d", i%28+1),
			"metric":     "samples",
			"customer":   "c1",
			"product":    "p1",
			"sampleType": "st1",
			"scanner":    "sc1",
			"region":     "r1",
			"state":      "s1",
			"country":    "fi",
			"value":      float64(offset + i),
		})
	}
	return rows
}

func TestPointsPagesUntilShortPage(t *testing.T) {
	store, fake := newFakeStore(t, func(call gqlCall) map[string]any {
		offset := int(call.Vars["offset"].(float64))
		n := 3
		if offset == 0 {
			n = pointPageSize
		}
		return map[string]any{"data": map[string]any{"metricPoints": pointRows(offset, n)}}
	})

	points, err := store.Points(context.Background(), "orders", "")
	if err != nil {
		t.Fatalf("Points: %v", err)
	}
	if len(points) != 1003 {
		t.Fatalf("Points returned %d points, want 1003", len(points))
	}
	calls := fake.recorded()
	if len(calls) != 2 {
		t.Fatalf("sent %d requests, want 2", len(calls))
	}
	if got := calls[0].Vars["offset"].(float64); got != 0 {
		t.Errorf("first request offset = %v, want 0", got)
	}
	if got := calls[1].Vars["offset"].(float64); got != pointPageSize {
		t.Errorf("second request offset = %v, want %d", got, pointPageSize)
	}
	if got := points[0]; got.ID != "p-0" || got.GroupID != "g1" || got.Period != "day" ||
		got.Key.Day != "2026-01-01" || got.Key.Metric != "samples" || got.Key.Customer != "c1" ||
		got.Key.Product != "p1" || got.Key.SampleType != "st1" || got.Key.Scanner != "sc1" ||
		got.Key.Region != "r1" || got.Key.State != "s1" || got.Key.Country != "fi" || got.Value != 0 {
		t.Errorf("first point = %+v", got)
	}
	if got := points[1002]; got.ID != "p-1002" || got.Value != 1002 {
		t.Errorf("last point = %+v, want id p-1002 value 1002", got)
	}
}

func TestPointsWithoutSinceSendsNoDayFilter(t *testing.T) {
	store, fake := newFakeStore(t, func(call gqlCall) map[string]any {
		return map[string]any{"data": map[string]any{"metricPoints": []map[string]any{}}}
	})
	if _, err := store.Points(context.Background(), "orders", ""); err != nil {
		t.Fatalf("Points: %v", err)
	}
	calls := fake.recorded()
	if len(calls) != 1 {
		t.Fatalf("sent %d requests, want 1", len(calls))
	}
	if strings.Contains(calls[0].Query, "_gte") {
		t.Errorf("document without since carries a day filter: %s", calls[0].Query)
	}
	if _, ok := calls[0].Vars["since"]; ok {
		t.Errorf("variables carry since: %v", calls[0].Vars)
	}

	store2, fake2 := newFakeStore(t, func(call gqlCall) map[string]any {
		return map[string]any{"data": map[string]any{"metricPoints": []map[string]any{}}}
	})
	if _, err := store2.Points(context.Background(), "orders", "2026-01-02"); err != nil {
		t.Fatalf("Points with since: %v", err)
	}
	calls2 := fake2.recorded()
	if len(calls2) != 1 {
		t.Fatalf("sent %d requests, want 1", len(calls2))
	}
	if !strings.Contains(calls2[0].Query, "day: {_gte: $since}") {
		t.Errorf("document with since lacks the day filter: %s", calls2[0].Query)
	}
	if got := calls2[0].Vars["since"]; got != "2026-01-02" {
		t.Errorf("since variable = %v, want 2026-01-02", got)
	}
}

func TestInsertBatchesOf500(t *testing.T) {
	store, fake := newFakeStore(t, func(call gqlCall) map[string]any {
		input, _ := call.Vars["input"].([]any)
		ids := make([]map[string]any, 0, len(input))
		for i := range input {
			ids = append(ids, map[string]any{"id": fmt.Sprintf("id-%d", i)})
		}
		return map[string]any{"data": map[string]any{"createMetricPointsBulk": ids}}
	})

	rows := make([]pointValue, 1201)
	for i := range rows {
		rows[i] = pointValue{
			Key:   pointKey{Metric: "samples", Day: fmt.Sprintf("2026-01-%02d", i%28+1), Customer: "c1"},
			Value: float64(i),
		}
	}
	n, err := store.Insert(context.Background(), "g1", "orders", "day", rows)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if n != 1201 {
		t.Fatalf("Insert returned %d, want 1201", n)
	}
	calls := fake.recorded()
	if len(calls) != 3 {
		t.Fatalf("sent %d requests, want 3", len(calls))
	}
	for i, want := range []int{500, 500, 201} {
		got := len(calls[i].Vars["input"].([]any))
		if got != want {
			t.Errorf("batch %d carries %d rows, want %d", i, got, want)
		}
	}
	first, ok := calls[0].Vars["input"].([]any)[0].(map[string]any)
	if !ok {
		t.Fatalf("first input row is not an object: %T", calls[0].Vars["input"].([]any)[0])
	}
	for key, want := range map[string]any{
		"groupId": "g1", "dataset": "orders", "metric": "samples", "day": "2026-01-01",
		"period": "day", "customer": "c1", "product": "", "sampleType": "", "scanner": "",
		"region": "", "state": "", "country": "", "value": float64(0),
	} {
		if got := first[key]; got != want {
			t.Errorf("input row %s = %v, want %v", key, got, want)
		}
	}

	store2, fake2 := newFakeStore(t, func(call gqlCall) map[string]any {
		t.Errorf("zero rows sent a request: %s", call.Query)
		return map[string]any{"data": map[string]any{"createMetricPointsBulk": []any{}}}
	})
	n, err = store2.Insert(context.Background(), "g1", "orders", "day", nil)
	if err != nil {
		t.Fatalf("Insert with no rows: %v", err)
	}
	if n != 0 {
		t.Errorf("Insert with no rows returned %d, want 0", n)
	}
	if got := len(fake2.recorded()); got != 0 {
		t.Errorf("zero rows sent %d requests, want 0", got)
	}
}

func TestInsertFailedBatchReturnsCount(t *testing.T) {
	var reqs int
	store, fake := newFakeStore(t, func(call gqlCall) map[string]any {
		reqs++
		if reqs == 1 {
			input, _ := call.Vars["input"].([]any)
			ids := make([]map[string]any, 0, len(input))
			for range input {
				ids = append(ids, map[string]any{"id": "id"})
			}
			return map[string]any{"data": map[string]any{"createMetricPointsBulk": ids}}
		}
		return map[string]any{"errors": []any{map[string]any{"message": "duplicate key value"}}}
	})

	rows := make([]pointValue, 700)
	for i := range rows {
		rows[i] = pointValue{Key: pointKey{Metric: "samples", Day: "2026-01-01"}, Value: float64(i)}
	}
	n, err := store.Insert(context.Background(), "g1", "orders", "day", rows)
	if err == nil {
		t.Fatal("Insert with a failed batch returned no error")
	}
	if !strings.Contains(err.Error(), "createMetricPointsBulk") {
		t.Errorf("error %q does not wrap the operation name", err)
	}
	if n != 500 {
		t.Errorf("Insert returned %d, want 500", n)
	}
	if got := len(fake.recorded()); got != 2 {
		t.Errorf("sent %d requests after a failed batch, want 2", got)
	}
}

func TestUpdateMissingRowIsError(t *testing.T) {
	store, fake := newFakeStore(t, func(call gqlCall) map[string]any {
		return map[string]any{"data": map[string]any{"updateMetricPoints": nil}}
	})
	err := store.Update(context.Background(), "abc-123", 1.5, "g1", "day")
	if err == nil {
		t.Fatal("Update of a missing row returned no error")
	}
	if !strings.Contains(err.Error(), "metric point abc-123 not found") {
		t.Errorf("error = %q, want it to name the missing metric point", err)
	}
	calls := fake.recorded()
	if len(calls) != 1 {
		t.Fatalf("sent %d requests, want 1", len(calls))
	}
	input, ok := calls[0].Vars["input"].(map[string]any)
	if !ok {
		t.Fatalf("input variable is not an object: %T", calls[0].Vars["input"])
	}
	if input["value"] != 1.5 || input["groupId"] != "g1" || input["period"] != "day" {
		t.Errorf("input = %v, want value 1.5, groupId g1, period day", input)
	}
}

func TestLastOKNone(t *testing.T) {
	store, fake := newFakeStore(t, func(call gqlCall) map[string]any {
		return map[string]any{"data": map[string]any{"warehouseRuns": []any{}}}
	})
	rec, ok, err := store.LastOK(context.Background(), "orders")
	if err != nil {
		t.Fatalf("LastOK: %v", err)
	}
	if ok {
		t.Error("LastOK ok = true, want false")
	}
	if rec != (runRecord{}) {
		t.Errorf("LastOK record = %+v, want the zero runRecord", rec)
	}
	calls := fake.recorded()
	if len(calls) != 1 {
		t.Fatalf("sent %d requests, want 1", len(calls))
	}
	for _, want := range []string{"dataset: {_eq: $dataset}", "outcome: {_eq: ok}", "STARTED_AT", "DESC", "limit: 1"} {
		if !strings.Contains(calls[0].Query, want) {
			t.Errorf("document lacks %q: %s", want, calls[0].Query)
		}
	}
	for _, col := range []string{"groupId", "configHash", "startedAt", "finishedAt", "rowsRead", "rowsWritten", "rowsDeleted", "dataThrough", "detail"} {
		if !strings.Contains(calls[0].Query, col) {
			t.Errorf("document does not select %s: %s", col, calls[0].Query)
		}
	}
}

func TestLastOKParsesRun(t *testing.T) {
	store, _ := newFakeStore(t, func(call gqlCall) map[string]any {
		return map[string]any{"data": map[string]any{"warehouseRuns": []any{map[string]any{
			"id": "r1", "groupId": "g1", "dataset": "orders", "period": "day",
			"configHash": "h1", "startedAt": "2026-12-16T08:00:00Z", "finishedAt": "2026-12-16T08:05:00Z",
			"outcome": "ok", "rowsRead": 10, "rowsWritten": 9, "rowsDeleted": 1,
			"dataThrough": "2026-12-15", "detail": "",
		}}}}
	})
	rec, ok, err := store.LastOK(context.Background(), "orders")
	if err != nil {
		t.Fatalf("LastOK: %v", err)
	}
	if !ok {
		t.Fatal("LastOK ok = false, want true")
	}
	want := runRecord{
		GroupID: "g1", Dataset: "orders", Period: "day", ConfigHash: "h1", Outcome: "ok",
		StartedAt:  time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC),
		FinishedAt: time.Date(2026, 12, 16, 8, 5, 0, 0, time.UTC),
		RowsRead:   10, RowsWritten: 9, RowsDeleted: 1, DataThrough: "2026-12-15",
	}
	if rec != want {
		t.Errorf("LastOK = %+v, want %+v", rec, want)
	}

	store2, _ := newFakeStore(t, func(call gqlCall) map[string]any {
		return map[string]any{"data": map[string]any{"warehouseRuns": []any{map[string]any{
			"id": "r2", "groupId": "g1", "dataset": "orders", "period": "day",
			"configHash": "", "startedAt": "2026-12-16T08:00:00Z", "finishedAt": "2026-12-16T08:05:00Z",
			"outcome": "ok", "rowsRead": 0, "rowsWritten": 0, "rowsDeleted": 0,
			"dataThrough": nil, "detail": "boom",
		}}}}
	})
	rec2, ok2, err := store2.LastOK(context.Background(), "orders")
	if err != nil {
		t.Fatalf("LastOK with null dataThrough: %v", err)
	}
	if !ok2 {
		t.Fatal("LastOK ok = false, want true")
	}
	if rec2.DataThrough != "" {
		t.Errorf("null dataThrough parsed as %q, want \"\"", rec2.DataThrough)
	}
	if rec2.Detail != "boom" {
		t.Errorf("detail = %q, want boom", rec2.Detail)
	}
}

func TestRecordRunSendsNullDataThrough(t *testing.T) {
	store, fake := newFakeStore(t, func(call gqlCall) map[string]any {
		return map[string]any{"data": map[string]any{"createWarehouseRuns": map[string]any{"id": "r1"}}}
	})
	r := runRecord{
		GroupID: "g1", Dataset: "orders", Period: "day", ConfigHash: "h1",
		StartedAt:  time.Date(2026, 12, 16, 8, 0, 0, 0, time.FixedZone("CET", 3600)),
		FinishedAt: time.Date(2026, 12, 16, 7, 5, 0, 0, time.FixedZone("CET", 3600)),
		Outcome:    "ok", RowsRead: 3, RowsWritten: 2, RowsDeleted: 1,
	}
	if err := store.RecordRun(context.Background(), r); err != nil {
		t.Fatalf("RecordRun: %v", err)
	}
	calls := fake.recorded()
	if len(calls) != 1 {
		t.Fatalf("sent %d requests, want 1", len(calls))
	}
	input, ok := calls[0].Vars["input"].(map[string]any)
	if !ok {
		t.Fatalf("input variable is not an object: %T", calls[0].Vars["input"])
	}
	if v, present := input["dataThrough"]; !present || v != nil {
		t.Errorf("dataThrough = %v (present %t), want null", v, present)
	}
	if got := input["startedAt"]; got != "2026-12-16T07:00:00Z" {
		t.Errorf("startedAt = %v, want the UTC RFC 3339 form 2026-12-16T07:00:00Z", got)
	}
	if got := input["finishedAt"]; got != "2026-12-16T06:05:00Z" {
		t.Errorf("finishedAt = %v, want the UTC RFC 3339 form 2026-12-16T06:05:00Z", got)
	}
	for key, want := range map[string]any{
		"groupId": "g1", "dataset": "orders", "period": "day", "configHash": "h1",
		"outcome": "ok", "rowsRead": float64(3), "rowsWritten": float64(2),
		"rowsDeleted": float64(1), "detail": "",
	} {
		if got := input[key]; got != want {
			t.Errorf("input %s = %v, want %v", key, got, want)
		}
	}

	store2, fake2 := newFakeStore(t, func(call gqlCall) map[string]any {
		return map[string]any{"data": map[string]any{"createWarehouseRuns": map[string]any{"id": "r2"}}}
	})
	r.DataThrough = "2026-12-15"
	if err := store2.RecordRun(context.Background(), r); err != nil {
		t.Fatalf("RecordRun with dataThrough: %v", err)
	}
	calls2 := fake2.recorded()
	if len(calls2) != 1 {
		t.Fatalf("sent %d requests, want 1", len(calls2))
	}
	input2 := calls2[0].Vars["input"].(map[string]any)
	if got := input2["dataThrough"]; got != "2026-12-15" {
		t.Errorf("dataThrough = %v, want 2026-12-15", got)
	}
}

// TestRecordRunRejectsListReply proves the reply struct is shaped to
// the schema: createWarehouseRuns is one object, so a list reply must
// fail the decode instead of silently succeeding.
func TestRecordRunRejectsListReply(t *testing.T) {
	store, _ := newFakeStore(t, func(call gqlCall) map[string]any {
		return map[string]any{"data": map[string]any{"createWarehouseRuns": []any{map[string]any{"id": "r1"}}}}
	})
	err := store.RecordRun(context.Background(), runRecord{
		GroupID: "g1", Dataset: "orders", Period: "day", ConfigHash: "h1",
		StartedAt: time.Now(), FinishedAt: time.Now(), Outcome: "ok",
	})
	if err == nil {
		t.Fatal("RecordRun against a list reply: got nil error, want the object-shaped decode to reject it")
	}
}

// TestRecordRunNullReplyIsError covers a null createWarehouseRuns:
// the row was never written, so RecordRun must say so.
func TestRecordRunNullReplyIsError(t *testing.T) {
	store, _ := newFakeStore(t, func(call gqlCall) map[string]any {
		return map[string]any{"data": map[string]any{"createWarehouseRuns": nil}}
	})
	err := store.RecordRun(context.Background(), runRecord{
		GroupID: "g1", Dataset: "orders", Period: "day", ConfigHash: "h1",
		StartedAt: time.Now(), FinishedAt: time.Now(), Outcome: "ok",
	})
	if err == nil {
		t.Fatal("RecordRun against a null reply: got nil error, want an error")
	}
}
