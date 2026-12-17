package main

import (
	"fmt"
	"log"
	"path/filepath"
	"strconv"
	"strings"

	"example.com/omni/plugin"
)

const warehouseConfigProd = "/etc/omni/warehouse-plugin.ini"

// repoAnchor is the omni checkout the dev supervisor built this plugin
// from, parsed from --repo-dir in main (empty in production and in
// single-project dev).
var repoAnchor string

// warehouseOverlays puts the repo-anchored candidate first (see
// repoAnchor). Callers use this, never warehouseOverlayPaths directly.
func warehouseOverlays() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "warehouse-plugin.local.ini"), warehouseOverlayPaths...)
}

// warehouseBases puts the repo-anchored candidate first (see
// repoAnchor). Callers use this, never warehouseBasePaths directly.
func warehouseBases() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "warehouse-plugin.ini"), warehouseBasePaths...)
}

var warehouseOverlayPaths = []string{
	"configs/warehouse-plugin.local.ini",
	"../../configs/warehouse-plugin.local.ini",
}

var warehouseBasePaths = []string{
	"configs/warehouse-plugin.ini",
	"../../configs/warehouse-plugin.ini",
}

// Config is the validated runtime configuration.
//
// Separation rule: every field comes from the config file (or a
// hardcoded default) — never from the environment. There are no
// secrets in v1; future secrets live in /etc/omni/warehouse-plugin.secrets.
type Config struct {
	Endpoint     string
	DatasetsFile string
	SyncHour     int
	WindowDays   int
	Datasets     []Dataset
}

const (
	defaultEndpoint     = "http://localhost:8080/query"
	defaultDatasetsFile = "/etc/omni/warehouse-datasets.json"
	defaultSyncHour     = 6
	defaultWindowDays   = 14
)

// loadWarehouseConfig reads the config file, applying dev defaults,
// then loads the datasets file. A configuration fault never crashes
// the plugin: the reason travels back to main and the plugin
// registers unconfigured.
func loadWarehouseConfig() (Config, string) {
	files := plugin.ResolveIniFiles(warehouseConfigProd, warehouseOverlays(), nil, warehouseBases())
	cfg, reason := loadWarehouseConfigFrom(plugin.ReadConfigMerged(files.Read...))
	if reason != "" {
		return cfg, reason
	}
	cfg.Datasets, reason = loadDatasets(cfg.DatasetsFile)
	return cfg, reason
}

// loadWarehouseConfigFrom is the pure core of loadWarehouseConfig:
// values holds the ini pairs. Empty values take the defaults. A
// malformed value keeps the default in the field and returns the
// reason, so the registration row can show the operator what to fix.
// Exported only for tests.
func loadWarehouseConfigFrom(values map[string]string) (Config, string) {
	get := func(key string) string {
		return strings.TrimSpace(values[key])
	}
	cfg := Config{
		Endpoint:     defaultEndpoint,
		DatasetsFile: defaultDatasetsFile,
		SyncHour:     defaultSyncHour,
		WindowDays:   defaultWindowDays,
	}
	if raw := get("OMNI_ENDPOINT"); raw != "" {
		cfg.Endpoint = raw
	}
	if raw := get("WAREHOUSE_DATASETS_FILE"); raw != "" {
		cfg.DatasetsFile = raw
	}
	if raw := get("WAREHOUSE_SYNC_HOUR"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 23 {
			return cfg, fmt.Sprintf("WAREHOUSE_SYNC_HOUR %q is not a whole hour from 0 to 23", raw)
		}
		cfg.SyncHour = n
	}
	if raw := get("WAREHOUSE_WINDOW_DAYS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 366 {
			return cfg, fmt.Sprintf("WAREHOUSE_WINDOW_DAYS %q is not a whole number of days from 1 to 366", raw)
		}
		cfg.WindowDays = n
	}
	if raw := get("WAREHOUSE_DATASETS_FILE"); raw != "" {
		if !filepath.IsAbs(raw) {
			return cfg, fmt.Sprintf("WAREHOUSE_DATASETS_FILE %q must be an absolute path", raw)
		}
		cfg.DatasetsFile = raw
	}
	return cfg, ""
}

// declareConfig announces the values this plugin owns so the plugins
// page renders them as a form. The schema derives from the shipped ini
// file (plugin.ParseIniSchema) — names, hints, types, and defaults live
// in configs/warehouse-plugin.ini, so the form can never drift from
// the RPM.
func declareConfig(p *plugin.Plugin, cfg Config) {
	files := plugin.ResolveIniFiles(warehouseConfigProd, warehouseOverlays(), nil, warehouseBases())
	fields, err := configSchema()
	if err != nil {
		log.Fatalf("warehouse plugin: config schema: %v", err)
	}
	p.DeclareConfig(
		fields,
		declareValues(cfg),
		files.Write,
		nil,
	)
}

// configSchema derives the schema from the shipped ini file. Split
// from declareConfig so tests pin the schema and the values map
// against each other: a Config field without an ini entry (or vice
// versa) fails TestDeclareValues_MatchIniSchema instead of silently
// ignoring saves.
func configSchema() ([]plugin.ConfigField, error) {
	files := plugin.ResolveIniFiles(warehouseConfigProd, warehouseOverlays(), nil, warehouseBases())
	return plugin.ParseIniSchema(files.Schema, plugin.WithRestartDefault(true))
}

// declareValues maps the running Config onto the schema's value wire
// form. Every key must name a schema field (sets validate against
// it); every schema field needs an entry here or the form shows the
// schema default instead of what the plugin runs with.
func declareValues(cfg Config) map[string]any {
	return map[string]any{
		"OMNI_ENDPOINT":           cfg.Endpoint,
		"WAREHOUSE_DATASETS_FILE": cfg.DatasetsFile,
		"WAREHOUSE_SYNC_HOUR":     cfg.SyncHour,
		"WAREHOUSE_WINDOW_DAYS":   cfg.WindowDays,
	}
}
