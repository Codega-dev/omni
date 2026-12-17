package source

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

func (s *FileSource) Read(ctx context.Context, since time.Time) ([]Point, time.Time, error) {
	f, err := os.Open(s.path)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%s: %v", s.path, err)
	}
	defer f.Close()

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%s: %v", s.path, err)
	}
	// strip one leading UTF-8 BOM
	if len(data) >= 3 && bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		data = data[3:]
	}

	r := csv.NewReader(bytes.NewReader(data))
	r.Comma = ','
	r.LazyQuotes = false
	r.FieldsPerRecord = -1

	header, err := r.Read()
	if err == io.EOF {
		return nil, time.Time{}, fmt.Errorf("%s: no header row", s.path)
	}
	if err != nil {
		if pe, ok := err.(*csv.ParseError); ok {
			return nil, time.Time{}, fmt.Errorf("%s: line %d: %v", s.path, pe.Line, pe.Err)
		}
		return nil, time.Time{}, fmt.Errorf("%s: %v", s.path, err)
	}

	m := len(header)

	// resolve mappings
	index := map[string]int{}
	// resolve in column key order for determinism
	keyOrder := []string{"day", "value", "metric", "customer", "product", "sample_type", "scanner", "region", "state", "country"}
	for _, key := range keyOrder {
		v, ok := s.columns[key]
		if !ok {
			continue
		}
		val := strings.TrimSpace(v)
		idx, rerr := resolveColumn(s.path, key, val, header)
		if rerr != nil {
			return nil, time.Time{}, rerr
		}
		index[key] = idx
	}
	// any extra keys already validated in constructor

	values := map[aggKey]float64{}
	var through time.Time
	hasThrough := false

	recordCount := 0
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			if pe, ok := err.(*csv.ParseError); ok {
				return nil, time.Time{}, fmt.Errorf("%s: line %d: %v", s.path, pe.Line, pe.Err)
			}
			return nil, time.Time{}, fmt.Errorf("%s: %v", s.path, err)
		}
		recordCount++
		lineNo := 1
		if len(rec) > 0 {
			ll, _ := r.FieldPos(0)
			lineNo = ll
		}

		if len(rec) != m {
			return nil, time.Time{}, fmt.Errorf("%s: line %d: %d fields, the header has %d", s.path, lineNo, len(rec), m)
		}

		// day
		dayCell := ""
		if idx, ok := index["day"]; ok {
			dayCell = rec[idx]
		}
		dayCell = strings.TrimSpace(dayCell)
		day, derr := parseDay(dayCell)
		if derr != nil {
			return nil, time.Time{}, fmt.Errorf("%s: line %d: column \"day\": not a date", s.path, lineNo)
		}
		day = alignDay(day, s.period)

		// value
		valueCell := ""
		if idx, ok := index["value"]; ok {
			valueCell = rec[idx]
		}
		valueCell = strings.TrimSpace(valueCell)
		if valueCell == "" {
			// skip record
			if recordCount%1000 == 0 {
				if cerr := ctx.Err(); cerr != nil {
					return nil, through, cerr
				}
			}
			continue
		}
		vstr := strings.ReplaceAll(valueCell, ",", "")
		v, verr := strconv.ParseFloat(vstr, 64)
		if verr != nil || isNaNOrInf(v) {
			return nil, time.Time{}, fmt.Errorf("%s: line %d: column \"value\": not a number", s.path, lineNo)
		}

		// metric
		metric := s.metric
		if idx, ok := index["metric"]; ok {
			metric = strings.TrimSpace(rec[idx])
			if metric == "" {
				return nil, time.Time{}, fmt.Errorf("%s: line %d: column \"metric\": blank", s.path, lineNo)
			}
		}

		// dims
		dims := Dims{}
		dimKeys := []string{"customer", "product", "sample_type", "scanner", "region", "state", "country"}
		fieldMap := map[string]*string{
			"customer":    &dims.Customer,
			"product":     &dims.Product,
			"sample_type": &dims.SampleType,
			"scanner":     &dims.Scanner,
			"region":      &dims.Region,
			"state":       &dims.State,
			"country":     &dims.Country,
		}
		for _, dk := range dimKeys {
			idx, ok := index[dk]
			if !ok {
				continue
			}
			cell := rec[idx]
			trimmed := strings.TrimSpace(cell)
			if trimmed == "" {
				*fieldMap[dk] = ""
				continue
			}
			if !utf8.ValidString(trimmed) {
				return nil, time.Time{}, fmt.Errorf("%s: line %d: column %q: not UTF-8", s.path, lineNo, dk)
			}
			*fieldMap[dk] = trimmed
		}

		key := aggKey{day: day, metric: metric, dims: dims}
		values[key] += v

		if !hasThrough || day.After(through) {
			through = day
			hasThrough = true
		}

		if recordCount%1000 == 0 {
			if cerr := ctx.Err(); cerr != nil {
				return nil, through, cerr
			}
		}
	}

	points := make([]Point, 0, len(values))
	for key, val := range values {
		if since.IsZero() || !key.day.Before(since) {
			points = append(points, Point{Day: key.day, Metric: key.metric, Dims: key.dims, Value: val})
		}
	}
	sort.Slice(points, func(i, j int) bool {
		if !points[i].Day.Equal(points[j].Day) {
			return points[i].Day.Before(points[j].Day)
		}
		if points[i].Metric != points[j].Metric {
			return points[i].Metric < points[j].Metric
		}
		if points[i].Dims.Customer != points[j].Dims.Customer {
			return points[i].Dims.Customer < points[j].Dims.Customer
		}
		if points[i].Dims.Product != points[j].Dims.Product {
			return points[i].Dims.Product < points[j].Dims.Product
		}
		if points[i].Dims.SampleType != points[j].Dims.SampleType {
			return points[i].Dims.SampleType < points[j].Dims.SampleType
		}
		if points[i].Dims.Scanner != points[j].Dims.Scanner {
			return points[i].Dims.Scanner < points[j].Dims.Scanner
		}
		if points[i].Dims.Region != points[j].Dims.Region {
			return points[i].Dims.Region < points[j].Dims.Region
		}
		if points[i].Dims.State != points[j].Dims.State {
			return points[i].Dims.State < points[j].Dims.State
		}
		return points[i].Dims.Country < points[j].Dims.Country
	})

	if !hasThrough {
		through = time.Time{}
	}
	return points, through, nil
}

type aggKey struct {
	day    time.Time
	metric string
	dims   Dims
}

func resolveColumn(path, key, val string, header []string) (int, error) {
	if strings.HasPrefix(val, "#") {
		rest := val[1:]
		n, err := strconv.Atoi(rest)
		if err != nil || n < 1 {
			// not a valid index; treat as header name? spec says #<n>; fallback no match
			// attempt name match
		} else {
			if n > len(header) {
				return 0, fmt.Errorf("%s: column %q: the header has %d columns", path, key, len(header))
			}
			return n - 1, nil
		}
	}
	// name match
	var matches []int
	for i, h := range header {
		if strings.EqualFold(strings.TrimSpace(h), val) {
			matches = append(matches, i)
		}
	}
	if len(matches) == 0 {
		return 0, fmt.Errorf("%s: column %q: no header %q", path, key, val)
	}
	if len(matches) > 1 {
		return 0, fmt.Errorf("%s: column %q: header %q appears %d times; map it by #<n>", path, key, val, len(matches))
	}
	return matches[0], nil
}

func parseDay(s string) (time.Time, error) {
	layouts := []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05Z07:00", "2006-01-02"}
	for _, l := range layouts {
		t, err := time.Parse(l, s)
		if err == nil {
			return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), nil
		}
	}
	return time.Time{}, fmt.Errorf("not a date")
}

func alignDay(t time.Time, period string) time.Time {
	switch period {
	case "week":
		wd := t.Weekday()
		daysBack := 0
		if wd == time.Sunday {
			daysBack = 6
		} else {
			daysBack = int(wd) - 1
		}
		return t.AddDate(0, 0, -daysBack)
	case "month":
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	default:
		return t
	}
}

func isNaNOrInf(v float64) bool {
	return math.IsNaN(v) || math.IsInf(v, 0)
}
