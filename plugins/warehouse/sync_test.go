package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"example.com/omni-plugin-warehouse/internal/source"
)

type fakeStore struct {
	stored []storedPoint
	nextID int

	lastOK      runRecord
	haveLastOK  bool
	lastOKErr   error
	pointsErr   error
	insertErr   error
	updateErr   error
	updateErrAt int
	deleteErr   error
	deleteErrAt int
	recordErr   error

	pointsCalls int
	insertCalls int
	updateCalls int
	deleteCalls int

	pointsSince       []string
	inserted          [][]pointValue
	updated           []fakeUpdate
	deleted           []string
	recorded          []runRecord
	recordCtxErrs     []error
	recordHasDeadline []bool
	calls             []string

	onUpdate func()
}

type fakeUpdate struct {
	id      string
	value   float64
	groupID string
	period  string
}

func (f *fakeStore) Points(ctx context.Context, dataset, since string) ([]storedPoint, error) {
	f.calls = append(f.calls, "Points")
	f.pointsCalls++
	f.pointsSince = append(f.pointsSince, since)
	if f.pointsErr != nil {
		return nil, f.pointsErr
	}
	out := make([]storedPoint, 0, len(f.stored))
	for _, sp := range f.stored {
		if since == "" || sp.Key.Day >= since {
			out = append(out, sp)
		}
	}
	return out, nil
}

func (f *fakeStore) Insert(ctx context.Context, groupID, dataset, period string, rows []pointValue) (int, error) {
	f.calls = append(f.calls, "Insert")
	f.insertCalls++
	cp := append([]pointValue(nil), rows...)
	f.inserted = append(f.inserted, cp)
	if f.insertErr != nil {
		return 0, f.insertErr
	}
	for _, r := range rows {
		f.nextID++
		f.stored = append(f.stored, storedPoint{
			ID:      fmt.Sprintf("id-%d", f.nextID),
			GroupID: groupID,
			Period:  period,
			Key:     r.Key,
			Value:   r.Value,
		})
	}
	return len(rows), nil
}

func (f *fakeStore) Update(ctx context.Context, id string, value float64, groupID, period string) error {
	f.calls = append(f.calls, "Update")
	f.updateCalls++
	f.updated = append(f.updated, fakeUpdate{id: id, value: value, groupID: groupID, period: period})
	if f.onUpdate != nil {
		f.onUpdate()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.updateErr != nil && (f.updateErrAt == 0 || f.updateCalls == f.updateErrAt) {
		return f.updateErr
	}
	for i := range f.stored {
		if f.stored[i].ID == id {
			f.stored[i].Value = value
			f.stored[i].GroupID = groupID
			f.stored[i].Period = period
			return nil
		}
	}
	return nil
}

func (f *fakeStore) Delete(ctx context.Context, id string) error {
	f.calls = append(f.calls, "Delete")
	f.deleteCalls++
	f.deleted = append(f.deleted, id)
	if f.deleteErr != nil && (f.deleteErrAt == 0 || f.deleteCalls == f.deleteErrAt) {
		return f.deleteErr
	}
	for i := range f.stored {
		if f.stored[i].ID == id {
			f.stored = append(f.stored[:i], f.stored[i+1:]...)
			return nil
		}
	}
	return nil
}

func (f *fakeStore) LastOK(ctx context.Context, dataset string) (runRecord, bool, error) {
	f.calls = append(f.calls, "LastOK")
	if f.lastOKErr != nil {
		return runRecord{}, false, f.lastOKErr
	}
	return f.lastOK, f.haveLastOK, nil
}

func (f *fakeStore) RecordRun(ctx context.Context, r runRecord) error {
	f.calls = append(f.calls, "RecordRun")
	f.recorded = append(f.recorded, r)
	f.recordCtxErrs = append(f.recordCtxErrs, ctx.Err())
	_, hasDeadline := ctx.Deadline()
	f.recordHasDeadline = append(f.recordHasDeadline, hasDeadline)
	if f.recordErr != nil {
		return f.recordErr
	}
	return nil
}

func (f *fakeStore) resetCalls() {
	f.calls = nil
	f.pointsCalls, f.insertCalls, f.updateCalls, f.deleteCalls = 0, 0, 0, 0
	f.pointsSince = nil
	f.inserted = nil
	f.updated = nil
	f.deleted = nil
	f.recorded = nil
	f.recordCtxErrs = nil
	f.recordHasDeadline = nil
}

func (f *fakeStore) writeCalls() int {
	n := 0
	for _, c := range f.calls {
		if c == "Insert" || c == "Update" || c == "Delete" {
			n++
		}
	}
	return n
}

type fakeSource struct {
	points    []source.Point
	through   time.Time
	err       error
	readSince []time.Time
	readCalls int
}

func (f *fakeSource) Read(ctx context.Context, since time.Time) ([]source.Point, time.Time, error) {
	f.readCalls++
	f.readSince = append(f.readSince, since)
	if f.err != nil {
		return nil, time.Time{}, f.err
	}
	return f.points, f.through, nil
}

func syncTestNow() time.Time {
	return time.Date(2025, 3, 20, 6, 0, 0, 0, time.UTC)
}

func syncTestDataset() Dataset {
	return Dataset{
		Name:    "sample_counts",
		Metric:  "samples",
		GroupID: "3f2a9c4e-8b1d-4e6f-a2c7-5d9e0b1f4a6c",
		Period:  "day",
		Source: SourceConfig{
			Kind: "file",
			Path: "/var/lib/omni-warehouse/sample-counts.csv",
			Columns: map[string]string{
				"day":    "Created At",
				"value":  "#4",
				"region": "Region",
			},
		},
	}
}

func syncDay(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func syncPoint(day, metric string, value float64) source.Point {
	return source.Point{Day: syncDay(day), Metric: metric, Value: value}
}

func newTestSyncer(store pointStore, open func(Dataset) (source.Source, error), now time.Time, days int, logs *[]string) *syncer {
	return &syncer{
		store:      store,
		open:       open,
		now:        func() time.Time { return now },
		windowDays: days,
		logf: func(format string, args ...any) {
			*logs = append(*logs, fmt.Sprintf(format, args...))
		},
	}
}

func openSource(src source.Source, err error) func(Dataset) (source.Source, error) {
	return func(Dataset) (source.Source, error) {
		if err != nil {
			return nil, err
		}
		return src, nil
	}
}

func TestFirstRunIsFullLoad(t *testing.T) {
	d := syncTestDataset()
	store := &fakeStore{}
	src := &fakeSource{
		points: []source.Point{
			syncPoint("2024-12-01", "samples", 2),
			{Day: syncDay("2025-03-15"), Metric: "samples", Dims: source.Dims{Region: "west"}, Value: 5},
		},
		through: syncDay("2025-03-15"),
	}
	var logs []string
	s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

	r := s.syncDataset(context.Background(), d)

	if r.Outcome != "ok" {
		t.Fatalf("outcome = %q, detail = %q", r.Outcome, r.Detail)
	}
	if r.RowsRead != 2 || r.RowsWritten != 2 || r.RowsDeleted != 0 {
		t.Fatalf("counts = read %d written %d deleted %d", r.RowsRead, r.RowsWritten, r.RowsDeleted)
	}
	if r.GroupID != d.GroupID || r.Dataset != d.Name || r.Period != d.Period {
		t.Fatalf("record identity = %+v", r)
	}
	if r.ConfigHash != datasetHash(d) {
		t.Fatalf("ConfigHash = %q, want %q", r.ConfigHash, datasetHash(d))
	}
	if !r.StartedAt.Equal(syncTestNow()) || !r.FinishedAt.Equal(syncTestNow()) {
		t.Fatalf("times = %v .. %v", r.StartedAt, r.FinishedAt)
	}
	if r.DataThrough != "2025-03-15" {
		t.Fatalf("DataThrough = %q", r.DataThrough)
	}
	if len(src.readSince) != 1 || !src.readSince[0].IsZero() {
		t.Fatalf("Read since = %v, want zero time", src.readSince)
	}
	if len(store.pointsSince) != 1 || store.pointsSince[0] != "" {
		t.Fatalf("Points since = %v, want empty", store.pointsSince)
	}
	if store.insertCalls != 1 || len(store.inserted[0]) != 2 {
		t.Fatalf("insert calls = %d, rows = %v", store.insertCalls, store.inserted)
	}
	if len(store.recorded) != 1 || store.recorded[0].Outcome != "ok" {
		t.Fatalf("recorded = %+v", store.recorded)
	}
}

func TestResyncIsIdempotent(t *testing.T) {
	d := syncTestDataset()
	store := &fakeStore{}
	src := &fakeSource{
		points: []source.Point{
			{Day: syncDay("2025-03-15"), Metric: "samples", Dims: source.Dims{Region: "west"}, Value: 5},
		},
		through: syncDay("2025-03-15"),
	}
	var logs []string
	s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

	first := s.syncDataset(context.Background(), d)
	if first.Outcome != "ok" || first.RowsWritten != 1 {
		t.Fatalf("first run = %+v", first)
	}

	store.lastOK = first
	store.haveLastOK = true
	store.resetCalls()
	src.readCalls = 0
	src.readSince = nil

	second := s.syncDataset(context.Background(), d)
	if second.Outcome != "ok" {
		t.Fatalf("second outcome = %q, detail = %q", second.Outcome, second.Detail)
	}
	if second.RowsWritten != 0 || second.RowsDeleted != 0 {
		t.Fatalf("second counts = written %d deleted %d", second.RowsWritten, second.RowsDeleted)
	}
	if store.insertCalls != 0 || store.updateCalls != 0 || store.deleteCalls != 0 {
		t.Fatalf("second run writes = insert %d update %d delete %d (calls %v)",
			store.insertCalls, store.updateCalls, store.deleteCalls, store.calls)
	}
	if len(src.readSince) != 1 || src.readSince[0] != syncDay("2025-03-06") {
		t.Fatalf("second Read since = %v, want 2025-03-06", src.readSince)
	}
	if len(store.pointsSince) != 1 || store.pointsSince[0] != "2025-03-06" {
		t.Fatalf("second Points since = %v, want 2025-03-06", store.pointsSince)
	}
	if len(store.recorded) != 1 || store.recorded[0].Outcome != "ok" ||
		store.recorded[0].RowsWritten != 0 || store.recorded[0].RowsDeleted != 0 {
		t.Fatalf("recorded = %+v", store.recorded)
	}
}

func TestCorrectedDayReplacesValue(t *testing.T) {
	d := syncTestDataset()
	key := pointKey{Metric: "samples", Day: "2025-03-15"}
	store := &fakeStore{
		haveLastOK: true,
		lastOK:     runRecord{Dataset: d.Name, ConfigHash: datasetHash(d), Outcome: "ok"},
		stored:     []storedPoint{{ID: "id-1", GroupID: d.GroupID, Period: d.Period, Key: key, Value: 5}},
	}
	src := &fakeSource{
		points:  []source.Point{{Day: syncDay("2025-03-15"), Metric: "samples", Value: 7}},
		through: syncDay("2025-03-15"),
	}
	var logs []string
	s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

	r := s.syncDataset(context.Background(), d)

	if r.Outcome != "ok" || r.RowsWritten != 1 || r.RowsDeleted != 0 {
		t.Fatalf("record = %+v", r)
	}
	if store.insertCalls != 0 || store.updateCalls != 1 || store.deleteCalls != 0 {
		t.Fatalf("calls = %v", store.calls)
	}
	want := fakeUpdate{id: "id-1", value: 7, groupID: d.GroupID, period: d.Period}
	if store.updated[0] != want {
		t.Fatalf("update = %+v, want %+v", store.updated[0], want)
	}
	if store.stored[0].Value != 7 {
		t.Fatalf("stored value = %v, want 7", store.stored[0].Value)
	}
}

func TestRoundingHidesFloatNoise(t *testing.T) {
	d := syncTestDataset()
	key := pointKey{Metric: "samples", Day: "2025-03-15"}
	store := &fakeStore{
		haveLastOK: true,
		lastOK:     runRecord{Dataset: d.Name, ConfigHash: datasetHash(d), Outcome: "ok"},
		stored:     []storedPoint{{ID: "id-1", GroupID: d.GroupID, Period: d.Period, Key: key, Value: 1}},
	}
	src := &fakeSource{
		points:  []source.Point{{Day: syncDay("2025-03-15"), Metric: "samples", Value: 1.0000000001}},
		through: syncDay("2025-03-15"),
	}
	var logs []string
	s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

	r := s.syncDataset(context.Background(), d)

	if r.Outcome != "ok" || r.RowsWritten != 0 || r.RowsDeleted != 0 {
		t.Fatalf("record = %+v", r)
	}
	if store.updateCalls != 0 || store.insertCalls != 0 || store.deleteCalls != 0 {
		t.Fatalf("calls = %v", store.calls)
	}
}

func TestMissingKeyDeletedInsideWindowOnly(t *testing.T) {
	d := syncTestDataset()
	oldKey := pointKey{Metric: "samples", Day: "2025-02-01"}
	staleKey := pointKey{Metric: "samples", Day: "2025-03-10"}
	currentKey := pointKey{Metric: "samples", Day: "2025-03-15"}
	store := &fakeStore{
		haveLastOK: true,
		lastOK:     runRecord{Dataset: d.Name, ConfigHash: datasetHash(d), Outcome: "ok"},
		stored: []storedPoint{
			{ID: "old", GroupID: d.GroupID, Period: d.Period, Key: oldKey, Value: 3},
			{ID: "stale", GroupID: d.GroupID, Period: d.Period, Key: staleKey, Value: 4},
			{ID: "current", GroupID: d.GroupID, Period: d.Period, Key: currentKey, Value: 5},
		},
	}
	src := &fakeSource{
		points:  []source.Point{{Day: syncDay("2025-03-15"), Metric: "samples", Value: 5}},
		through: syncDay("2025-03-15"),
	}
	var logs []string
	s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

	r := s.syncDataset(context.Background(), d)

	if r.Outcome != "ok" || r.RowsRead != 1 || r.RowsWritten != 0 || r.RowsDeleted != 1 {
		t.Fatalf("record = %+v", r)
	}
	if store.deleteCalls != 1 || len(store.deleted) != 1 || store.deleted[0] != "stale" {
		t.Fatalf("deleted = %v", store.deleted)
	}
	if store.insertCalls != 0 || store.updateCalls != 0 {
		t.Fatalf("calls = %v", store.calls)
	}
	var ids []string
	for _, sp := range store.stored {
		ids = append(ids, sp.ID)
	}
	if strings.Join(ids, ",") != "old,current" {
		t.Fatalf("stored ids = %v, want old and current", ids)
	}
}

func TestWindowStart(t *testing.T) {
	plusFive := time.FixedZone("plus5", 5*60*60)
	cases := []struct {
		name   string
		now    time.Time
		days   int
		period string
		want   string
	}{
		{"day", time.Date(2025, 3, 20, 6, 0, 0, 0, time.UTC), 14, "day", "2025-03-06"},
		{"week", time.Date(2025, 3, 20, 6, 0, 0, 0, time.UTC), 14, "week", "2025-03-03"},
		{"month", time.Date(2025, 3, 20, 6, 0, 0, 0, time.UTC), 14, "month", "2025-03-01"},
		{"day across month end", time.Date(2025, 3, 5, 12, 0, 0, 0, time.UTC), 14, "day", "2025-02-19"},
		{"week across month end", time.Date(2025, 3, 5, 12, 0, 0, 0, time.UTC), 14, "week", "2025-02-17"},
		{"month across month end", time.Date(2025, 3, 5, 12, 0, 0, 0, time.UTC), 14, "month", "2025-02-01"},
		{"day across year end", time.Date(2025, 1, 5, 1, 0, 0, 0, time.UTC), 14, "day", "2024-12-22"},
		{"week across year end", time.Date(2025, 1, 5, 1, 0, 0, 0, time.UTC), 14, "week", "2024-12-16"},
		{"month across year end", time.Date(2025, 1, 5, 1, 0, 0, 0, time.UTC), 14, "month", "2024-12-01"},
		{"day at 23:59 UTC", time.Date(2025, 3, 20, 23, 59, 59, 0, time.UTC), 14, "day", "2025-03-06"},
		{"week at 23:59 UTC across year end", time.Date(2025, 1, 5, 23, 59, 59, 0, time.UTC), 14, "week", "2024-12-16"},
		{"month at 23:59 UTC across year end", time.Date(2025, 1, 5, 23, 59, 59, 0, time.UTC), 14, "month", "2024-12-01"},
		{"non-UTC time converted to UTC", time.Date(2025, 1, 6, 2, 0, 0, 0, plusFive), 14, "day", "2024-12-22"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := windowStart(tc.now, tc.days, tc.period)
			if got != tc.want {
				t.Fatalf("windowStart(%v, %d, %q) = %q, want %q", tc.now, tc.days, tc.period, got, tc.want)
			}
		})
	}
}

func TestFullLoadOnConfigChangeMovesPoints(t *testing.T) {
	d := syncTestDataset()
	oldGroup := "11111111-1111-1111-1111-111111111111"
	inSourceOld := pointKey{Metric: "samples", Day: "2025-01-10"}
	inSourceRecent := pointKey{Metric: "samples", Day: "2025-03-15"}
	goneOld := pointKey{Metric: "samples", Day: "2025-01-11"}
	store := &fakeStore{
		haveLastOK: true,
		lastOK:     runRecord{Dataset: d.Name, ConfigHash: "oldhash", Outcome: "ok"},
		stored: []storedPoint{
			{ID: "p1", GroupID: oldGroup, Period: "month", Key: inSourceOld, Value: 5},
			{ID: "p2", GroupID: oldGroup, Period: d.Period, Key: inSourceRecent, Value: 5},
			{ID: "p3", GroupID: oldGroup, Period: d.Period, Key: goneOld, Value: 9},
		},
	}
	src := &fakeSource{
		points: []source.Point{
			{Day: syncDay("2025-01-10"), Metric: "samples", Value: 5},
			{Day: syncDay("2025-03-15"), Metric: "samples", Value: 5},
		},
		through: syncDay("2025-03-15"),
	}
	var logs []string
	s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

	r := s.syncDataset(context.Background(), d)

	if r.Outcome != "ok" || r.RowsRead != 2 || r.RowsWritten != 2 || r.RowsDeleted != 1 {
		t.Fatalf("record = %+v", r)
	}
	if len(src.readSince) != 1 || !src.readSince[0].IsZero() {
		t.Fatalf("Read since = %v, want zero time for full load", src.readSince)
	}
	if len(store.pointsSince) != 1 || store.pointsSince[0] != "" {
		t.Fatalf("Points since = %v, want empty for full load", store.pointsSince)
	}
	if store.insertCalls != 0 || store.updateCalls != 2 || store.deleteCalls != 1 {
		t.Fatalf("calls = %v", store.calls)
	}
	if len(store.deleted) != 1 || store.deleted[0] != "p3" {
		t.Fatalf("deleted = %v, want p3 (before the window)", store.deleted)
	}
	for _, sp := range store.stored {
		if sp.GroupID != d.GroupID {
			t.Fatalf("stored %s group = %q, want %q", sp.ID, sp.GroupID, d.GroupID)
		}
		if sp.Period != d.Period {
			t.Fatalf("stored %s period = %q, want %q", sp.ID, sp.Period, d.Period)
		}
	}
}

func TestFailedReadKeepsDataAndRecordsError(t *testing.T) {
	d := syncTestDataset()
	key := pointKey{Metric: "samples", Day: "2025-03-15"}
	store := &fakeStore{
		haveLastOK: true,
		lastOK:     runRecord{Dataset: d.Name, ConfigHash: datasetHash(d), Outcome: "ok"},
		stored:     []storedPoint{{ID: "id-1", GroupID: d.GroupID, Period: d.Period, Key: key, Value: 5}},
	}
	src := &fakeSource{err: errors.New("read boom")}
	var logs []string
	s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

	r := s.syncDataset(context.Background(), d)

	if r.Outcome != "error" || r.Detail != "reading the source: read boom" {
		t.Fatalf("record = %+v", r)
	}
	if r.RowsRead != 0 || r.RowsWritten != 0 || r.RowsDeleted != 0 || r.DataThrough != "" {
		t.Fatalf("counts = %+v", r)
	}
	if store.writeCalls() != 0 || store.pointsCalls != 0 {
		t.Fatalf("calls = %v", store.calls)
	}
	if len(store.stored) != 1 || store.stored[0].ID != "id-1" || store.stored[0].Value != 5 {
		t.Fatalf("stored changed: %+v", store.stored)
	}
	if len(store.recorded) != 1 || store.recorded[0].Outcome != "error" {
		t.Fatalf("recorded = %+v", store.recorded)
	}
}

func TestOpenErrorRecordsError(t *testing.T) {
	d := syncTestDataset()
	store := &fakeStore{}
	src := &fakeSource{}
	var logs []string
	s := newTestSyncer(store, openSource(src, errors.New("open boom")), syncTestNow(), 14, &logs)

	r := s.syncDataset(context.Background(), d)

	if r.Outcome != "error" || r.Detail != "reading the source: open boom" {
		t.Fatalf("record = %+v", r)
	}
	if src.readCalls != 0 || store.pointsCalls != 0 || store.writeCalls() != 0 {
		t.Fatalf("calls: src reads %d store %v", src.readCalls, store.calls)
	}
	if len(store.recorded) != 1 || store.recorded[0].Detail != "reading the source: open boom" {
		t.Fatalf("recorded = %+v", store.recorded)
	}
}

func TestLastOKErrorRecordsError(t *testing.T) {
	d := syncTestDataset()
	store := &fakeStore{lastOKErr: errors.New("last ok boom")}
	src := &fakeSource{points: []source.Point{syncPoint("2025-03-15", "samples", 5)}}
	var logs []string
	s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

	r := s.syncDataset(context.Background(), d)

	if r.Outcome != "error" || r.Detail != "reading the last run: last ok boom" {
		t.Fatalf("record = %+v", r)
	}
	if src.readCalls != 0 || store.pointsCalls != 0 || store.writeCalls() != 0 {
		t.Fatalf("calls: src reads %d store %v", src.readCalls, store.calls)
	}
	if len(store.recorded) != 1 || store.recorded[0].Outcome != "error" {
		t.Fatalf("recorded = %+v", store.recorded)
	}
}

func TestEmptySourceChangesNothing(t *testing.T) {
	t.Run("stored rows in window", func(t *testing.T) {
		d := syncTestDataset()
		key := pointKey{Metric: "samples", Day: "2025-03-15"}
		store := &fakeStore{
			haveLastOK: true,
			lastOK:     runRecord{Dataset: d.Name, ConfigHash: datasetHash(d), Outcome: "ok"},
			stored:     []storedPoint{{ID: "id-1", GroupID: d.GroupID, Period: d.Period, Key: key, Value: 5}},
		}
		src := &fakeSource{}
		var logs []string
		s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

		r := s.syncDataset(context.Background(), d)

		if r.Outcome != "error" || r.Detail != "the source returned no rows; nothing was changed" {
			t.Fatalf("record = %+v", r)
		}
		if r.RowsRead != 0 || r.RowsWritten != 0 || r.RowsDeleted != 0 || r.DataThrough != "" {
			t.Fatalf("counts = %+v", r)
		}
		if store.writeCalls() != 0 {
			t.Fatalf("calls = %v", store.calls)
		}
		if len(store.stored) != 1 || store.stored[0].ID != "id-1" || store.stored[0].Value != 5 {
			t.Fatalf("stored changed: %+v", store.stored)
		}
		if len(store.recorded) != 1 || store.recorded[0].Outcome != "error" {
			t.Fatalf("recorded = %+v", store.recorded)
		}
	})

	t.Run("nothing stored", func(t *testing.T) {
		d := syncTestDataset()
		store := &fakeStore{}
		src := &fakeSource{}
		var logs []string
		s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

		r := s.syncDataset(context.Background(), d)

		if r.Outcome != "ok" || r.Detail != "" {
			t.Fatalf("record = %+v", r)
		}
		if r.RowsRead != 0 || r.RowsWritten != 0 || r.RowsDeleted != 0 || r.DataThrough != "" {
			t.Fatalf("counts = %+v", r)
		}
		if store.writeCalls() != 0 {
			t.Fatalf("calls = %v", store.calls)
		}
		if len(store.recorded) != 1 || store.recorded[0].Outcome != "ok" {
			t.Fatalf("recorded = %+v", store.recorded)
		}
	})
}

func TestWriteErrorRecordsPartialRun(t *testing.T) {
	d := syncTestDataset()
	keyA := pointKey{Metric: "samples", Day: "2025-03-10"}
	keyB := pointKey{Metric: "samples", Day: "2025-03-11"}
	keyD := pointKey{Metric: "samples", Day: "2025-03-12"}
	keyN := pointKey{Metric: "samples", Day: "2025-03-13"}
	store := &fakeStore{
		haveLastOK: true,
		lastOK:     runRecord{Dataset: d.Name, ConfigHash: datasetHash(d), Outcome: "ok"},
		stored: []storedPoint{
			{ID: "A", GroupID: d.GroupID, Period: d.Period, Key: keyA, Value: 1},
			{ID: "B", GroupID: d.GroupID, Period: d.Period, Key: keyB, Value: 1},
			{ID: "D", GroupID: d.GroupID, Period: d.Period, Key: keyD, Value: 1},
		},
		updateErr:   errors.New("update boom"),
		updateErrAt: 2,
	}
	src := &fakeSource{
		points: []source.Point{
			{Day: syncDay("2025-03-13"), Metric: "samples", Value: 5},
			{Day: syncDay("2025-03-10"), Metric: "samples", Value: 2},
			{Day: syncDay("2025-03-11"), Metric: "samples", Value: 2},
		},
		through: syncDay("2025-03-13"),
	}
	var logs []string
	s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

	r := s.syncDataset(context.Background(), d)

	if r.Outcome != "error" || r.Detail != "writing: update boom" {
		t.Fatalf("record = %+v", r)
	}
	if r.RowsRead != 3 || r.RowsWritten != 2 || r.RowsDeleted != 0 {
		t.Fatalf("counts = read %d written %d deleted %d", r.RowsRead, r.RowsWritten, r.RowsDeleted)
	}
	if store.insertCalls != 1 || len(store.inserted[0]) != 1 || store.inserted[0][0].Key != keyN {
		t.Fatalf("inserts = %+v", store.inserted)
	}
	if store.updateCalls != 2 {
		t.Fatalf("update calls = %d, want 2", store.updateCalls)
	}
	if store.deleteCalls != 0 {
		t.Fatalf("delete calls = %d, want 0", store.deleteCalls)
	}
	byID := map[string]storedPoint{}
	for _, sp := range store.stored {
		byID[sp.ID] = sp
	}
	if _, ok := byID["D"]; !ok {
		t.Fatalf("D should still be stored: %+v", store.stored)
	}
	if byID["A"].Value != 2 {
		t.Fatalf("A value = %v, want 2", byID["A"].Value)
	}
	if byID["B"].Value != 1 {
		t.Fatalf("B value = %v, want 1 (second update failed)", byID["B"].Value)
	}
	if len(store.recorded) != 1 || store.recorded[0].Outcome != "error" {
		t.Fatalf("recorded = %+v", store.recorded)
	}
}

func TestRecordRunErrorIsLogged(t *testing.T) {
	d := syncTestDataset()
	store := &fakeStore{recordErr: errors.New("record boom")}
	src := &fakeSource{through: syncDay("2025-03-15")}
	var logs []string
	s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

	r := s.syncDataset(context.Background(), d)

	if r.Outcome != "ok" {
		t.Fatalf("record = %+v", r)
	}
	want := "warehouse: sample_counts: recording the run failed: record boom"
	found := false
	runLines := 0
	for _, line := range logs {
		if line == want {
			found = true
		}
		if strings.Contains(line, "sample_counts") && strings.Contains(line, "outcome ok") {
			runLines++
		}
	}
	if !found {
		t.Fatalf("logs = %v, want line %q", logs, want)
	}
	if runLines != 1 {
		t.Fatalf("run log lines = %d, want 1 (logs %v)", runLines, logs)
	}
}

func TestRecordRunSurvivesCancel(t *testing.T) {
	d := syncTestDataset()
	key := pointKey{Metric: "samples", Day: "2025-03-15"}
	store := &fakeStore{
		haveLastOK: true,
		lastOK:     runRecord{Dataset: d.Name, ConfigHash: datasetHash(d), Outcome: "ok"},
		stored:     []storedPoint{{ID: "id-1", GroupID: d.GroupID, Period: d.Period, Key: key, Value: 1}},
	}
	src := &fakeSource{
		points:  []source.Point{{Day: syncDay("2025-03-15"), Metric: "samples", Value: 2}},
		through: syncDay("2025-03-15"),
	}
	var logs []string
	s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store.onUpdate = cancel

	r := s.syncDataset(ctx, d)

	if r.Outcome != "error" || r.Detail != "writing: context canceled" {
		t.Fatalf("record = %+v", r)
	}
	if len(store.recordCtxErrs) != 1 {
		t.Fatalf("RecordRun calls = %d, want 1", len(store.recordCtxErrs))
	}
	if store.recordCtxErrs[0] != nil {
		t.Fatalf("RecordRun context err = %v, want nil", store.recordCtxErrs[0])
	}
	if !store.recordHasDeadline[0] {
		t.Fatalf("RecordRun context has no deadline")
	}
}

func TestDataThroughEmptyWhenNoRows(t *testing.T) {
	d := syncTestDataset()
	store := &fakeStore{}
	src := &fakeSource{}
	var logs []string
	s := newTestSyncer(store, openSource(src, nil), syncTestNow(), 14, &logs)

	r := s.syncDataset(context.Background(), d)

	if r.Outcome != "ok" {
		t.Fatalf("record = %+v", r)
	}
	if r.RowsRead != 0 {
		t.Fatalf("RowsRead = %d, want 0", r.RowsRead)
	}
	if r.DataThrough != "" {
		t.Fatalf("DataThrough = %q, want empty", r.DataThrough)
	}
}

func TestDatasetHashChangesWithGroup(t *testing.T) {
	d1 := syncTestDataset()
	d2 := syncTestDataset()
	if datasetHash(d1) != datasetHash(d2) {
		t.Fatalf("equal datasets hashed %q and %q", datasetHash(d1), datasetHash(d2))
	}
	d3 := syncTestDataset()
	d3.GroupID = "11111111-1111-1111-1111-111111111111"
	if datasetHash(d1) == datasetHash(d3) {
		t.Fatalf("hash did not change with group_id: %q", datasetHash(d1))
	}
	if len(datasetHash(d1)) != 16 {
		t.Fatalf("hash %q has length %d, want 16", datasetHash(d1), len(datasetHash(d1)))
	}
}
