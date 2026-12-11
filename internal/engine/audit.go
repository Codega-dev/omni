package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
)

// AuditEventsTable is the DSL name of the compliance trail. The capture
// hooks skip it: the trail never audits itself (status reads never mutate,
// and a self-write would recurse).
const AuditEventsTable = "AuditEvents"

// auditDBTimeout bounds each trail write; a slow database must never hang
// a mutation's resolver. Mirrors registrationDBTimeout.
const auditDBTimeout = 5 * time.Second

// auditExec is the slice of pgxpool.Pool the recorder needs. Tests
// substitute a recorder to verify row shape without a database. Exec
// doubles as the eventbus.Exec Notify publishes through; QueryRow serves
// the INSERT ... RETURNING id.
type auditExec interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// AuditConfig wires the compliance trail into the engine. Nil disables
// capture (tests that build schemas without a database); non-nil
// registers the central hooks in buildSchema.
type AuditConfig struct {
	// DB is the pool the trail rows are written through, underneath
	// GraphQL. It must be the DML pool, not a transaction: the recorder
	// fires from after-hooks, after the mutation's own statement.
	DB auditExec
	// Log receives the log-and-continue diagnostics when a write fails.
	Log *slog.Logger
	// MarkDropped, when non-nil, fires once per dropped trail row so the
	// availability-over-fail-closed tradeoff stays visible as a metric.
	MarkDropped func()
}

// auditRecorder is the engine's sole writer to auditevents: every
// mutation kind funnels through record, and permission denials through
// recordDenial. Hook handlers always return nil — a failed trail write
// logs-and-continues, never rejects completed work.
type auditRecorder struct {
	db   auditExec
	log  *slog.Logger
	drop func()

	mu      sync.Mutex
	pending map[string][]map[string]any // "table\x00id" → stack of before-images
}

// newAuditRecorder builds the recorder; nil cfg yields nil (disabled).
func newAuditRecorder(cfg *AuditConfig) *auditRecorder {
	if cfg == nil || cfg.DB == nil {
		return nil
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return &auditRecorder{db: cfg.DB, log: log, drop: cfg.MarkDropped, pending: map[string][]map[string]any{}}
}

// redactedSentinel is what a secret value becomes before the row is
// built. A fixed object (not null, not omission) so forensic readers can
// distinguish "was secret" from "was absent".
var redactedSentinel = map[string]any{"redacted": true}

// auditRedactedColumns is the table-driven redaction list (table →
// columns whose values never reach the trail). One test per entry — see
// TestAuditRedaction_TableDriven.
var auditRedactedColumns = map[string][]string{
	"Users":               {"password"},
	"ApiKeys":             {"key_hash"},
	"Plugins": {"config", "config_secrets_set"},
}

// redactSnapshot copies row, replacing secret values with the sentinel.
// Plugins.config is redacted per-key when config_secrets_set
// marks names: secret keys become {"redacted": true} while non-secret
// config stays readable; when the marker column is absent the whole
// config column is redacted (listed above).
func redactSnapshot(table string, row map[string]any) map[string]any {
	if row == nil {
		return nil
	}
	out := make(map[string]any, len(row))
	for k, v := range row {
		out[k] = v
	}
	if table == "Plugins" {
		redactPluginConfig(out)
	}
	for _, col := range auditRedactedColumns[table] {
		if table == "Plugins" && col == "config" {
			// Handled per-key above when the marker is present;
			// without the marker the whole column is secret.
			if _, marked := out["config_secrets_set"]; marked {
				continue
			}
		}
		if _, ok := out[col]; ok {
			out[col] = redactedSentinel
		}
	}
	return out
}

// redactPluginConfig redacts secret keys inside a Plugins
// config object using its config_secrets_set marker (a JSON object of
// name → true). Secrets never leave the plugin process — the cached
// config values are already redacted upstream — but defence in depth:
// anything the marker names becomes {"redacted": true} before the row
// is built.
func redactPluginConfig(row map[string]any) {
	rawCfg, hasCfg := row["config"]
	rawSet, hasSet := row["config_secrets_set"]
	if !hasCfg || !hasSet {
		return
	}
	cfg, ok := asStringMap(rawCfg)
	if !ok {
		return
	}
	set, ok := asStringMap(rawSet)
	if !ok {
		return
	}
	redacted := false
	for k, v := range set {
		if isTruthy(v) {
			if _, exists := cfg[k]; exists {
				cfg[k] = redactedSentinel
				redacted = true
			}
		}
	}
	if redacted {
		row["config"] = cfg
	}
	row["config_secrets_set"] = redactedSentinel
}

func asStringMap(v any) (map[string]any, bool) {
	switch m := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(m))
		for k, val := range m {
			out[k] = val
		}
		return out, true
	case []byte:
		var decoded map[string]any
		if err := json.Unmarshal(m, &decoded); err != nil {
			return nil, false
		}
		return decoded, true
	case string:
		var decoded map[string]any
		if err := json.Unmarshal([]byte(m), &decoded); err != nil {
			return nil, false
		}
		return decoded, true
	case json.RawMessage:
		var decoded map[string]any
		if err := json.Unmarshal(m, &decoded); err != nil {
			return nil, false
		}
		return decoded, true
	}
	return nil, false
}

func isTruthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t != "" && t != "false"
	case float64:
		return t != 0
	default:
		return v != nil
	}
}

// auditRequest carries per-request provenance the HTTP layer stamps into
// ctx (see WithAuditRequest): the remote IP and the ingress source.
type auditRequest struct {
	ip     string
	source string
	// message is free text the transport attaches to every trail row
	// written under the request (e.g. the MCP client name).
	message string
}

type auditRequestKey struct{}

// WithAuditRequest returns ctx carrying the request's IP and source for
// the trail recorder. The engine's HTTP handler stamps every /query
// request; admin handlers pass their own source explicitly.
func WithAuditRequest(ctx context.Context, ip, source string) context.Context {
	return context.WithValue(ctx, auditRequestKey{}, auditRequest{ip: ip, source: source})
}

// WithAuditMessage returns ctx whose trail rows carry msg in their message
// column. It keeps the IP and source already stamped on ctx.
func WithAuditMessage(ctx context.Context, msg string) context.Context {
	r := auditRequestFrom(ctx)
	r.message = msg
	return context.WithValue(ctx, auditRequestKey{}, r)
}

// AuditProvenance reports the remote IP, ingress source and message stamped
// on ctx, for transports and tests that verify what the trail will carry.
func AuditProvenance(ctx context.Context) (ip, source, message string) {
	r := auditRequestFrom(ctx)
	return r.ip, r.source, r.message
}

func auditRequestFrom(ctx context.Context) auditRequest {
	if r, ok := ctx.Value(auditRequestKey{}).(auditRequest); ok {
		return r
	}
	return auditRequest{}
}

// auditActor resolves the verified principal for the trail row: the
// authenticated user, or nothing for anonymous callers. via is the plugin
// identity acting for the user under a delegated token, "" otherwise.
func auditActor(ctx context.Context) (id, kind, name, via string) {
	u, ok := auth.UserFromContext(ctx)
	if !ok {
		return "", "", "", ""
	}
	kind = u.Kind
	if kind == "" {
		kind = "human"
	}
	return u.ID, kind, "", u.Actor
}

// auditIDs serializes row ids through the UUID scalar: raw [16]byte uuid
// values (from sources that bypass PgxSource's normalization) would
// fmt.Sprint as "[3 61 …]" which no consumer can parse back. PgxSource
// rows already carry canonical strings; the scalar keeps the other
// shapes canonical too. See the identical trap documented at
// maybePublishEvent in schema.go.
func auditIDs(row map[string]any) (resourceID, groupID string) {
	if v, ok := row["id"]; ok && v != nil {
		if s, _ := UUIDScalar.Serialize(v).(string); s != "" {
			resourceID = s
		} else {
			resourceID = fmt.Sprint(v)
		}
	}
	if v, ok := row["group_id"]; ok && v != nil {
		if s, _ := UUIDScalar.Serialize(v).(string); s != "" {
			groupID = s
		} else {
			groupID = fmt.Sprint(v)
		}
	}
	return resourceID, groupID
}

// auditInsertSQL writes one auditevents row and returns its id for the
// event publish. origin is always 'engine' here — the v2 plugin-annotated
// path does not exist in v1, and plugins can never write the trail.
// via_id, the last parameter, names the plugin acting for the actor under a
// delegated token; null otherwise.
const auditInsertSQL = `INSERT INTO auditevents
    (actor_id, actor_kind, actor_name, action, resource_type, resource_id,
     group_id, before, after, result, message, source, request_ip, origin, via_id)
    VALUES ($1, $2, $3, $4, $5, $6, $7::uuid, $8::jsonb, $9::jsonb, $10, $11, $12, $13, 'engine', $14)
    RETURNING id::text`

// record writes one trail row plus its <resource>.<action> event. It
// never returns an error to hook callers: failures log-and-continue with
// a health metric (availability over fail-closed; the metric makes the
// tradeoff visible).
func (r *auditRecorder) record(ctx context.Context, action, resourceType, resourceID, groupID string, before, after map[string]any, source string) {
	if r == nil {
		return
	}
	actorID, actorKind, actorName, viaID := auditActor(ctx)
	req := auditRequestFrom(ctx)
	if source == "" {
		source = req.source
	}
	if source == "" {
		source = "graphql"
	}
	beforeJSON, err := marshalSnapshot(before)
	if err != nil {
		r.fail("marshal before", err, resourceType, action)
		return
	}
	afterJSON, err := marshalSnapshot(after)
	if err != nil {
		r.fail("marshal after", err, resourceType, action)
		return
	}
	tctx, cancel := context.WithTimeout(context.Background(), auditDBTimeout)
	defer cancel()
	var id string
	err = r.db.QueryRow(tctx, auditInsertSQL,
		nullText(actorID), nullText(actorKind), nullText(actorName),
		action, resourceType, nullText(resourceID), nullText(groupID),
		beforeJSON, afterJSON, "ok", nullText(req.message), nullText(source), nullText(req.ip),
		nullText(viaID),
	).Scan(&id)
	// Carry the verified actor on the event even though the NOTIFY runs
	// on a background context that carries no user.
	actorForEvent := actorID
	if err != nil {
		r.fail("insert", err, resourceType, action)
		return
	}
	// The trail announces its own row — auditevents.inserted, carrying the
	// trail row's id — never the mutated table's event. That one is the
	// resolver's (publishTableEvent), with the mutated row's id and the real
	// action; a trail that re-announced it would double every event and
	// label updates and deletes "inserted".
	if perr := eventbus.Notify(tctx, r.db, eventbus.Event{
		EventType:    auditEventType,
		ResourceType: auditResourceType,
		ResourceID:   id,
		ActorUserID:  actorForEvent,
		GroupID:      groupID,
	}); perr != nil {
		r.fail("publish", perr, resourceType, action)
	}
}

// auditResourceType is the eventbus resource type the trail publishes
// under: the lower-cased AuditEvents table, like every table event.
var auditResourceType = strings.ToLower(AuditEventsTable)

// auditEventType is the one event the trail emits — a trail row was
// inserted. Denials and successes alike; the row says which.
var auditEventType = auditResourceType + ".inserted"

// marshalSnapshot encodes a row image for the trail. Raw [16]byte uuid
// values (from sources that bypass PgxSource's normalization) would be
// persisted by encoding/json as number arrays no reader can join back
// to workflow state — the same trap auditIDs documents for the row's
// own ids, applied here to every uuid-typed value in the image so
// before/after stay queryable with ->> text comparisons (the funnel's
// dwell and links depend on it). PgxSource rows already carry
// canonical strings.
func marshalSnapshot(row map[string]any) (any, error) {
	if row == nil {
		return nil, nil
	}
	out := make(map[string]any, len(row))
	for k, v := range row {
		out[k] = snapshotValue(v)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// snapshotValue normalizes the pgx uuid shapes to canonical strings,
// passing everything else through untouched. Only the exact array form
// (and uuid.UUID) converts: a []byte slice may be genuine bytea, and
// UUIDScalar would nil it when it is not 16 bytes.
func snapshotValue(v any) any {
	switch v.(type) {
	case [16]byte, uuid.UUID:
		if s, _ := UUIDScalar.Serialize(v).(string); s != "" {
			return s
		}
	}
	return v
}

func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (r *auditRecorder) fail(op string, err error, resourceType, action string) {
	r.log.Error("audit trail: write failed (continuing)", "op", op, "resource", resourceType, "action", action, "err", err)
	if r.drop != nil {
		r.drop()
	}
}

// recordDenial writes a result=denied row for a failed permission check.
// Failed access attempts are what auditors ask for first.
func (r *auditRecorder) recordDenial(ctx context.Context, action, resourceType, reason string) {
	if r == nil {
		return
	}
	actorID, actorKind, actorName, viaID := auditActor(ctx)
	req := auditRequestFrom(ctx)
	source := req.source
	if source == "" {
		source = "graphql"
	}
	tctx, cancel := context.WithTimeout(context.Background(), auditDBTimeout)
	defer cancel()
	var id string
	err := r.db.QueryRow(tctx, auditInsertSQL,
		nullText(actorID), nullText(actorKind), nullText(actorName),
		action, resourceType, nil, nil,
		nil, nil, "denied", reason, nullText(source), nullText(req.ip),
		nullText(viaID),
	).Scan(&id)
	if err != nil {
		r.fail("insert denial", err, resourceType, action)
		return
	}
	// A denial is a trail row, not a table event: subscribers of the
	// table the caller was refused must not be woken by the refusal.
	if perr := eventbus.Notify(tctx, r.db, eventbus.Event{
		EventType:    auditEventType,
		ResourceType: auditResourceType,
		ResourceID:   id,
		ActorUserID:  actorID,
	}); perr != nil {
		r.fail("publish denial", perr, resourceType, action)
	}
}

// pendingKey namespaces stashed before-images by table + row id.
func pendingKey(table, id string) string { return table + "\x00" + id }

// stashBefore records the pre-mutation image fetched by a before-hook;
// takeBefore consumes it in the matching after-hook. Keyed by table+id
// as a stack: sequential mutations (the test path, the common path)
// pair exactly; concurrent writers to one row may swap pre-images, which
// v1 accepts and documents — both are still genuine pre-images of the
// row, and exact pairing under same-row concurrency would need request
// plumbing the hook signatures cannot carry.
func (r *auditRecorder) stashBefore(table, id string, row map[string]any) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	k := pendingKey(table, id)
	r.pending[k] = append(r.pending[k], row)
}

func (r *auditRecorder) takeBefore(table, id string) map[string]any {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	k := pendingKey(table, id)
	stack := r.pending[k]
	if len(stack) == 0 {
		return nil
	}
	row := stack[len(stack)-1]
	if len(stack) == 1 {
		delete(r.pending, k)
	} else {
		r.pending[k] = stack[:len(stack)-1]
	}
	return row
}

// RegisterAuditHooks installs the central compliance-trail capture on h:
// AfterCreate/AfterUpdate/AfterDelete for EVERY table (no per-table
// opt-out — a trail with holes is decoration), plus AfterRead only for
// tables carrying the @audited directive (default off). The trail table
// itself is never captured. src supplies before-images; it is read with
// plain GetByID (no hooks), so capture adds one read per update/delete
// and zero on other paths.
//
// Reads via list fan out one row per row through AfterRead — that is the
// @audited contract, and why the default is off.
//
// A nil recorder registers nothing, so schemas built without a database
// (most unit tests) are unaffected.
func RegisterAuditHooks(s ir.Schema, src DataSource, h *Hooks, r *auditRecorder) {
	if h == nil || r == nil {
		return
	}
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		if t.Name == AuditEventsTable {
			continue
		}
		tableName := t.Name
		resourceType := strings.ToLower(t.Name)
		auditedReads := t.Directives.Audited

		h.BeforeUpdate(tableName, func(ctx context.Context, td ir.TableDef, id any, _ map[string]any) error {
			idStr := auditIDString(id)
			if idStr == "" {
				return nil
			}
			before, err := src.GetByID(ctx, td, AllColumns(td), id)
			if err != nil || before == nil {
				return nil // proceed without a before-image; the after row still records
			}
			r.stashBefore(tableName, idStr, redactSnapshot(tableName, before))
			return nil
		})
		h.BeforeDelete(tableName, func(ctx context.Context, td ir.TableDef, id any) error {
			idStr := auditIDString(id)
			if idStr == "" {
				return nil
			}
			before, err := src.GetByID(ctx, td, AllColumns(td), id)
			if err != nil || before == nil {
				return nil
			}
			r.stashBefore(tableName, idStr, redactSnapshot(tableName, before))
			return nil
		})
		h.AfterCreate(tableName, func(ctx context.Context, td ir.TableDef, row map[string]any) error {
			resourceID, groupID := auditIDs(row)
			r.record(ctx, "create", resourceType, resourceID, groupID, nil, redactSnapshot(tableName, row), "")
			return nil
		})
		h.AfterUpdate(tableName, func(ctx context.Context, td ir.TableDef, row map[string]any) error {
			resourceID, groupID := auditIDs(row)
			before := r.takeBefore(tableName, resourceID)
			if before == nil {
				// Fallback when the id serialized differently between
				// phases: scan for any pending image for the table.
				before = r.takeAnyBefore(tableName)
			}
			r.record(ctx, "update", resourceType, resourceID, groupID, before, redactSnapshot(tableName, row), "")
			return nil
		})
		h.AfterDelete(tableName, func(ctx context.Context, _ ir.TableDef, id any) error {
			idStr := auditIDString(id)
			before := r.takeBefore(tableName, idStr)
			var groupID string
			if before != nil {
				if g, ok := before["group_id"]; ok && g != nil {
					if s, _ := UUIDScalar.Serialize(g).(string); s != "" {
						groupID = s
					} else {
						groupID = fmt.Sprint(g)
					}
				}
			}
			r.record(ctx, "delete", resourceType, idStr, groupID, before, nil, "")
			return nil
		})
		if auditedReads {
			h.AfterRead(tableName, func(ctx context.Context, _ ir.TableDef, row map[string]any) error {
				resourceID, groupID := auditIDs(row)
				r.record(ctx, "read", resourceType, resourceID, groupID, nil, nil, "")
				return nil
			})
		}
	}
}

// takeAnyBefore pops the most recent pending image for a table when the
// exact id key misses (id serialization drift between phases). Best
// effort: keeps the update row paired with A before-image rather than
// none.
func (r *auditRecorder) takeAnyBefore(table string) map[string]any {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	prefix := table + "\x00"
	var best string
	for k, stack := range r.pending {
		if len(stack) == 0 || !strings.HasPrefix(k, prefix) {
			continue
		}
		best = k
	}
	if best == "" {
		return nil
	}
	stack := r.pending[best]
	row := stack[len(stack)-1]
	if len(stack) == 1 {
		delete(r.pending, best)
	} else {
		r.pending[best] = stack[:len(stack)-1]
	}
	return row
}

// auditIDString normalizes a hook id argument to the canonical string
// form used for pending-image keys and trail rows.
func auditIDString(id any) string {
	if id == nil {
		return ""
	}
	if s, _ := UUIDScalar.Serialize(id).(string); s != "" {
		return s
	}
	return fmt.Sprint(id)
}
