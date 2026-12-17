package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Dataset is one configured dataset: a summary export the data team
// publishes (or will publish), described by its source columns.
type Dataset struct {
	Name    string       `json:"name"`
	Metric  string       `json:"metric"`
	GroupID string       `json:"group_id"`
	Period  string       `json:"period"`
	Source  SourceConfig `json:"source"`
}

// SourceConfig describes where a dataset's rows come from: a file
// (kind "file") whose CSV headers are named or counted with #<n>.
type SourceConfig struct {
	Kind    string            `json:"kind"`
	Path    string            `json:"path"`
	Columns map[string]string `json:"columns"`
}

var (
	datasetNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	uuidRE        = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	columnKeys    = []string{"day", "value", "metric", "customer", "product", "sample_type", "scanner", "region", "state", "country"}
)

func isColumnKey(key string) bool {
	for _, k := range columnKeys {
		if k == key {
			return true
		}
	}
	return false
}

// loadDatasets reads and validates the datasets file: a JSON array of
// Dataset. It returns the datasets, or nil and the first reason.
func loadDatasets(path string) ([]Dataset, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Sprintf("no datasets configured: %s does not exist", path)
		}
		return nil, fmt.Sprintf("%s: %v", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var raw []Dataset
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Sprintf("%s: not a valid datasets file: %v", path, err)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Sprintf("%s: not a valid datasets file: data after array", path)
		}
		return nil, fmt.Sprintf("%s: not a valid datasets file: %v", path, err)
	}
	if len(raw) == 0 {
		return nil, fmt.Sprintf("no datasets configured in %s", path)
	}
	seen := map[string]int{}
	out := make([]Dataset, 0, len(raw))
	for i, d := range raw {
		ds, reason := validateDataset(d, i+1, seen)
		if reason != "" {
			return nil, reason
		}
		seen[ds.Name] = i + 1
		out = append(out, ds)
	}
	return out, ""
}

func validateDataset(d Dataset, n int, seen map[string]int) (Dataset, string) {
	name := d.Name
	if !datasetNameRE.MatchString(name) {
		return Dataset{}, fmt.Sprintf("dataset %d: name %q must match ^[a-z][a-z0-9_]{0,62}$", n, name)
	}
	if _, dup := seen[name]; dup {
		return Dataset{}, fmt.Sprintf("dataset %q: name repeats dataset %d", name, seen[name])
	}
	if !uuidRE.MatchString(d.GroupID) {
		return Dataset{}, fmt.Sprintf("dataset %q: group_id %q is not a UUID", name, d.GroupID)
	}
	if d.Period != "" && d.Period != "day" && d.Period != "week" && d.Period != "month" {
		return Dataset{}, fmt.Sprintf("dataset %q: period %q is not day, week or month", name, d.Period)
	}
	if d.Source.Kind == "" {
		return Dataset{}, fmt.Sprintf("dataset %q: source kind is missing", name)
	}
	if d.Source.Kind != "file" {
		return Dataset{}, fmt.Sprintf("dataset %q: source kind %q is not built yet", name, d.Source.Kind)
	}
	if d.Source.Path == "" || !filepath.IsAbs(d.Source.Path) {
		return Dataset{}, fmt.Sprintf("dataset %q: source path must be an absolute file path", name)
	}
	keys := make([]string, 0, len(d.Source.Columns))
	for k := range d.Source.Columns {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !isColumnKey(k) {
			return Dataset{}, fmt.Sprintf("dataset %q: column key %q is not one of day, value, metric, customer, product, sample_type, scanner, region, state, country", name, k)
		}
	}
	dayMapped, valueMapped, metricMapped := false, false, false
	for _, k := range keys {
		switch k {
		case "day":
			dayMapped = true
		case "value":
			valueMapped = true
		case "metric":
			metricMapped = true
		}
		v := strings.TrimSpace(d.Source.Columns[k])
		if v == "" {
			return Dataset{}, fmt.Sprintf("dataset %q: column %q is empty", name, k)
		}
		if strings.HasPrefix(v, "#") && !validColumnIndex(v) {
			return Dataset{}, fmt.Sprintf("dataset %q: column %q: %q is not #<n> with n from 1", name, k, d.Source.Columns[k])
		}
	}
	if !dayMapped || !valueMapped {
		return Dataset{}, fmt.Sprintf("dataset %q: columns must map day and value", name)
	}
	metricSet := strings.TrimSpace(d.Metric) != ""
	if !metricSet && !metricMapped {
		return Dataset{}, fmt.Sprintf("dataset %q: set metric or map a metric column", name)
	}
	if metricSet && metricMapped {
		return Dataset{}, fmt.Sprintf("dataset %q: set metric or map a metric column, not both", name)
	}
	period := d.Period
	if period == "" {
		period = "day"
	}
	return Dataset{
		Name:    name,
		Metric:  strings.TrimSpace(d.Metric),
		GroupID: strings.ToLower(d.GroupID),
		Period:  period,
		Source: SourceConfig{
			Kind:    d.Source.Kind,
			Path:    d.Source.Path,
			Columns: d.Source.Columns,
		},
	}, ""
}

func validColumnIndex(v string) bool {
	rest := v[1:]
	if rest == "" || strings.TrimLeft(rest, "0123456789") != "" {
		return false
	}
	n, err := strconv.Atoi(rest)
	return err == nil && n >= 1
}
