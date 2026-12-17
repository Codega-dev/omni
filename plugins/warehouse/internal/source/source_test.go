package source

import (
	"context"
	"encoding/csv"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadMonthlyExport(t *testing.T) {
	path := filepath.Join("testdata", "monthly.csv")
	src, err := NewFileSource(path, map[string]string{
		"customer":    "Company Name",
		"sample_type": "Sample Type",
		"day":         "Created At Month",
		"value":       "#4",
	}, "samples", "month")
	if err != nil {
		t.Fatal(err)
	}
	pts, through, err := src.Read(context.Background(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 3 {
		t.Fatalf("got %d points, want 3", len(pts))
	}
	if !through.Equal(time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("through=%v", through)
	}
	// first point
	if pts[0].Day != time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("day0=%v", pts[0].Day)
	}
	if pts[0].Value != 5 {
		t.Fatalf("val0=%v", pts[0].Value)
	}
	if pts[1].Value != 0 {
		t.Fatalf("val1=%v", pts[1].Value)
	}
}

func TestIndexColumnOutOfRange(t *testing.T) {
	path := filepath.Join("testdata", "monthly.csv")
	src, err := NewFileSource(path, map[string]string{
		"day":   "Created At Month",
		"value": "#10",
	}, "samples", "month")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = src.Read(context.Background(), time.Time{})
	if err == nil || !strings.Contains(err.Error(), "the header has 4 columns") {
		t.Fatalf("err=%v", err)
	}
}

func TestHeaderMatchTrimsAndIgnoresCase(t *testing.T) {
	path := filepath.Join("testdata", "monthly.csv")
	src, err := NewFileSource(path, map[string]string{
		"customer": "  company name  ",
		"day":      "created at month",
		"value":    "#4",
	}, "samples", "month")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := src.Read(context.Background(), time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func TestDuplicateHeaderMustUseIndex(t *testing.T) {
	path := filepath.Join("testdata", "duplicate-header.csv")
	// name match should fail
	src, err := NewFileSource(path, map[string]string{
		"region": "Region",
		"day":    "day",
		"value":  "count",
	}, "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = src.Read(context.Background(), time.Time{})
	if err == nil || !strings.Contains(err.Error(), "appears 2 times") {
		t.Fatalf("err=%v", err)
	}
	// index works
	src2, err := NewFileSource(path, map[string]string{
		"region": "#3",
		"day":    "day",
		"value":  "count",
	}, "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := src2.Read(context.Background(), time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func TestUnknownHeaderFails(t *testing.T) {
	path := filepath.Join("testdata", "monthly.csv")
	src, err := NewFileSource(path, map[string]string{
		"day":   "Nope",
		"value": "#4",
	}, "samples", "month")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = src.Read(context.Background(), time.Time{})
	if err == nil || !strings.Contains(err.Error(), "no header") {
		t.Fatalf("err=%v", err)
	}
}

func TestThousandsCommaAndBlankValue(t *testing.T) {
	path := filepath.Join("testdata", "daily.csv")
	src, err := NewFileSource(path, map[string]string{
		"customer":    "customer",
		"sample_type": "sample_type",
		"region":      "region",
		"day":         "day",
		"value":       "count",
	}, "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	pts, through, err := src.Read(context.Background(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 {
		t.Fatalf("got %d points", len(pts))
	}
	if pts[0].Value != 1234 {
		t.Fatalf("val=%v", pts[0].Value)
	}
	if !through.Equal(time.Date(2024, 8, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("through=%v", through)
	}
}

func TestZeroAndNegativeValuesKept(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "z.csv")
	os.WriteFile(path, []byte("customer,day,count\nExample Co,2024-08-01,0\nExample Co,2024-08-02,-5\n"), 0644)
	src, err := NewFileSource(path, map[string]string{
		"customer": "customer",
		"day":      "day",
		"value":    "count",
	}, "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	pts, _, err := src.Read(context.Background(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 2 {
		t.Fatalf("got %d", len(pts))
	}
}

func TestDuplicateKeysSum(t *testing.T) {
	path := filepath.Join("testdata", "duplicates.csv")
	src, err := NewFileSource(path, map[string]string{
		"customer":    "customer",
		"sample_type": "sample_type",
		"region":      "region",
		"day":         "day",
		"value":       "count",
	}, "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	pts, _, err := src.Read(context.Background(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 || pts[0].Value != 5 {
		t.Fatalf("pts=%v", pts)
	}
}

func TestWeekAndMonthAlignment(t *testing.T) {
	// week: Sunday moves to Monday six days before
	dir := t.TempDir()
	p1 := filepath.Join(dir, "w.csv")
	os.WriteFile(p1, []byte("day,count\n2024-03-03,1\n"), 0644)
	src1, err := NewFileSource(p1, map[string]string{"day": "day", "value": "count"}, "m", "week")
	if err != nil {
		t.Fatal(err)
	}
	pts, _, err := src1.Read(context.Background(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 || pts[0].Day != time.Date(2024, 2, 26, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("week day=%v", pts)
	}
	// month: 2024-02-29 -> 2024-02-01
	p2 := filepath.Join(dir, "m.csv")
	os.WriteFile(p2, []byte("day,count\n2024-02-29,1\n"), 0644)
	src2, err := NewFileSource(p2, map[string]string{"day": "day", "value": "count"}, "m", "month")
	if err != nil {
		t.Fatal(err)
	}
	pts2, _, err := src2.Read(context.Background(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pts2) != 1 || pts2[0].Day != time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("month day=%v", pts2)
	}
}

func TestDayIgnoresTimeAndOffset(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "d.csv")
	os.WriteFile(p, []byte("day,count\n2024-08-01T23:30:00-07:00,1\n"), 0644)
	src, err := NewFileSource(p, map[string]string{"day": "day", "value": "count"}, "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	pts, _, err := src.Read(context.Background(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 || pts[0].Day != time.Date(2024, 8, 1, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("day=%v", pts)
	}
}

func TestSinceFiltersButThroughDoesNot(t *testing.T) {
	path := filepath.Join("testdata", "monthly.csv")
	src, err := NewFileSource(path, map[string]string{
		"day":   "Created At Month",
		"value": "#4",
	}, "samples", "month")
	if err != nil {
		t.Fatal(err)
	}
	since := time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)
	pts, through, err := src.Read(context.Background(), since)
	if err != nil {
		t.Fatal(err)
	}
	// only feb and mar points
	if len(pts) != 2 {
		t.Fatalf("got %d", len(pts))
	}
	if !through.Equal(time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("through=%v", through)
	}
}

func TestBadDateErrorNamesLineNotValue(t *testing.T) {
	path := filepath.Join("testdata", "bad-date.csv")
	src, err := NewFileSource(path, map[string]string{
		"customer": "customer",
		"day":      "day",
		"value":    "count",
	}, "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = src.Read(context.Background(), time.Time{})
	if err == nil {
		t.Fatal("expected err")
	}
	if !strings.Contains(err.Error(), "bad-date.csv") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "not-a-date") {
		t.Fatalf("err contains cell: %v", err)
	}
}

func TestBadValueErrorNamesLineNotValue(t *testing.T) {
	path := filepath.Join("testdata", "bad-value.csv")
	src, err := NewFileSource(path, map[string]string{
		"customer": "customer",
		"day":      "day",
		"value":    "count",
	}, "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = src.Read(context.Background(), time.Time{})
	if err == nil {
		t.Fatal("expected err")
	}
	if strings.Contains(err.Error(), "abc") {
		t.Fatalf("err contains cell: %v", err)
	}
}

func TestRaggedRecordFails(t *testing.T) {
	path := filepath.Join("testdata", "ragged.csv")
	src, err := NewFileSource(path, map[string]string{
		"customer": "customer",
		"day":      "day",
		"value":    "count",
	}, "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = src.Read(context.Background(), time.Time{})
	if err == nil || !strings.Contains(err.Error(), "fields, the header has") {
		t.Fatalf("err=%v", err)
	}
}

func TestBlankMetricCellFails(t *testing.T) {
	path := filepath.Join("testdata", "blank-metric.csv")
	src, err := NewFileSource(path, map[string]string{
		"customer": "customer",
		"metric":   "metric",
		"day":      "day",
		"value":    "count",
	}, "", "day")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = src.Read(context.Background(), time.Time{})
	if err == nil || !strings.Contains(err.Error(), `column "metric": blank`) {
		t.Fatalf("err=%v", err)
	}
}

func TestEmptyFileHasNoHeader(t *testing.T) {
	path := filepath.Join("testdata", "empty.csv")
	src, err := NewFileSource(path, map[string]string{
		"day":   "#1",
		"value": "#2",
	}, "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = src.Read(context.Background(), time.Time{})
	if err == nil || !strings.Contains(err.Error(), "no header row") {
		t.Fatalf("err=%v", err)
	}
}

func TestHeaderOnlyHasNoPoints(t *testing.T) {
	path := filepath.Join("testdata", "header-only.csv")
	src, err := NewFileSource(path, map[string]string{
		"customer": "customer",
		"day":      "day",
		"value":    "count",
	}, "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	pts, through, err := src.Read(context.Background(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 0 {
		t.Fatalf("got %d", len(pts))
	}
	if !through.IsZero() {
		t.Fatalf("through=%v", through)
	}
}

func TestMissingFileError(t *testing.T) {
	path := filepath.Join("testdata", "nope.csv")
	src, err := NewFileSource(path, map[string]string{
		"day":   "#1",
		"value": "#2",
	}, "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = src.Read(context.Background(), time.Time{})
	if err == nil || !strings.Contains(err.Error(), "nope.csv") {
		t.Fatalf("err=%v", err)
	}
}

func TestNewFileSourceRejectsBadArguments(t *testing.T) {
	cases := []struct {
		period  string
		columns map[string]string
		metric  string
	}{
		{"foo", map[string]string{"day": "d", "value": "v"}, "m"},
		{"", map[string]string{"value": "v"}, "m"},                         // lacks day
		{"", map[string]string{"day": "d"}, "m"},                           // lacks value
		{"", map[string]string{"day": "d", "value": "v", "foo": "x"}, "m"}, // bad key
		{"", map[string]string{"day": "d", "value": "v"}, ""},              // no metric
	}
	for i, c := range cases {
		_, err := NewFileSource("p", c.columns, c.metric, c.period)
		if err == nil {
			t.Errorf("case %d: expected err", i)
		}
	}
}

func TestFixturesUseInventedNames(t *testing.T) {
	dir := "testdata"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if !strings.HasSuffix(e.Name(), ".csv") {
			continue
		}
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		// strip BOM
		data, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
			data = data[3:]
		}
		r := csv.NewReader(strings.NewReader(string(data)))
		header, err := r.Read()
		if err != nil {
			f.Close()
			continue
		}
		f.Close()
		// identify name columns
		nameCols := map[int]bool{}
		for i, h := range header {
			ht := strings.TrimSpace(h)
			if strings.EqualFold(ht, "Company Name") || strings.EqualFold(ht, "customer") {
				nameCols[i] = true
			}
		}
		records, _ := r.ReadAll()
		for _, rec := range records {
			for i, cell := range rec {
				if !nameCols[i] {
					continue
				}
				c := strings.TrimSpace(cell)
				if c == "" {
					continue
				}
				if !strings.HasPrefix(c, "Example ") {
					t.Errorf("%s: cell %q does not start with Example ", e.Name(), c)
				}
			}
		}
	}
}
