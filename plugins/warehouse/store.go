package main

import (
	"context"
	"fmt"
	"time"

	"example.com/omni/plugin"
)

// pointKey identifies one stored total. Day is "2006-01-02".
type pointKey struct {
	Metric, Day, Customer, Product, SampleType, Scanner, Region, State, Country string
}

// pointValue is one row to store: its key and the total.
type pointValue struct {
	Key   pointKey
	Value float64
}

// storedPoint is a row as it comes back from the server.
type storedPoint struct {
	ID, GroupID, Period string
	Key                 pointKey
	Value               float64
}

// runRecord is one warehouse run: what ran, when, and what it touched.
type runRecord struct {
	GroupID, Dataset, Period, ConfigHash, Outcome, Detail string
	StartedAt, FinishedAt                                 time.Time
	RowsRead, RowsWritten, RowsDeleted                    int
	DataThrough                                           string // "2006-01-02", or "" when the source had no rows
}

// pointStore is the storage contract the dataset sync works against.
// Keys are plain strings so the store does not depend on the CSV reader.
type pointStore interface {
	Points(ctx context.Context, dataset, since string) ([]storedPoint, error)
	Insert(ctx context.Context, groupID, dataset, period string, rows []pointValue) (int, error)
	Update(ctx context.Context, id string, value float64, groupID, period string) error
	Delete(ctx context.Context, id string) error
	LastOK(ctx context.Context, dataset string) (runRecord, bool, error)
	RecordRun(ctx context.Context, r runRecord) error
}

var _ pointStore = (*gqlStore)(nil)

// gqlStore persists points and runs through the server's generated
// GraphQL API: the list fields metricPoints / warehouseRuns and the
// generated create / bulk / update / delete mutations, named per
// fieldGQLName (camelCase of each DSL column).
type gqlStore struct {
	client *plugin.Client
}

func newGQLStore(c *plugin.Client) *gqlStore { return &gqlStore{client: c} }

const (
	pointPageSize = 1000
	insertBatch   = 500
)

// pointsDoc reads one page of a dataset's points, oldest id first.
// Two documents: with and without the day filter, so a caller that
// syncs from a day on sends neither a null nor an unused variable.
const pointsDocWithSince = `query($dataset: String!, $since: Date!, $offset: Int!) { metricPoints(filter: {dataset: {_eq: $dataset}, day: {_gte: $since}}, orderBy: [{field: ID, direction: ASC}], limit: 1000, offset: $offset) { id groupId period day metric customer product sampleType scanner region state country value } }`

const pointsDocNoSince = `query($dataset: String!, $offset: Int!) { metricPoints(filter: {dataset: {_eq: $dataset}}, orderBy: [{field: ID, direction: ASC}], limit: 1000, offset: $offset) { id groupId period day metric customer product sampleType scanner region state country value } }`

const createMetricPointsBulkDoc = `mutation($input: [MetricPointsCreateInput!]!) { createMetricPointsBulk(input: $input) { id } }`

const updateMetricPointsDoc = `mutation($id: ID!, $input: MetricPointsUpdateInput!) { updateMetricPoints(id: $id, input: $input) { id } }`

const deleteMetricPointsDoc = `mutation($id: ID!) { deleteMetricPoints(id: $id) }`

const lastOKRunDoc = `query($dataset: String!) { warehouseRuns(filter: {dataset: {_eq: $dataset}, outcome: {_eq: ok}}, orderBy: [{field: STARTED_AT, direction: DESC}], limit: 1) { id groupId dataset period configHash startedAt finishedAt outcome rowsRead rowsWritten rowsDeleted dataThrough detail } }`

const createWarehouseRunsDoc = `mutation($input: WarehouseRunsCreateInput!) { createWarehouseRuns(input: $input) { id } }`

// pointRow is one metricPoints row on the wire; every column the
// store selects, named by its GraphQL (camelCase) field.
type pointRow struct {
	ID         string  `json:"id"`
	GroupID    string  `json:"groupId"`
	Period     string  `json:"period"`
	Day        string  `json:"day"`
	Metric     string  `json:"metric"`
	Customer   string  `json:"customer"`
	Product    string  `json:"product"`
	SampleType string  `json:"sampleType"`
	Scanner    string  `json:"scanner"`
	Region     string  `json:"region"`
	State      string  `json:"state"`
	Country    string  `json:"country"`
	Value      float64 `json:"value"`
}

// Points reads every row of a dataset, paging until a page comes back
// short. An empty since reads from the first row; a non-empty one (a
// "2006-01-02" day) filters day >= since.
func (g *gqlStore) Points(ctx context.Context, dataset, since string) ([]storedPoint, error) {
	var out []storedPoint
	for offset := 0; ; {
		var page struct {
			MetricPoints []pointRow `json:"metricPoints"`
		}
		var err error
		if since == "" {
			err = g.client.Mutation(ctx, pointsDocNoSince,
				map[string]any{"dataset": dataset, "offset": offset}, &page)
		} else {
			err = g.client.Mutation(ctx, pointsDocWithSince,
				map[string]any{"dataset": dataset, "since": since, "offset": offset}, &page)
		}
		if err != nil {
			return nil, fmt.Errorf("metricPoints: %w", err)
		}
		for _, r := range page.MetricPoints {
			out = append(out, storedPoint{
				ID: r.ID, GroupID: r.GroupID, Period: r.Period,
				Key: pointKey{
					Metric: r.Metric, Day: r.Day, Customer: r.Customer, Product: r.Product,
					SampleType: r.SampleType, Scanner: r.Scanner, Region: r.Region,
					State: r.State, Country: r.Country,
				},
				Value: r.Value,
			})
		}
		if len(page.MetricPoints) < pointPageSize {
			return out, nil
		}
		offset += pointPageSize
	}
}

// Insert stores rows through createMetricPointsBulk, in batches of 500
// in the order given. It returns the number of rows in batches that
// succeeded; on a failed batch it returns that number and the error
// and sends no further batch — the server inserts row by row, so a
// failed bulk call may have stored some of its rows.
func (g *gqlStore) Insert(ctx context.Context, groupID, dataset, period string, rows []pointValue) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	inserted := 0
	for start := 0; start < len(rows); start += insertBatch {
		end := start + insertBatch
		if end > len(rows) {
			end = len(rows)
		}
		input := make([]map[string]any, 0, end-start)
		for _, r := range rows[start:end] {
			input = append(input, map[string]any{
				"groupId":    groupID,
				"dataset":    dataset,
				"metric":     r.Key.Metric,
				"day":        r.Key.Day,
				"period":     period,
				"customer":   r.Key.Customer,
				"product":    r.Key.Product,
				"sampleType": r.Key.SampleType,
				"scanner":    r.Key.Scanner,
				"region":     r.Key.Region,
				"state":      r.Key.State,
				"country":    r.Key.Country,
				"value":      r.Value,
			})
		}
		var out struct {
			CreateMetricPointsBulk []struct {
				ID string `json:"id"`
			} `json:"createMetricPointsBulk"`
		}
		if err := g.client.Mutation(ctx, createMetricPointsBulkDoc,
			map[string]any{"input": input}, &out); err != nil {
			return inserted, fmt.Errorf("createMetricPointsBulk: %w", err)
		}
		inserted += end - start
	}
	return inserted, nil
}

// Update patches one point's value, group and period. A null result
// means no row has the id.
func (g *gqlStore) Update(ctx context.Context, id string, value float64, groupID, period string) error {
	var out struct {
		UpdateMetricPoints *struct {
			ID string `json:"id"`
		} `json:"updateMetricPoints"`
	}
	err := g.client.Mutation(ctx, updateMetricPointsDoc, map[string]any{
		"id":    id,
		"input": map[string]any{"value": value, "groupId": groupID, "period": period},
	}, &out)
	if err != nil {
		return fmt.Errorf("updateMetricPoints: %w", err)
	}
	if out.UpdateMetricPoints == nil {
		return fmt.Errorf("metric point %s not found", id)
	}
	return nil
}

// Delete removes one point; any GraphQL error is returned.
func (g *gqlStore) Delete(ctx context.Context, id string) error {
	var out struct {
		DeleteMetricPoints bool `json:"deleteMetricPoints"`
	}
	if err := g.client.Mutation(ctx, deleteMetricPointsDoc,
		map[string]any{"id": id}, &out); err != nil {
		return fmt.Errorf("deleteMetricPoints: %w", err)
	}
	return nil
}

// LastOK returns the most recent run of a dataset that ended ok,
// newest start first. No row is (runRecord{}, false, nil). Times
// arrive as RFC 3339; a null dataThrough is "".
func (g *gqlStore) LastOK(ctx context.Context, dataset string) (runRecord, bool, error) {
	var out struct {
		WarehouseRuns []struct {
			ID          string  `json:"id"`
			GroupID     string  `json:"groupId"`
			Dataset     string  `json:"dataset"`
			Period      string  `json:"period"`
			ConfigHash  string  `json:"configHash"`
			StartedAt   string  `json:"startedAt"`
			FinishedAt  string  `json:"finishedAt"`
			Outcome     string  `json:"outcome"`
			RowsRead    int     `json:"rowsRead"`
			RowsWritten int     `json:"rowsWritten"`
			RowsDeleted int     `json:"rowsDeleted"`
			DataThrough *string `json:"dataThrough"`
			Detail      string  `json:"detail"`
		} `json:"warehouseRuns"`
	}
	if err := g.client.Mutation(ctx, lastOKRunDoc,
		map[string]any{"dataset": dataset}, &out); err != nil {
		return runRecord{}, false, fmt.Errorf("warehouseRuns: %w", err)
	}
	if len(out.WarehouseRuns) == 0 {
		return runRecord{}, false, nil
	}
	r := out.WarehouseRuns[0]
	rec := runRecord{
		GroupID: r.GroupID, Dataset: r.Dataset, Period: r.Period,
		ConfigHash: r.ConfigHash, Outcome: r.Outcome,
		RowsRead: r.RowsRead, RowsWritten: r.RowsWritten, RowsDeleted: r.RowsDeleted,
		Detail: r.Detail,
	}
	if r.DataThrough != nil {
		rec.DataThrough = *r.DataThrough
	}
	started, err := time.Parse(time.RFC3339, r.StartedAt)
	if err != nil {
		return runRecord{}, false, fmt.Errorf("warehouseRuns: parse startedAt: %w", err)
	}
	finished, err := time.Parse(time.RFC3339, r.FinishedAt)
	if err != nil {
		return runRecord{}, false, fmt.Errorf("warehouseRuns: parse finishedAt: %w", err)
	}
	rec.StartedAt, rec.FinishedAt = started, finished
	return rec, true, nil
}

// RecordRun stores one run. Times go as RFC 3339 in UTC; a DataThrough
// of "" is sent as null — the source had no rows.
func (g *gqlStore) RecordRun(ctx context.Context, r runRecord) error {
	input := map[string]any{
		"groupId":     r.GroupID,
		"dataset":     r.Dataset,
		"period":      r.Period,
		"configHash":  r.ConfigHash,
		"startedAt":   r.StartedAt.UTC().Format(time.RFC3339),
		"finishedAt":  r.FinishedAt.UTC().Format(time.RFC3339),
		"outcome":     r.Outcome,
		"rowsRead":    r.RowsRead,
		"rowsWritten": r.RowsWritten,
		"rowsDeleted": r.RowsDeleted,
		"detail":      r.Detail,
		"dataThrough": nil,
	}
	if r.DataThrough != "" {
		input["dataThrough"] = r.DataThrough
	}
	var out struct {
		CreateWarehouseRuns *struct {
			ID string `json:"id"`
		} `json:"createWarehouseRuns"`
	}
	if err := g.client.Mutation(ctx, createWarehouseRunsDoc,
		map[string]any{"input": input}, &out); err != nil {
		return fmt.Errorf("createWarehouseRuns: %w", err)
	}
	if out.CreateWarehouseRuns == nil || out.CreateWarehouseRuns.ID == "" {
		return fmt.Errorf("createWarehouseRuns: no row returned")
	}
	return nil
}
