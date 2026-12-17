package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"example.com/omni-plugin-warehouse/internal/source"
	"example.com/omni/plugin"
)

// blockingSource blocks each Read until release is closed.
type blockingSource struct {
	release chan struct{}
}

func (s *blockingSource) Read(ctx context.Context, since time.Time) ([]source.Point, time.Time, error) {
	<-s.release
	return nil, time.Time{}, nil
}

func TestSyncHandlerRefusals(t *testing.T) {
	st := &schedStore{}
	d := schedDataset("sample_counts")
	var logs []string
	c := newTestScheduler(st, openSource(schedSource{}, nil), time.Now(), 6, &logs)
	h := &syncHandler{sched: c, datasets: map[string]Dataset{"sample_counts": d}, base: context.Background()}

	cases := []struct {
		name string
		body string
		code string
	}{
		{"not json", "not json", "BAD_REQUEST"},
		{"empty object", `{}`, "BAD_REQUEST"},
		{"blank name", `{"dataset":" "}`, "BAD_REQUEST"},
		{"unknown dataset", `{"dataset":"missing"}`, "NOT_FOUND"},
	}
	for _, tc := range cases {
		_, err := h.serve(context.Background(), []byte(tc.body))
		var ce *plugin.CodedError
		if !errors.As(err, &ce) {
			t.Errorf("%s: err = %v, want *plugin.CodedError", tc.name, err)
			continue
		}
		if ce.Code != tc.code {
			t.Errorf("%s: code = %q, want %q", tc.name, ce.Code, tc.code)
		}
	}
	if !c.tryStart("sample_counts") {
		t.Fatal("tryStart(sample_counts) = false, want true")
	}
	_, err := h.serve(context.Background(), []byte(`{"dataset":"sample_counts"}`))
	var ce *plugin.CodedError
	if !errors.As(err, &ce) {
		t.Fatalf("busy: err = %v, want *plugin.CodedError", err)
	}
	if ce.Code != "BUSY" {
		t.Errorf("busy: code = %q, want BUSY", ce.Code)
	}
}

func TestSyncHandlerStartsAndReplies(t *testing.T) {
	st := &schedStore{done: make(chan string, 1)}
	release := make(chan struct{})
	d := schedDataset("sample_counts")
	var logs []string
	c := newTestScheduler(st, openSource(&blockingSource{release: release}, nil), time.Now(), 6, &logs)
	h := &syncHandler{sched: c, datasets: map[string]Dataset{"sample_counts": d}, base: context.Background()}

	ctx, cancel := context.WithCancel(context.Background())
	out, err := h.serve(ctx, []byte(`{"dataset":"sample_counts"}`))
	cancel()
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	want := `{"dataset":"sample_counts","started":true}`
	if string(out) != want {
		t.Errorf("reply = %s, want %s", out, want)
	}
	close(release)
	select {
	case name := <-st.done:
		if name != "sample_counts" {
			t.Errorf("synced dataset = %q, want sample_counts", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the sync did not complete after the handler's ctx was cancelled")
	}
}
