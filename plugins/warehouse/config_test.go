package main

import (
	"testing"

	"example.com/omni/plugin"
)

// TestDeclareValues_MatchIniSchema keeps the ini file, the Config
// struct (via declareValues), and the served schema in sync: a values
// key with no schema field would fail validation on set; a schema
// field with no values entry would show the schema default instead
// of what the plugin runs with.
func TestDeclareValues_MatchIniSchema(t *testing.T) {
	fields, err := configSchema()
	if err != nil {
		t.Fatalf("configSchema: %v", err)
	}
	schema := map[string]plugin.ConfigField{}
	for _, f := range fields {
		if _, dup := schema[f.Name]; dup {
			t.Errorf("duplicate schema field %q", f.Name)
		}
		schema[f.Name] = f
	}
	for _, key := range []string{"OMNI_ENDPOINT", "WAREHOUSE_DATASETS_FILE"} {
		f, ok := schema[key]
		if !ok || f.Type != plugin.ConfigString {
			t.Errorf("%s = %+v, want the string field", key, f)
		}
	}
	for _, key := range []string{"WAREHOUSE_SYNC_HOUR", "WAREHOUSE_WINDOW_DAYS"} {
		f, ok := schema[key]
		if !ok || f.Type != plugin.ConfigInt {
			t.Errorf("%s = %+v, want the int field", key, f)
		}
	}
	cfg, reason := loadWarehouseConfigFrom(map[string]string{})
	if reason != "" {
		t.Fatalf("loadWarehouseConfigFrom: %v", reason)
	}
	vals := declareValues(cfg)
	for key := range vals {
		if _, ok := schema[key]; !ok {
			t.Errorf("values key %q names no schema field (sets would fail validation)", key)
		}
	}
	for name, f := range schema {
		if f.Type == plugin.ConfigSecret {
			continue
		}
		if _, ok := vals[name]; !ok {
			t.Errorf("schema field %q has no values entry (the form would show the default, not the running value)", name)
		}
	}
}

func TestConfigDefaults(t *testing.T) {
	cfg, reason := loadWarehouseConfigFrom(map[string]string{})
	if reason != "" {
		t.Fatalf("reason = %q, want empty", reason)
	}
	if cfg.Endpoint != "http://localhost:8080/query" {
		t.Errorf("Endpoint = %q, want the default", cfg.Endpoint)
	}
	if cfg.DatasetsFile != "/etc/omni/warehouse-datasets.json" {
		t.Errorf("DatasetsFile = %q, want the default", cfg.DatasetsFile)
	}
	if cfg.SyncHour != 6 {
		t.Errorf("SyncHour = %d, want 6", cfg.SyncHour)
	}
	if cfg.WindowDays != 14 {
		t.Errorf("WindowDays = %d, want 14", cfg.WindowDays)
	}
}

func TestConfigReasons(t *testing.T) {
	cases := []struct {
		values map[string]string
		want   string
	}{
		{map[string]string{"WAREHOUSE_SYNC_HOUR": "24"}, `WAREHOUSE_SYNC_HOUR "24" is not a whole hour from 0 to 23`},
		{map[string]string{"WAREHOUSE_SYNC_HOUR": "-1"}, `WAREHOUSE_SYNC_HOUR "-1" is not a whole hour from 0 to 23`},
		{map[string]string{"WAREHOUSE_SYNC_HOUR": "6.5"}, `WAREHOUSE_SYNC_HOUR "6.5" is not a whole hour from 0 to 23`},
		{map[string]string{"WAREHOUSE_SYNC_HOUR": "x"}, `WAREHOUSE_SYNC_HOUR "x" is not a whole hour from 0 to 23`},
		{map[string]string{"WAREHOUSE_WINDOW_DAYS": "0"}, `WAREHOUSE_WINDOW_DAYS "0" is not a whole number of days from 1 to 366`},
		{map[string]string{"WAREHOUSE_WINDOW_DAYS": "367"}, `WAREHOUSE_WINDOW_DAYS "367" is not a whole number of days from 1 to 366`},
		{map[string]string{"WAREHOUSE_WINDOW_DAYS": "x"}, `WAREHOUSE_WINDOW_DAYS "x" is not a whole number of days from 1 to 366`},
		{map[string]string{"WAREHOUSE_DATASETS_FILE": "rel/datasets.json"}, `WAREHOUSE_DATASETS_FILE "rel/datasets.json" must be an absolute path`},
	}
	for _, tc := range cases {
		cfg, reason := loadWarehouseConfigFrom(tc.values)
		if reason != tc.want {
			t.Errorf("values %v: reason = %q, want %q", tc.values, reason, tc.want)
			continue
		}
		if reason != "" && cfg.SyncHour != 6 {
			t.Errorf("values %v: SyncHour = %d, want the default 6", tc.values, cfg.SyncHour)
		}
	}
}

// TestConfigRelativeDatasetsFileKeepsDefault pins that a relative
// WAREHOUSE_DATASETS_FILE returns the reason and leaves the default
// path in place: the malformed value must never replace it.
func TestConfigRelativeDatasetsFileKeepsDefault(t *testing.T) {
	cfg, reason := loadWarehouseConfigFrom(map[string]string{"WAREHOUSE_DATASETS_FILE": "rel/datasets.json"})
	if reason != `WAREHOUSE_DATASETS_FILE "rel/datasets.json" must be an absolute path` {
		t.Errorf("reason = %q, want the absolute-path complaint", reason)
	}
	if cfg.DatasetsFile != "/etc/omni/warehouse-datasets.json" {
		t.Errorf("DatasetsFile = %q, want the default", cfg.DatasetsFile)
	}
}
