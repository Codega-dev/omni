// Command warehouse is omni's warehouse plugin: it loads datasets from
// the datasets file (summary exports the data team publishes) and
// serves the MetricPoints and WarehouseRuns tables.
//
// It reads only summary exports or views the data team publishes: one
// row per day (or week, month) per combination of filter values, with
// totals. It never reads raw tables.
//
// The two tables are MetricPoints (one row per day, week or month per
// filter combination and metric, with the total for the key) and
// WarehouseRuns (one row per dataset sync run). Both are @scoped: a
// caller sees only rows of the groups they belong to. The roles grant
// read/subscribe on the tables; only the plugin writes them.
//
// The schedule runs each dataset once a day at WAREHOUSE_SYNC_HOUR
// (UTC): the plugin checks at start and at the top of every hour, and
// a dataset whose last ok run is older than that hour syncs; a failed
// or missed one is retried at the next hourly check. The
// warehouse.sync handler starts a sync on request and replies at once
// (only warehouse_admin may invoke it, the engine checks the invoke
// grant); the outcome of a run is read from WarehouseRuns.
//
// Configuration comes from /etc/omni/warehouse-plugin.ini (production)
// or configs/warehouse-plugin.ini (dev fallback), read directly — never
// from the environment. There is no API key to manage: the plugin runs
// on the server's host and gets an ephemeral key from the loopback-only
// /plugin/bootstrap endpoint at startup.
//
//	OMNI_ENDPOINT                  omni GraphQL endpoint (default http://localhost:8080/query)
//	WAREHOUSE_DATASETS_FILE        path to the datasets JSON file (default /etc/omni/warehouse-datasets.json)
//	WAREHOUSE_SYNC_HOUR            hour of day, UTC, 0 to 23 (default 6)
//	WAREHOUSE_WINDOW_DAYS          days to cover in a run, 1 to 366 (default 14)
package main

import (
	"context"
	_ "embed"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"example.com/omni-plugin-warehouse/internal/source"
	"example.com/omni/plugin"
)

//go:embed warehouse.dsl
var vocabulary string

// The plugin's manifest, built in because its package installs the program alone:
// what it asks to be granted, and the roles a tenant gets.
var (
	//go:embed permissions.txt
	permissionsTxt []byte
	//go:embed roles.txt
	rolesTxt []byte
)

func main() {
	repoAnchor = plugin.RepoDirFromArgs(os.Args[1:])
	cfg, reason := loadWarehouseConfig()

	creds, err := plugin.Connect("warehouse-plugin", plugin.ConnectConfigFrom(cfg.Endpoint, plugin.ReadSecrets(plugin.SecretsPaths("warehouse-plugin", "")...), os.Args[1:]))
	if err != nil {
		log.Fatalf("warehouse plugin: credentials: %v", err)
	}

	p, err := plugin.New(creds)
	if err != nil {
		log.Fatalf("warehouse plugin: %v", err)
	}
	p.Name = "warehouse"
	// Announced at registration and recorded on the Plugins row: permissions.txt
	// is what this plugin needs beyond its own fragment tables, granted when an
	// operator approves the AccessRequests ticket the server files for it.
	// roles.txt holds the tenant roles, instantiated per group when the operator
	// enables the module for it; never at root.
	if err := p.AnnounceManifest(permissionsTxt, rolesTxt); err != nil {
		log.Fatalf("warehouse plugin: %v", err)
	}
	// Stateful: this plugin owns the tables, so it must be the sole
	// registrant for its handlers. A second registrant is either this
	// same identity taking over on restart (fine) or a different
	// identity being rejected and audit-logged (the takeover rule).
	p.HandlerMode = plugin.ModeExclusive
	p.Schema = vocabulary
	declareConfig(p, cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// A configuration fault never fixes itself: report the reason on
	// the registration row instead of crash-looping under the
	// supervisor.
	if reason != "" {
		log.Printf("warehouse plugin: %s — registering as unconfigured", reason)
		if err := p.RunUnconfigured(ctx, "%s", reason); err != nil && err != context.Canceled {
			log.Fatalf("warehouse plugin: %v", err)
		}
		return
	}

	// The daily schedule starts beside p.Run, as relay's sweep does,
	// and ends with the process. When unconfigured, none of this
	// starts.
	store := newGQLStore(p.Client)
	s := &syncer{
		store: store,
		open: func(d Dataset) (source.Source, error) {
			return source.NewFileSource(d.Source.Path, d.Source.Columns, d.Metric, d.Period)
		},
		now:        time.Now,
		windowDays: cfg.WindowDays,
		logf:       log.Printf,
	}
	sched := &scheduler{
		runner:  s,
		store:   store,
		now:     time.Now,
		hour:    cfg.SyncHour,
		logf:    log.Printf,
		running: map[string]bool{},
	}
	byName := make(map[string]Dataset, len(cfg.Datasets))
	for _, d := range cfg.Datasets {
		byName[d.Name] = d
	}
	h := &syncHandler{sched: sched, datasets: byName, base: ctx}
	p.Handle("warehouse.sync", h.serve)

	go sched.run(ctx, cfg.Datasets)

	if err := p.Run(ctx); err != nil && err != context.Canceled {
		log.Fatalf("warehouse plugin: %v", err)
	}
}
