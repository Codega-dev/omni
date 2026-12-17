package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const validExample = `[{"name": "sample_counts", "metric": "samples", "group_id": "3f2a9c4e-8b1d-4e6f-a2c7-5d9e0b1f4a6c", "period": "month", "source": {"kind": "file", "path": "/var/lib/omni-warehouse/sample-counts.csv", "columns": {"customer": "Company Name", "sample_type": "Sample Type", "day": "Created At Month", "value": "#4"}}}]`

const baseDataset = `{"name": "sample_counts", "metric": "samples", "group_id": "3f2a9c4e-8b1d-4e6f-a2c7-5d9e0b1f4a6c", "period": "month", "source": {"kind": "file", "path": "/var/lib/omni-warehouse/sample-counts.csv", "columns": {"day": "Created At Month", "value": "#4", "customer": "Company Name"}}}`

func wrapArray(inner string) string {
	return "[" + inner + "]"
}

func TestLoadDatasetsReasons(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.json")
	cases := []struct {
		name    string
		path    string
		content string
		want    string
	}{
		{"missing file", missing, "", "no datasets configured: " + missing + " does not exist"},
		{"read error", dir, "", dir + ": read " + dir + ": is a directory"},
		{"not json", missing, "{", missing + ": not a valid datasets file: unexpected EOF"},
		{"unknown field", missing, `[{"name": "x", "bogus": 1}]`, missing + `: not a valid datasets file: json: unknown field "bogus"`},
		{"data after array", missing, "[] []", missing + ": not a valid datasets file: data after array"},
		{"empty array", missing, "[]", "no datasets configured in " + missing},
		{"bad name", missing, wrapArray(strings.Replace(baseDataset, `"name": "sample_counts"`, `"name": "Sample"`, 1)), `dataset 1: name "Sample" must match ^[a-z][a-z0-9_]{0,62}$`},
		{"duplicate name", missing, wrapArray(baseDataset + "," + baseDataset), `dataset "sample_counts": name repeats dataset 1`},
		{"bad group_id", missing, wrapArray(strings.Replace(baseDataset, "3f2a9c4e-8b1d-4e6f-a2c7-5d9e0b1f4a6c", "not-a-uuid", 1)), `dataset "sample_counts": group_id "not-a-uuid" is not a UUID`},
		{"bad period", missing, wrapArray(strings.Replace(baseDataset, `"period": "month"`, `"period": "yearly"`, 1)), `dataset "sample_counts": period "yearly" is not day, week or month`},
		{"missing kind", missing, wrapArray(strings.Replace(baseDataset, `"kind": "file", `, ``, 1)), `dataset "sample_counts": source kind is missing`},
		{"unbuilt kind", missing, wrapArray(strings.Replace(baseDataset, `"kind": "file"`, `"kind": "redshift"`, 1)), `dataset "sample_counts": source kind "redshift" is not built yet`},
		{"relative path", missing, wrapArray(strings.Replace(baseDataset, `/var/lib/omni-warehouse/sample-counts.csv`, `sample-counts.csv`, 1)), `dataset "sample_counts": source path must be an absolute file path`},
		{"bad column key", missing, wrapArray(strings.Replace(baseDataset, `"customer": "Company Name"`, `"bogus": "x"`, 1)), `dataset "sample_counts": column key "bogus" is not one of day, value, metric, customer, product, sample_type, scanner, region, state, country`},
		{"empty column", missing, wrapArray(strings.Replace(baseDataset, `"customer": "Company Name"`, `"customer": ""`, 1)), `dataset "sample_counts": column "customer" is empty`},
		{"bad index", missing, wrapArray(strings.Replace(baseDataset, `"value": "#4"`, `"value": "#x"`, 1)), `dataset "sample_counts": column "value": "#x" is not #<n> with n from 1`},
		{"missing day", missing, wrapArray(strings.Replace(baseDataset, `"day": "Created At Month", `, ``, 1)), `dataset "sample_counts": columns must map day and value`},
		{"missing value", missing, wrapArray(strings.Replace(baseDataset, `"value": "#4", `, ``, 1)), `dataset "sample_counts": columns must map day and value`},
		{"no metric", missing, wrapArray(strings.Replace(baseDataset, `"metric": "samples", `, ``, 1)), `dataset "sample_counts": set metric or map a metric column`},
		{"metric and column", missing, wrapArray(strings.Replace(baseDataset, `"customer": "Company Name"`, `"customer": "Company Name", "metric": "Metric"`, 1)), `dataset "sample_counts": set metric or map a metric column, not both`},
	}
	for _, tc := range cases {
		path := tc.path
		if tc.path == missing && tc.content != "" {
			if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
				t.Fatalf("%s: write: %v", tc.name, err)
			}
		}
		ds, reason := loadDatasets(path)
		if reason != tc.want {
			t.Errorf("%s: reason = %q, want %q", tc.name, reason, tc.want)
			continue
		}
		if reason == "" && (ds == nil || len(ds) != 1) {
			t.Errorf("%s: want one dataset, got %v", tc.name, ds)
		}
		if reason != "" && ds != nil {
			t.Errorf("%s: reason %q but ds = %v", tc.name, reason, ds)
		}
	}
}

func TestLoadDatasetsValid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "datasets.json")
	if err := os.WriteFile(path, []byte(validExample), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	ds, reason := loadDatasets(path)
	if reason != "" {
		t.Fatalf("loadDatasets: %v", reason)
	}
	want := []Dataset{{
		Name:    "sample_counts",
		Metric:  "samples",
		GroupID: "3f2a9c4e-8b1d-4e6f-a2c7-5d9e0b1f4a6c",
		Period:  "month",
		Source: SourceConfig{
			Kind:    "file",
			Path:    "/var/lib/omni-warehouse/sample-counts.csv",
			Columns: map[string]string{"customer": "Company Name", "sample_type": "Sample Type", "day": "Created At Month", "value": "#4"},
		},
	}}
	if !reflect.DeepEqual(ds, want) {
		t.Errorf("datasets = %+v, want %+v", ds, want)
	}
}

func TestLoadDatasetsNormalization(t *testing.T) {
	dir := t.TempDir()
	emptyPeriod := filepath.Join(dir, "empty-period.json")
	content := `[{"name": "sample_counts", "metric": " samples ", "group_id": "3f2a9c4e-8b1d-4e6f-a2c7-5d9e0b1f4a6c", "source": {"kind": "file", "path": "/var/lib/omni-warehouse/sample-counts.csv", "columns": {"day": "D", "value": "#4"}}}]`
	if err := os.WriteFile(emptyPeriod, []byte(content), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	ds, reason := loadDatasets(emptyPeriod)
	if reason != "" {
		t.Fatalf("loadDatasets: %v", reason)
	}
	if ds[0].Period != "day" {
		t.Errorf("Period = %q, want day", ds[0].Period)
	}
	if ds[0].Metric != "samples" {
		t.Errorf("Metric = %q, want samples", ds[0].Metric)
	}

	upperGroup := filepath.Join(dir, "upper-group.json")
	content = `[{"name": "sample_counts", "metric": "samples", "group_id": "3F2A9C4E-8B1D-4E6F-A2C7-5D9E0B1F4A6C", "source": {"kind": "file", "path": "/var/lib/omni-warehouse/sample-counts.csv", "columns": {"day": "D", "value": "#4"}}}]`
	if err := os.WriteFile(upperGroup, []byte(content), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	ds, reason = loadDatasets(upperGroup)
	if reason != "" {
		t.Fatalf("loadDatasets: %v", reason)
	}
	if ds[0].GroupID != "3f2a9c4e-8b1d-4e6f-a2c7-5d9e0b1f4a6c" {
		t.Errorf("GroupID = %q, want lower-cased", ds[0].GroupID)
	}
}
