package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-warehouse/internal/source"
)

// schedStore is a pointStore with per-dataset LastOK results, for the
// schedule tests. done, when non-nil, receives each recorded run's
// dataset name.
type schedStore struct {
	mu   sync.Mutex
	last map[string]runRecord
	ok   map[string]bool
	err  map[string]error
	runs []runRecord
	done chan string
}

func (s *schedStore) Points(ctx context.Context, dataset, since string) ([]storedPoint, error) {
	return nil, nil
}

func (s *schedStore) Insert(ctx context.Context, groupID, dataset, period string, rows []pointValue) (int, error) {
	return 0, nil
}

func (s *schedStore) Update(ctx context.Context, id string, value float64, groupID, period string) error {
	return nil
}

func (s *schedStore) Delete(ctx context.Context, id string) error {
	return nil
}

func (s *schedStore) LastOK(ctx context.Context, dataset string) (runRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err, ok := s.err[dataset]; ok {
		return runRecord{}, false, err
	}
	return s.last[dataset], s.ok[dataset], nil
}

func (s *schedStore) RecordRun(ctx context.Context, r runRecord) error {
	s.mu.Lock()
	s.runs = append(s.runs, r)
	s.mu.Unlock()
	if s.done != nil {
		s.done <- r.Dataset
	}
	return nil
}

func (s *schedStore) synced() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.runs))
	for _, r := range s.runs {
		out = append(out, r.Dataset)
	}
	return out
}

// schedSource is an empty source: no points, no rows through.
type schedSource struct{}

func (schedSource) Read(ctx context.Context, since time.Time) ([]source.Point, time.Time, error) {
	return nil, time.Time{}, nil
}

func newTestScheduler(store pointStore, open func(Dataset) (source.Source, error), now time.Time, hour int, logs *[]string) *scheduler {
	logfn := func(format string, args ...any) {
		*logs = append(*logs, fmt.Sprintf(format, args...))
	}
	return &scheduler{
		runner: &syncer{
			store:      store,
			open:       open,
			now:        func() time.Time { return now },
			windowDays: 14,
			logf:       logfn,
		},
		store:   store,
		now:     func() time.Time { return now },
		hour:    hour,
		logf:    logfn,
		running: map[string]bool{},
	}
}

func schedDataset(name string) Dataset {
	return Dataset{
		Name:    name,
		Metric:  "samples",
		GroupID: "3f2a9c4e-8b1d-4e6f-a2c7-5d9e0b1f4a6c",
		Period:  "day",
	}
}

func TestLastBoundary(t *testing.T) {
	cases := []struct {
		name string
		now  time.Time
		hour int
		want time.Time
	}{
		{
			"before the hour",
			time.Date(2026, 12, 16, 5, 59, 59, 0, time.UTC), 6,
			time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC),
		},
		{
			"exactly at the hour",
			time.Date(2026, 12, 16, 6, 0, 0, 0, time.UTC), 6,
			time.Date(2026, 12, 16, 6, 0, 0, 0, time.UTC),
		},
		{
			"after the hour",
			time.Date(2026, 12, 16, 6, 0, 1, 0, time.UTC), 6,
			time.Date(2026, 12, 16, 6, 0, 0, 0, time.UTC),
		},
		{
			"across midnight",
			time.Date(2026, 12, 16, 1, 30, 0, 0, time.UTC), 6,
			time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC),
		},
		{
			"month end",
			time.Date(2024, 3, 1, 3, 0, 0, 0, time.UTC), 6,
			time.Date(2024, 2, 29, 6, 0, 0, 0, time.UTC),
		},
		{
			"non-UTC input",
			time.Date(2026, 12, 16, 8, 0, 0, 0, time.FixedZone("JST", 9*3600)), 6,
			time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC),
		},
	}
	for _, c := range cases {
		if got := lastBoundary(c.now, c.hour); !got.Equal(c.want) {
			t.Errorf("%s: lastBoundary(%s, %d) = %s, want %s", c.name, c.now, c.hour, got, c.want)
		}
	}
}

func TestDue(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) // boundary: 06:00 the same day
	cases := []struct {
		name string
		last runRecord
		ok   bool
		want bool
	}{
		{"no ok run", runRecord{}, false, true},
		{
			"last ok before the boundary",
			runRecord{StartedAt: time.Date(2026, 12, 16, 5, 59, 59, 0, time.UTC)}, true, true,
		},
		{
			"last ok exactly at the boundary",
			runRecord{StartedAt: time.Date(2026, 12, 16, 6, 0, 0, 0, time.UTC)}, true, false,
		},
		{
			"last ok after the boundary",
			runRecord{StartedAt: time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC)}, true, false,
		},
		{
			"yesterday's ok run",
			runRecord{StartedAt: time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC)}, true, true,
		},
	}
	for _, c := range cases {
		if got := due(now, c.last, c.ok, 6); got != c.want {
			t.Errorf("%s: due = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestCheckSyncsOnlyDueDatasets(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) // boundary: 06:00 the same day
	datasets := []Dataset{
		schedDataset("a"), // last ok after the boundary: not due
		schedDataset("b"), // last ok before the boundary: due
		schedDataset("c"), // no ok run: due
		schedDataset("d"), // LastOK fails: due, the sync records the error
	}
	st := &schedStore{
		last: map[string]runRecord{
			"a": {StartedAt: time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC)},
			"b": {StartedAt: time.Date(2026, 12, 16, 5, 0, 0, 0, time.UTC)},
		},
		ok:  map[string]bool{"a": true, "b": true},
		err: map[string]error{"d": errors.New("omni down")},
	}
	var logs []string
	c := newTestScheduler(st, openSource(schedSource{}, nil), now, 6, &logs)
	c.check(context.Background(), datasets)
	want := []string{"b", "c", "d"}
	if got := st.synced(); !reflect.DeepEqual(got, want) {
		t.Errorf("synced = %v, want %v", got, want)
	}
}

func TestCheckSkipsRunningDataset(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	datasets := []Dataset{schedDataset("x"), schedDataset("y"), schedDataset("z")}
	st := &schedStore{} // no ok runs: all three due
	var logs []string
	c := newTestScheduler(st, openSource(schedSource{}, nil), now, 6, &logs)
	if !c.tryStart("y") {
		t.Fatal("tryStart(y) = false, want true")
	}
	c.check(context.Background(), datasets)
	want := []string{"x", "z"}
	if got := st.synced(); !reflect.DeepEqual(got, want) {
		t.Errorf("synced = %v, want %v", got, want)
	}
	found := false
	for _, l := range logs {
		if strings.Contains(l, "warehouse: y: already syncing; skipped") {
			found = true
		}
	}
	if !found {
		t.Errorf("logs = %v, want the skip line for y", logs)
	}
}
