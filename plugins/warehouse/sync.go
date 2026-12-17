package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"time"
	"unicode/utf8"

	"example.com/omni-plugin-warehouse/internal/source"
)

// datasetHash is the first 16 hex characters of the SHA-256 of the
// dataset's JSON encoding. Struct fields encode in order and map keys are
// sorted, so the hash is stable for equal datasets.
func datasetHash(d Dataset) string {
	b, err := json.Marshal(d)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// windowStart is the UTC calendar date of now minus days days, moved back
// to that week's Monday for period "week" and to the first of its month
// for period "month", formatted "2006-01-02".
func windowStart(now time.Time, days int, period string) string {
	t := now.UTC().AddDate(0, 0, -days)
	t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	switch period {
	case "week":
		weekday := (int(t.Weekday()) + 6) % 7 // Monday is 0
		t = t.AddDate(0, 0, -weekday)
	case "month":
		t = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	return t.Format("2006-01-02")
}

// syncer syncs one configured dataset at a time into a pointStore.
type syncer struct {
	store      pointStore
	open       func(Dataset) (source.Source, error)
	now        func() time.Time
	windowDays int
	logf       func(format string, args ...any)
}

const (
	dateLayout    = "2006-01-02"
	detailMaxLen  = 500
	roundScale    = 1e6
	recordTimeout = 10 * time.Second
)

// syncDataset runs one dataset sync and records the run. It stops at the
// first failure and returns the record it tried to record.
func (s *syncer) syncDataset(ctx context.Context, d Dataset) runRecord {
	started := s.now().UTC()
	r := runRecord{
		GroupID:    d.GroupID,
		Dataset:    d.Name,
		Period:     d.Period,
		ConfigHash: datasetHash(d),
		StartedAt:  started,
	}

	last, haveLast, err := s.store.LastOK(ctx, d.Name)
	if err != nil {
		return s.finish(ctx, r, "error", "reading the last run: "+err.Error())
	}

	full := !haveLast || last.ConfigHash != r.ConfigHash
	since := ""
	readSince := time.Time{}
	if !full {
		since = windowStart(started, s.windowDays, d.Period)
		readSince, _ = time.Parse(dateLayout, since)
	}

	src, err := s.open(d)
	if err != nil {
		return s.finish(ctx, r, "error", "reading the source: "+err.Error())
	}
	points, through, err := src.Read(ctx, readSince)
	if err != nil {
		return s.finish(ctx, r, "error", "reading the source: "+err.Error())
	}
	r.RowsRead = len(points)
	if !through.IsZero() {
		r.DataThrough = through.UTC().Format(dateLayout)
	}

	stored, err := s.store.Points(ctx, d.Name, since)
	if err != nil {
		return s.finish(ctx, r, "error", "reading stored points: "+err.Error())
	}

	if len(points) == 0 && len(stored) > 0 {
		return s.finish(ctx, r, "error", "the source returned no rows; nothing was changed")
	}
	if len(points) == 0 && len(stored) == 0 {
		return s.finish(ctx, r, "ok", "")
	}

	order := make([]pointKey, 0, len(points))
	sourceVals := make(map[pointKey]float64, len(points))
	for _, p := range points {
		k := sourcePointKey(p)
		if _, ok := sourceVals[k]; !ok {
			order = append(order, k)
		}
		sourceVals[k] += p.Value
	}

	storedByKey := make(map[pointKey]storedPoint, len(stored))
	for _, sp := range stored {
		storedByKey[sp.Key] = sp
	}

	inserts := make([]pointValue, 0)
	for _, k := range order {
		if _, ok := storedByKey[k]; !ok {
			inserts = append(inserts, pointValue{Key: k, Value: sourceVals[k]})
		}
	}

	type updateOp struct {
		id    string
		value float64
	}
	updates := make([]updateOp, 0)
	for _, sp := range stored {
		v, ok := sourceVals[sp.Key]
		if !ok {
			continue
		}
		if !sameRounded(sp.Value, v) || sp.GroupID != d.GroupID || sp.Period != d.Period {
			updates = append(updates, updateOp{id: sp.ID, value: v})
		}
	}

	deletes := make([]storedPoint, 0)
	for _, sp := range stored {
		if _, ok := sourceVals[sp.Key]; !ok {
			deletes = append(deletes, sp)
		}
	}

	if len(inserts) > 0 {
		n, err := s.store.Insert(ctx, d.GroupID, d.Name, d.Period, inserts)
		r.RowsWritten += n
		if err != nil {
			return s.finish(ctx, r, "error", "writing: "+err.Error())
		}
	}
	for _, u := range updates {
		if err := s.store.Update(ctx, u.id, u.value, d.GroupID, d.Period); err != nil {
			return s.finish(ctx, r, "error", "writing: "+err.Error())
		}
		r.RowsWritten++
	}
	for _, sp := range deletes {
		if err := s.store.Delete(ctx, sp.ID); err != nil {
			return s.finish(ctx, r, "error", "writing: "+err.Error())
		}
		r.RowsDeleted++
	}

	return s.finish(ctx, r, "ok", "")
}

func (s *syncer) finish(ctx context.Context, r runRecord, outcome, detail string) runRecord {
	r.Outcome = outcome
	r.Detail = truncateDetail(detail)
	r.FinishedAt = s.now().UTC()
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	if err := s.store.RecordRun(rctx, r); err != nil {
		if s.logf != nil {
			s.logf("warehouse: %s: recording the run failed: %v", r.Dataset, err)
		}
	}
	if s.logf != nil {
		s.logf("warehouse: %s: outcome %s: %d read, %d written, %d deleted",
			r.Dataset, r.Outcome, r.RowsRead, r.RowsWritten, r.RowsDeleted)
	}
	return r
}

func sourcePointKey(p source.Point) pointKey {
	return pointKey{
		Metric:     p.Metric,
		Day:        p.Day.UTC().Format(dateLayout),
		Customer:   p.Dims.Customer,
		Product:    p.Dims.Product,
		SampleType: p.Dims.SampleType,
		Scanner:    p.Dims.Scanner,
		Region:     p.Dims.Region,
		State:      p.Dims.State,
		Country:    p.Dims.Country,
	}
}

func sameRounded(a, b float64) bool {
	return math.Round(a*roundScale) == math.Round(b*roundScale)
}

func truncateDetail(s string) string {
	if len(s) <= detailMaxLen {
		return s
	}
	s = s[:detailMaxLen]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
