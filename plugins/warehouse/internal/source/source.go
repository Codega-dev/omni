package source

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Dims is the set of filter dimensions a point may carry.
type Dims struct {
	Customer   string
	Product    string
	SampleType string
	Scanner    string
	Region     string
	State      string
	Country    string
}

// Point is one aggregated metric value for one day and one key.
type Point struct {
	Day    time.Time
	Metric string
	Dims   Dims
	Value  float64
}

// Source reads points from a backing store.
type Source interface {
	Read(ctx context.Context, since time.Time) (points []Point, through time.Time, err error)
}

// FileSource reads a CSV export.
type FileSource struct {
	path    string
	columns map[string]string
	metric  string
	period  string
}

// NewFileSource validates its arguments and returns a source that reads path.
// It does not open the file.
func NewFileSource(path string, columns map[string]string, metric, period string) (*FileSource, error) {
	if period != "" && period != "day" && period != "week" && period != "month" {
		return nil, fmt.Errorf("period %q is not day, week or month", period)
	}
	if period == "" {
		period = "day"
	}
	if _, ok := columns["day"]; !ok {
		return nil, fmt.Errorf("columns must map day")
	}
	if _, ok := columns["value"]; !ok {
		return nil, fmt.Errorf("columns must map value")
	}
	for k := range columns {
		if !isColumnKey(k) {
			return nil, fmt.Errorf("column key %q is not one of the ten keys", k)
		}
	}
	metricSet := strings.TrimSpace(metric) != ""
	_, metricMapped := columns["metric"]
	if !metricSet && !metricMapped {
		return nil, fmt.Errorf("set metric or map a metric column")
	}
	cols := make(map[string]string, len(columns))
	for k, v := range columns {
		cols[k] = v
	}
	return &FileSource{
		path:    path,
		columns: cols,
		metric:  strings.TrimSpace(metric),
		period:  period,
	}, nil
}

func isColumnKey(key string) bool {
	for _, k := range []string{"day", "value", "metric", "customer", "product", "sample_type", "scanner", "region", "state", "country"} {
		if k == key {
			return true
		}
	}
	return false
}
