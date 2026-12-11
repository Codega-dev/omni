package main

import (
	"bytes"
	"fmt"
	"log"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"example.com/omni/internal/b2"
)

// Audit-partition archival is phase two of the compliance-trail
// lifecycle it shares with the backup strategy (cmd/omni/audit.go):
//
//	hot attached partitions → DETACH past the window (server boot)
//	  → CSV dump → B2 upload → verify → local DROP (here)
//	    → B2 prune past the archive window (here)
//
// The contract the server upholds: a table named auditevents_YYYY_MM
// with no pg_inherits parent (i.e. detached from the partitioned
// parent) is pending archival. Detached months are frozen — Postgres
// routes new rows by range, so a detached table receives no writes and
// its dump is stable. The local DROP happens only after a verified
// upload, so boot (which detaches) can never destroy what the archiver
// hasn't confirmed off-site. Never DELETE-sweep a compliance table;
// never DROP before verify.
//
// This agent owns the job because it already has what the job needs:
// the B2 backup-bucket credentials (the server must not hold them), a
// minutely ticker, a state file for idempotency, and the prune logic.
// The CSV format matches GET /audit/export column-for-column, so a cold
// month stays auditor-readable without a database; re-attach for live
// queries is a documented manual step (download, CREATE TABLE, load).

// auditB2 is the slice of *b2.Client archival needs; tests fake it.
type auditB2 interface {
	Upload(key string, data []byte) error
	Download(key string) ([]byte, error)
	List(prefix string) ([]b2.File, error)
	DeleteFile(fileID, fileName string) error
}

// auditArchivePrefix is the B2 namespace for cold audit months,
// alongside db/ and paths/.
func auditArchivePrefix() string { return cfg.B2Prefix + "/audit/" }

// auditArchiveKey names the B2 object for one detached month.
func auditArchiveKey(prefix, table string) string { return prefix + table + ".csv" }

// auditArchiveRetentionYears is the total off-site retention window for
// cold audit months, measured from event time: backup config
// (AUDIT_ARCHIVE_RETENTION_YEARS ini key in backup.ini, loaded into
// Config by loadConfig) defaulting to 7 years, matching the hot-DB detach
// window (HIPAA's 6 with margin). One number everywhere: a month is
// archived to B2 on detach and pruned once fully past the window, so B2
// transiently holds the final copy rather than a lasting cold tail. Raise
// the knob for a longer legal-hold tail. A zero Config (no loaded config)
// falls back to the default, never to unbounded.
func auditArchiveRetentionYears() int {
	if cfg.AuditArchiveRetentionYears > 0 && cfg.AuditArchiveRetentionYears <= 30 {
		return cfg.AuditArchiveRetentionYears
	}
	return 7
}

// parseAuditTableMonth parses a detached partition table name back to
// its month. The name check doubles as an injection guard: only names
// in this shape ever reach psql interpolation below.
func parseAuditTableMonth(table string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(table, "auditevents_")
	if !ok {
		return time.Time{}, false
	}
	parts := strings.Split(rest, "_")
	if len(parts) != 2 {
		return time.Time{}, false
	}
	y, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || m < 1 || m > 12 || y < 2000 || y > 2100 {
		return time.Time{}, false
	}
	return time.Date(y, time.Month(m), 1, 0, 0, 0, 0, time.UTC), true
}

// parseAuditArchiveMonth parses a B2 object name back to its month.
func parseAuditArchiveMonth(fileName string) (time.Time, bool) {
	base := fileName
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	base, ok := strings.CutSuffix(base, ".csv")
	if !ok {
		return time.Time{}, false
	}
	return parseAuditTableMonth(base)
}

// pendingAuditTables returns the detached months still needing archival:
// detached minus already-archived (state survives restarts, and a
// re-upload would strand hidden B2 versions, so the skip matters).
func pendingAuditTables(detached []string, archived map[string]string) []string {
	var out []string
	for _, t := range detached {
		if _, done := archived[t]; done {
			continue
		}
		if _, ok := parseAuditTableMonth(t); !ok {
			continue
		}
		out = append(out, t)
	}
	return out
}

// expiredAuditArchives returns the B2 cold months fully older than the
// retention window: a month expires when its END precedes the cutoff,
// so a month in progress is never pruned mid-stream.
func expiredAuditArchives(files []b2.File, prefix string, retentionYears int, now time.Time) []b2.File {
	cutoff := now.AddDate(-retentionYears, 0, 0)
	var out []b2.File
	for _, f := range files {
		if !strings.HasPrefix(f.FileName, prefix) {
			continue
		}
		month, ok := parseAuditArchiveMonth(f.FileName)
		if !ok {
			continue
		}
		if month.AddDate(0, 1, 0).Before(cutoff) {
			out = append(out, f)
		}
	}
	return out
}

// auditExportColumns mirrors GET /audit/export: the cold CSV stays
// auditor-readable with the same shape as the live export.
const auditExportColumns = `occurred_at, actor_id, actor_kind, actor_name,
	action, resource_type, resource_id, group_id,
	result, message, source, request_ip, origin`

func auditPsqlArgs(extra ...string) []string {
	return append([]string{"-h", cfg.PGHost, "-U", cfg.PGUser, "-w", "-d", cfg.PGDatabase}, extra...)
}

// listDetachedAuditPartitions returns the pending-archival queue:
// auditevents_YYYY_MM tables no longer attached to the partitioned
// parent. Empty (or an error) means nothing to do — the trail may
// predate partitioning, which is fine.
func listDetachedAuditPartitions() ([]string, error) {
	cmd := exec.Command(pgBin("psql"), auditPsqlArgs("-t", "-A", "-c",
		`SELECT tablename FROM pg_tables WHERE schemaname = 'public'
		   AND tablename LIKE 'auditevents\_%' ESCAPE '\'
		   AND tablename NOT IN (
		         SELECT inhrelid::regclass::text FROM pg_inherits
		          WHERE inhparent = 'public.auditevents'::regclass)`)...)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("list detached audit partitions: %w", err)
	}
	var tables []string
	for _, line := range strings.Split(out.String(), "\n") {
		if t := strings.TrimSpace(line); t != "" {
			tables = append(tables, t)
		}
	}
	return tables, nil
}

// dumpAuditPartition renders one frozen month as CSV. The table is
// detached, so no concurrent writes can change the dump mid-stream.
func dumpAuditPartition(table string) ([]byte, error) {
	if _, ok := parseAuditTableMonth(table); !ok {
		return nil, fmt.Errorf("refusing to dump unexpected table name %q", table)
	}
	cmd := exec.Command(pgBin("psql"), auditPsqlArgs("-c",
		fmt.Sprintf(`\copy (SELECT %s FROM %s ORDER BY occurred_at) TO STDOUT WITH CSV HEADER`,
			strings.Join(strings.Fields(auditExportColumns), " "), table))...)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("dump %s: %w: %s", table, err, stderr.String())
	}
	return out.Bytes(), nil
}

// dropAuditPartition removes the local table after its archive is
// verified. Called only on the verified path — see archiveAuditPartitions.
func dropAuditPartition(table string) error {
	if _, ok := parseAuditTableMonth(table); !ok {
		return fmt.Errorf("refusing to drop unexpected table name %q", table)
	}
	cmd := exec.Command(pgBin("psql"), auditPsqlArgs("-c", fmt.Sprintf(`DROP TABLE %s`, table))...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("drop %s: %w: %s", table, err, out)
	}
	return nil
}

// archiveAuditPartitions runs the full cold-month lifecycle: dump each
// pending month, upload, verify by re-download hash comparison, drop
// locally, then prune B2 archives past the window. Every failure logs
// and continues — a stuck month retries tomorrow; a dropped month never
// comes back, so the DROP is the only step gated on verify.
// listDetachedAuditPartitionsFn, dumpAuditPartitionFn, and
// dropAuditPartitionFn are variables (not direct calls) so tests can
// stub the psql shell-outs and exercise the orchestration — upload,
// verify, state — without a database.
var (
	listDetachedAuditPartitionsFn = listDetachedAuditPartitions
	dumpAuditPartitionFn          = dumpAuditPartition
	dropAuditPartitionFn          = dropAuditPartition
)

func archiveAuditPartitions(client auditB2, st *localState, now time.Time) error {
	prefix := auditArchivePrefix()
	detached, err := listDetachedAuditPartitionsFn()
	if err != nil {
		return err
	}
	if st.AuditArchived == nil {
		st.AuditArchived = map[string]string{}
	}
	for _, table := range pendingAuditTables(detached, st.AuditArchived) {
		key := auditArchiveKey(prefix, table)
		data, err := dumpAuditPartitionFn(table)
		if err != nil {
			log.Printf("audit-archive: dump %s: %v (continuing)", table, err)
			continue
		}
		if err := client.Upload(key, data); err != nil {
			log.Printf("audit-archive: upload %s: %v (continuing)", key, err)
			continue
		}
		// Verify before the irreversible step: re-download and compare
		// hashes. B2 already checks the upload SHA1, but that guards
		// the wire, not a wrong key or a truncated dump.
		back, err := client.Download(key)
		if err != nil {
			log.Printf("audit-archive: verify %s: %v (continuing)", key, err)
			continue
		}
		if sha256hex(back) != sha256hex(data) {
			log.Printf("audit-archive: verify %s: hash mismatch (continuing)", key)
			continue
		}
		if err := dropAuditPartitionFn(table); err != nil {
			log.Printf("audit-archive: drop %s: %v (continuing)", table, err)
			continue
		}
		st.AuditArchived[table] = key
		log.Printf("audit-archive: archived %s to %s (%d bytes)", table, key, len(data))
	}
	return pruneAuditArchives(client, prefix, now)
}

// pruneAuditArchives deletes B2 cold months fully older than the window
// — the off-site mirror of pruneDBTier, but name-based (deterministic
// month parsing) rather than upload-timestamp-based.
func pruneAuditArchives(client auditB2, prefix string, now time.Time) error {
	files, err := client.List(prefix)
	if err != nil {
		return err
	}
	retention := auditArchiveRetentionYears()
	deleted := 0
	for _, f := range expiredAuditArchives(files, prefix, retention, now) {
		if err := client.DeleteFile(f.FileID, f.FileName); err != nil {
			log.Printf("audit-archive/prune: delete %s: %v", f.FileName, err)
		} else {
			deleted++
		}
	}
	if deleted > 0 {
		log.Printf("audit-archive/prune: removed %d expired cold months (retention %dyr)", deleted, retention)
	}
	return nil
}

// auditArchiveDue reports whether the daily archival pass should run.
func auditArchiveDue(last string, now time.Time) bool {
	return shouldRun(tier{name: "audit-archive", interval: 24 * time.Hour}, last, now)
}
