// Package engine — files.go wires per-`file` GraphQL fields.
//
// For each TableDef with a non-nil File block, the engine emits four
// fields:
//
//   - mutation requestUpload<Name>(input: ...): UploadResponse
//   - mutation requestUpdate<Name>(id: ID!, input: ...): UploadResponse
//   - mutation confirmUpload<Name>(id: ID!): <Name>
//   - query <name>DownloadURL(id: ID!): String!
//
// The resolvers translate to the configured storage.Storage backend
// (looked up by file-block name in FileStorages) and never stream
// bytes through themselves. Bytes flow directly between the client
// and the storage backend via presigned URLs.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/permissions"
	"example.com/omni/internal/storage"
)

// FileStorages maps a file-block name to its per-adapter storage
// backends. The inner map is keyed by adapter name (e.g. "s3",
// "drive"). Single-storage blocks have exactly one entry; multi-storage
// blocks have one entry per @storage directive.
//
// nil or missing outer entries surface as a "storage not configured"
// error from the resolver — useful in tests that build a schema with
// file blocks but don't care to wire actual storage.
type FileStorages map[string]map[string]storage.Storage

// BuildFileStorages constructs the storage backends for all file blocks
// in s. Each @storage directive drives storage.Open; adapters pull
// secrets from the process environment, so this function never handles
// credentials.
//
// Returns an empty (non-nil) map when s has no file blocks. Any adapter
// construction failure aborts the build — a misconfigured file block
// should fail server startup loudly.
func BuildFileStorages(s ir.Schema) (FileStorages, error) {
	out := FileStorages{}
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		if t.File == nil {
			continue
		}
		inner := map[string]storage.Storage{}
		for _, sc := range t.File.Storages {
			store, err := storage.Open(sc.Adapter, sc.Config)
			if err != nil {
				return nil, fmt.Errorf("file %q: open %s storage: %w", t.Name, sc.Adapter, err)
			}
			inner[sc.Adapter] = store
		}
		out[t.Name] = inner
	}
	return out, nil
}

// LocalServeHandlers returns the HTTP handlers any LocalStorage-backed
// file blocks need mounted (dev only). The key is the URL prefix the
// adapter signs against; cmd/server mounts each at that path so
// presigned local URLs resolve. Backblaze and other remote adapters
// contribute nothing here — their bytes never transit the server.
func (fs FileStorages) LocalServeHandlers() map[string]http.Handler {
	out := map[string]http.Handler{}
	for _, inner := range fs {
		for _, store := range inner {
			if ls, ok := store.(*storage.LocalStorage); ok {
				prefix, h := ls.ServeMount()
				out[prefix] = h
			}
		}
	}
	return out
}

// FederatedHandlers returns the HTTP handlers any federated-download
// adapters (Drive byte mode) need mounted. Unlike local handlers these
// spend server-held credentials, so cmd/server mounts them BEHIND omni
// auth — never beside the local (self-verifying) ones.
func (fs FileStorages) FederatedHandlers() map[string]http.Handler {
	out := map[string]http.Handler{}
	for _, inner := range fs {
		for _, store := range inner {
			if ds, ok := store.(*storage.DriveBytesStorage); ok {
				prefix, h := ds.ServeMount()
				out[prefix] = h
			}
		}
	}
	return out
}

// BuildGraphQLSchemaWithStorages is the file-aware entry point. When
// the schema has no file blocks, pass nil for storages — the function
// is otherwise identical to BuildGraphQLSchema.
func BuildGraphQLSchemaWithStorages(s ir.Schema, ds DataSource, es EventSource, hooks *Hooks, storages FileStorages) (graphql.Schema, error) {
	return BuildGraphQLSchemaWithExtras(s, ds, es, hooks, storages, nil)
}

// BuildGraphQLSchemaWithExtras extends BuildGraphQLSchemaWithStorages with
// optional hand-written query fields merged into the root Query type. Pass
// nil for extraQueries when no custom resolvers are needed.
func BuildGraphQLSchemaWithExtras(s ir.Schema, ds DataSource, es EventSource, hooks *Hooks, storages FileStorages, extraQueries graphql.Fields) (graphql.Schema, error) {
	return BuildGraphQLSchemaWithGroups(s, ds, es, hooks, nil, storages, extraQueries)
}

// BuildGraphQLSchemaWithGroups is the full entry point: it adds the
// group resolver that gates event delivery on @scoped tables and scoped
// channels. The engine passes its configured resolver; a nil resolver
// leaves event scoping inert, as it leaves row scoping inert.
func BuildGraphQLSchemaWithGroups(s ir.Schema, ds DataSource, es EventSource, hooks *Hooks, groups GroupResolver, storages FileStorages, extraQueries graphql.Fields, perms ...*permissions.Engine) (graphql.Schema, error) {
	var p *permissions.Engine
	if len(perms) > 0 {
		p = perms[0]
	}
	sch, _, err := buildGraphQLSchemaWithGroups(s, ds, es, hooks, groups, storages, extraQueries, nil, p)
	return sch, err
}

func buildGraphQLSchemaWithGroups(s ir.Schema, ds DataSource, es EventSource, hooks *Hooks, groups GroupResolver, storages FileStorages, extraQueries, extraMutations graphql.Fields, perms *permissions.Engine) (graphql.Schema, map[string]bool, error) {
	return buildGraphQLSchemaWithGroupsAccess(s, ds, es, hooks, groups, storages, extraQueries, extraMutations, perms, nil, nil)
}

func buildGraphQLSchemaWithGroupsAccess(s ir.Schema, ds DataSource, es EventSource, hooks *Hooks, groups GroupResolver, storages FileStorages, extraQueries, extraMutations graphql.Fields, perms *permissions.Engine, deps *RowAccessDeps, roleHolders RoleHolderFunc) (graphql.Schema, map[string]bool, error) {
	b := newSchemaBuilder(s, ds, es, hooks)
	b.groups = groups
	b.storages = storages
	b.extraQueries = extraQueries
	b.extraMutations = extraMutations
	b.perms = perms
	b.rowAccessDeps = deps
	b.roleHolders = roleHolders
	return b.build()
}

// newSchemaBuilder centralises the field-map allocation that
// BuildGraphQLSchema and BuildGraphQLSchemaWithStorages both share. It
// expands ticket kinds itself (deterministic, so callers that already
// expanded — engine.buildSchema registers hooks against the expanded
// schema — pass the ORIGINAL schema here and both sides agree).
func newSchemaBuilder(s ir.Schema, ds DataSource, es EventSource, hooks *Hooks) *schemaBuilder {
	expanded, kinds, err := ExpandTicketKinds(s)
	if err == nil {
		s = expanded
	}
	// An expansion error (anchor missing on hand-built IR) surfaces as a
	// schema build failure the first time a ticket mutation is missing;
	// the parser prevents it for DSL-sourced schemas.
	return &schemaBuilder{
		s:                 s,
		boundRootFields:   map[string]bool{},
		ds:                ds,
		es:                es,
		hooks:             hooks,
		ticketKinds:       kinds,
		objectTypes:       make(map[string]*graphql.Object, len(s.Tables)),
		createInputs:      make(map[string]*graphql.InputObject, len(s.Tables)),
		updateInputs:      make(map[string]*graphql.InputObject, len(s.Tables)),
		filterInputs:      make(map[string]*graphql.InputObject, len(s.Tables)),
		orderEnums:        make(map[string]*graphql.Enum, len(s.Tables)),
		orderClauseInputs: make(map[string]*graphql.InputObject, len(s.Tables)),
		scalarEnums:       make(map[string]*graphql.Enum),
		dwellColumnEnums:  make(map[string]*graphql.Enum),
	}
}

// uploadResponseObject is the shared GraphQL output type for
// requestUpload mutations. One per schema build.
func (b *schemaBuilder) uploadResponseObject() *graphql.Object {
	kvList := graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(uploadHeaderObject())))
	return graphql.NewObject(graphql.ObjectConfig{
		Name: "UploadResponse",
		Fields: graphql.Fields{
			"id":           &graphql.Field{Type: graphql.NewNonNull(graphql.ID)},
			"presignedURL": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
			"method":       &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
			"headers":      &graphql.Field{Type: kvList},
			// formParams carries POST body fields for Cloudinary uploads and
			// picker configuration for reference adapters (Drive/OneDrive/Dropbox).
			// Empty list for standard presigned-PUT adapters.
			"formParams": &graphql.Field{Type: kvList},
			"expiresAt":  &graphql.Field{Type: graphql.NewNonNull(graphql.DateTime)},
		},
	})
}

func uploadHeaderObject() *graphql.Object {
	return graphql.NewObject(graphql.ObjectConfig{
		Name: "UploadHeader",
		Fields: graphql.Fields{
			"name":  &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
			"value": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		},
	})
}

// requestUploadInput is the per-file-block input object for
// requestUpload mutations. The shape carries the standard metadata
// fields plus any FK columns the file row declared (so the row can be
// inserted complete in one call).
//
// externalKey is an optional field used by reference adapters (Drive,
// OneDrive, Dropbox). The client opens the native file picker, gets back
// the provider's file ID or share URL, and passes it here. The engine
// stores it as storage_key and skips byte-level size verification in
// confirmUpload.
func (b *schemaBuilder) requestUploadInput(t ir.TableDef) *graphql.InputObject {
	fields := graphql.InputObjectConfigFieldMap{
		"filename":    &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(graphql.String)},
		"mimeType":    &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(graphql.String)},
		"sizeBytes":   &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(graphql.Int)},
		"externalKey": &graphql.InputObjectFieldConfig{Type: graphql.String},
		// kind selects which @storage adapter to use. Required for multi-storage
		// file blocks; ignored for single-storage blocks (defaults to the only adapter).
		"kind": &graphql.InputObjectFieldConfig{Type: graphql.String},
	}
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.PrimaryKey || f.Hidden {
			continue
		}
		switch f.Name {
		case "filename", "mime_type", "size_bytes", "confirmed_at", "uploaded_at":
			continue
		}
		fields[fieldGQLName(f.Name)] = &graphql.InputObjectFieldConfig{
			Type: b.outputTypeFor(t.Name, *f),
		}
	}
	return graphql.NewInputObject(graphql.InputObjectConfig{
		Name:   "RequestUpload" + t.Name + "Input",
		Fields: fields,
	})
}

// requestUploadField builds the mutation field.
func (b *schemaBuilder) requestUploadField(t ir.TableDef, resp *graphql.Object, input *graphql.InputObject) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(resp),
		Args: graphql.FieldConfigArgument{
			"input":     &graphql.ArgumentConfig{Type: graphql.NewNonNull(input)},
			"expiresIn": expiresInArg(),
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			raw, _ := p.Args["input"].(map[string]any)
			ttl, err := linkTTL(p.Args)
			if err != nil {
				return nil, err
			}
			return b.resolveRequestUpload(p.Context, t, raw, ttl)
		},
	}
}

// resolveRequestUpload runs the requestUpload logic: validate MIME +
// size against the directives, generate a storage_key, insert the row
// with confirmed_at = NULL, mint a presigned URL.
func (b *schemaBuilder) resolveRequestUpload(ctx context.Context, t ir.TableDef, raw map[string]any, ttl time.Duration) (map[string]any, error) {
	inner, ok := b.storages[t.Name]
	if !ok || inner == nil {
		return nil, fmt.Errorf("file %q has no storage backend configured", t.Name)
	}

	// Pick the adapter. For single-storage blocks the kind arg is optional;
	// for multi-storage blocks the caller must supply it.
	kind, _ := raw["kind"].(string)
	store, err := pickStorage(inner, t.File.Storages, kind)
	if err != nil {
		return nil, err
	}
	// Normalise kind to the adapter name that was actually chosen.
	kind = adapterForStore(inner, store)

	filename, _ := raw["filename"].(string)
	mime, _ := raw["mimeType"].(string)
	var size int64
	switch v := raw["sizeBytes"].(type) {
	case int:
		size = int64(v)
	case int64:
		size = v
	case float64:
		size = int64(v)
	}
	externalKey, _ := raw["externalKey"].(string)
	isRef := isReferenceStorage(store)

	if filename == "" {
		return nil, fmt.Errorf("filename is required")
	}
	if err := checkUploadConstraints(t, mime, size, isRef); err != nil {
		return nil, err
	}

	fileID := newUUIDHex()
	// For reference adapters the externalKey (Drive file ID, share URL, etc.)
	// IS the storage_key — it's what PresignedDownload will be given later.
	// For byte-storage adapters use the standard group/fileID key.
	var storageKey string
	if isRef && externalKey != "" {
		storageKey = externalKey
	} else {
		group := "_"
		if v, ok := raw["groupId"].(string); ok && v != "" {
			group = v
		}
		storageKey = group + "/" + fileID
	}

	// Presign before insert: KeyMinter backends (Drive byte mode) create
	// the backend object here and return its canonical key, which replaces
	// the engine-minted fallback. Pure-signing adapters are unaffected by
	// the earlier call.
	var signed storage.PresignedURL
	storageKey, signed, err = presignUpload(ctx, store, storageKey, filename, mime, size, t.File.MaxSizeBytes, ttl)
	if err != nil {
		return nil, err
	}

	values := mapFromGraphQLInput(t, raw)
	values["id"] = fileID
	values["filename"] = filename
	values["mime_type"] = mime
	values["size_bytes"] = size
	values["storage_key"] = storageKey
	values["uploaded_at"] = time.Now().UTC()
	// confirmed_at left NULL.
	// For multi-storage blocks, record which adapter was chosen.
	if len(t.File.Storages) > 1 {
		values["kind"] = kind
	}

	if err := b.hooks.RunBeforeCreate(ctx, t, values); err != nil {
		return nil, err
	}
	row, err := b.ds.Insert(ctx, t, values, AllColumns(t))
	if err != nil {
		// A minted backend object with no row is an orphan nothing
		// references — retire it best-effort (the orphan GC only knows
		// rows). Pure-signing adapters minted nothing; Delete is a no-op
		// guard for reference adapters.
		if _, ok := store.(storage.KeyMinter); ok {
			_ = store.Delete(ctx, storageKey)
		}
		return nil, err
	}
	if err := b.hooks.RunAfterCreate(ctx, t, row); err != nil {
		return nil, err
	}

	return uploadResponse(fileID, signed), nil
}

// requestUpdateField builds the requestUpdate<Name>(id, input) mutation.
// It reserves a new version row superseding id: same logical file (folder,
// filename, group and other FKs inherited from the parent), new bytes
// described by input. The input shape is the shared RequestUpload input;
// kind is accepted but ignored — updates stay on the parent row's backend.
// The caller PUTs to the returned presigned URL and finishes with the
// regular confirmUpload mutation on the NEW row id.
func (b *schemaBuilder) requestUpdateField(t ir.TableDef, resp *graphql.Object, input *graphql.InputObject) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(resp),
		Args: graphql.FieldConfigArgument{
			"id":        &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.ID)},
			"input":     &graphql.ArgumentConfig{Type: graphql.NewNonNull(input)},
			"expiresIn": expiresInArg(),
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			id, _ := p.Args["id"].(string)
			raw, _ := p.Args["input"].(map[string]any)
			ttl, err := linkTTL(p.Args)
			if err != nil {
				return nil, err
			}
			return b.resolveRequestUpdate(p.Context, t, id, raw, ttl)
		},
	}
}

// resolveRequestUpdate runs the requestUpdate logic: load and validate the
// parent row, inherit its identity/location columns, mint a fresh
// storage_key, insert the child row with confirmed_at = NULL and
// supersedes_id pointing at the parent, and presign the upload.
func (b *schemaBuilder) resolveRequestUpdate(ctx context.Context, t ir.TableDef, id string, raw map[string]any, ttl time.Duration) (map[string]any, error) {
	inner, ok := b.storages[t.Name]
	if !ok || inner == nil {
		return nil, fmt.Errorf("file %q has no storage backend configured", t.Name)
	}
	parent, err := b.ds.GetByID(ctx, t, AllColumns(t), id)
	if err != nil {
		return nil, err
	}
	if parent == nil {
		return nil, fmt.Errorf("file row %s not found", id)
	}
	if v, ok := parent["confirmed_at"]; !ok || v == nil {
		return nil, fmt.Errorf("file row %s is not confirmed — confirm the upload before updating it", id)
	}

	// Same-backend only: the child's kind is the parent's kind, whatever
	// the input's kind arg says.
	kind, _ := parent["kind"].(string)
	store, err := pickStorage(inner, t.File.Storages, kind)
	if err != nil {
		return nil, err
	}

	mime, _ := raw["mimeType"].(string)
	var size int64
	switch v := raw["sizeBytes"].(type) {
	case int:
		size = int64(v)
	case int64:
		size = v
	case float64:
		size = int64(v)
	}
	if err := checkUploadConstraints(t, mime, size, isReferenceStorage(store)); err != nil {
		return nil, err
	}

	fileID := newUUIDHex()
	// Reference adapters keep the externalKey convention; byte-storage
	// adapters mint a fresh group/fileID key (never reuse the parent's —
	// the old object must remain addressable until supersede cleanup).
	var storageKey string
	if externalKey, _ := raw["externalKey"].(string); isReferenceStorage(store) && externalKey != "" {
		storageKey = externalKey
	} else {
		group := "_"
		if v, ok := parent["group_id"].(string); ok && v != "" {
			group = v
		}
		storageKey = group + "/" + fileID
	}
	parentName, _ := parent["filename"].(string)

	// Presign before insert (see resolveRequestUpload): KeyMinter
	// backends return the canonical key here.
	var signed storage.PresignedURL
	storageKey, signed, err = presignUpload(ctx, store, storageKey, parentName, mime, size, t.File.MaxSizeBytes, ttl)
	if err != nil {
		return nil, err
	}

	// Inherit the parent row wholesale (identity, location, lineage),
	// then overwrite the content descriptors and version linkage.
	values := make(map[string]any, len(parent)+4)
	for k, v := range parent {
		values[k] = v
	}
	values["id"] = fileID
	values["mime_type"] = mime
	values["size_bytes"] = size
	values["storage_key"] = storageKey
	values["supersedes_id"] = id
	values["uploaded_at"] = time.Now().UTC()
	// confirmed_at stays NULL until confirmUpload; updated_at (on blocks
	// carrying @timestamps) refreshes via its default.
	delete(values, "confirmed_at")
	delete(values, "updated_at")

	if err := b.hooks.RunBeforeCreate(ctx, t, values); err != nil {
		return nil, err
	}
	row, err := b.ds.Insert(ctx, t, values, AllColumns(t))
	if err != nil {
		if _, ok := store.(storage.KeyMinter); ok {
			_ = store.Delete(ctx, storageKey)
		}
		return nil, err
	}
	if err := b.hooks.RunAfterCreate(ctx, t, row); err != nil {
		return nil, err
	}

	return uploadResponse(fileID, signed), nil
}

// maxLinkTTL is how long a presigned link works unless its caller asks for
// less with expiresIn, and the longest it may ask for.
const maxLinkTTL = time.Hour

func expiresInArg() *graphql.ArgumentConfig {
	return &graphql.ArgumentConfig{Type: graphql.Int,
		Description: "Seconds the presigned link works for, 1 to 3600 (the default). A link works for whoever holds it, so ask for no more than you need."}
}

// linkTTL reads expiresIn. It only ever shortens a link: a value outside 1
// second to maxLinkTTL is refused, not adjusted.
func linkTTL(args map[string]any) (time.Duration, error) {
	v, ok := args["expiresIn"].(int)
	if !ok {
		return maxLinkTTL, nil
	}
	if v < 1 || v > int(maxLinkTTL/time.Second) {
		return 0, fmt.Errorf("expiresIn must be 1 to %d seconds", int(maxLinkTTL/time.Second))
	}
	return time.Duration(v) * time.Second, nil
}

// purgeObject deletes the stored bytes of row, one of file table t, for a
// delete<Name> asked to purge.
//
// **Ensures:** nil means nothing is left at the row's storage key. A row of a
// reference adapter has no bytes here, so nothing is deleted.
// **On error:** the bytes may still be there; the caller keeps the row, which is
// all that names them.
func (b *schemaBuilder) purgeObject(ctx context.Context, t ir.TableDef, row map[string]any) error {
	key, _ := row["storage_key"].(string)
	inner := b.storages[t.Name]
	if key == "" || inner == nil {
		return nil
	}
	kind, _ := row["kind"].(string)
	store, err := pickStorage(inner, t.File.Storages, kind)
	if err != nil {
		return err
	}
	if isReferenceStorage(store) {
		return nil
	}
	if err := store.Delete(ctx, key); err != nil {
		return fmt.Errorf("purge the stored file: %w", err)
	}
	return nil
}

// checkUploadConstraints validates one upload's MIME + size against the
// file block's directives. Shared by requestUpload and requestUpdate so
// the two entry points can never drift apart.
//
// Reference adapters accept sizeBytes=0 — the client may not know the
// size of a Drive/OneDrive/Dropbox file before picking it. Byte-storage
// adapters accept 0 too: a newly-created empty file (e.g. a blank
// document) is a legitimate upload; only a negative size is rejected.
func checkUploadConstraints(t ir.TableDef, mime string, size int64, isRef bool) error {
	if mime == "" {
		return fmt.Errorf("mimeType is required")
	}
	if size < 0 && !isRef {
		return fmt.Errorf("sizeBytes must not be negative")
	}
	if t.File.MaxSizeBytes > 0 && size > t.File.MaxSizeBytes {
		return fmt.Errorf("sizeBytes %d exceeds @maxsize(%d) for %s", size, t.File.MaxSizeBytes, t.Name)
	}
	if len(t.File.Mimetypes) > 0 && mime != "" && !mimeMatches(mime, t.File.Mimetypes) {
		return fmt.Errorf("mimeType %q is not in @mimetypes for %s", mime, t.Name)
	}
	return nil
}

// presignUpload mints the upload for one row. Most adapters purely sign
// the engine-minted fallbackKey — but KeyMinter backends (Drive byte
// mode) must create the backend object at presign time because the
// backend assigns IDs, so the canonical key they return replaces the
// fallback everywhere downstream (row insert, response, confirm).
func presignUpload(ctx context.Context, store storage.Storage, fallbackKey, fileName, mime string, size, maxSize int64, ttl time.Duration) (string, storage.PresignedURL, error) {
	opt := storage.UploadOptions{
		MimeType:     mime,
		MaxSizeBytes: maxSize,
		ExpectedSize: size,
		TTL:          ttl,
		FileName:     fileName,
	}
	if mk, ok := store.(storage.KeyMinter); ok {
		key, signed, err := mk.MintKey(ctx, opt)
		if err != nil {
			return "", storage.PresignedURL{}, fmt.Errorf("presign upload: %w", err)
		}
		return key, signed, nil
	}
	signed, err := store.PresignedUpload(ctx, fallbackKey, opt)
	if err != nil {
		return "", storage.PresignedURL{}, fmt.Errorf("presign upload: %w", err)
	}
	return fallbackKey, signed, nil
}

// uploadResponse renders a presigned upload as the UploadResponse GraphQL
// shape: headers and formParams as name/value lists.
func uploadResponse(fileID string, signed storage.PresignedURL) map[string]any {
	headers := make([]map[string]any, 0, len(signed.Headers))
	for k, v := range signed.Headers {
		headers = append(headers, map[string]any{"name": k, "value": v})
	}
	formParams := make([]map[string]any, 0, len(signed.FormParams))
	for k, v := range signed.FormParams {
		formParams = append(formParams, map[string]any{"name": k, "value": v})
	}
	return map[string]any{
		"id":           fileID,
		"presignedURL": signed.URL,
		"method":       signed.Method,
		"headers":      headers,
		"formParams":   formParams,
		"expiresAt":    signed.Expires,
	}
}

// confirmUploadField builds the mutation. The resolver calls Stat on
// byte-storage backends to verify the bytes arrived and match the expected
// size, then sets confirmed_at = now() and fires the eventbus event.
//
// For reference adapters (Drive, OneDrive, Dropbox) size verification is
// skipped. An optional externalKey argument allows the client to supply
// the provider file ID or share URL at confirmation time (overrides the
// key set at requestUpload).
func (b *schemaBuilder) confirmUploadField(t ir.TableDef, obj *graphql.Object) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(obj),
		Args: graphql.FieldConfigArgument{
			"id":          &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.ID)},
			"externalKey": &graphql.ArgumentConfig{Type: graphql.String},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			id, _ := p.Args["id"].(string)
			ext, _ := p.Args["externalKey"].(string)
			return b.resolveConfirmUpload(p.Context, t, id, ext)
		},
	}
}

func (b *schemaBuilder) resolveConfirmUpload(ctx context.Context, t ir.TableDef, id, externalKey string) (map[string]any, error) {
	inner, ok := b.storages[t.Name]
	if !ok || inner == nil {
		return nil, fmt.Errorf("file %q has no storage backend configured", t.Name)
	}
	row, err := b.ds.GetByID(ctx, t, AllColumns(t), id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("file row %s not found", id)
	}
	if v, ok := row["confirmed_at"]; ok && v != nil {
		return row, nil // already confirmed; idempotent
	}
	storageKey, _ := row["storage_key"].(string)
	if storageKey == "" {
		return nil, fmt.Errorf("file row %s has no storage_key", id)
	}

	// For multi-storage blocks, read the kind written at requestUpload time.
	kind, _ := row["kind"].(string)
	store, err := pickStorage(inner, t.File.Storages, kind)
	if err != nil {
		return nil, err
	}

	// Reference adapters: optionally update storage_key with the provider
	// file ID the client obtained from the picker, then skip size verification.
	if isReferenceStorage(store) {
		if externalKey != "" && externalKey != storageKey {
			storageKey = externalKey
			if _, err := b.ds.Update(ctx, t, id,
				map[string]any{"storage_key": storageKey}, AllColumns(t)); err != nil {
				return nil, fmt.Errorf("update storage_key: %w", err)
			}
		}
	} else {
		size, _, err := store.Stat(ctx, storageKey)
		if err != nil {
			return nil, fmt.Errorf("stat: %w", err)
		}
		expectedSize := toInt64(row["size_bytes"])
		if expectedSize > 0 && size != expectedSize {
			return nil, fmt.Errorf("uploaded size %d does not match expected %d for file %s", size, expectedSize, id)
		}
	}
	values := map[string]any{"confirmed_at": time.Now().UTC()}
	if err := b.hooks.RunBeforeUpdate(ctx, t, id, values); err != nil {
		return nil, err
	}
	updated, err := b.ds.Update(ctx, t, id, values, AllColumns(t))
	if err != nil || updated == nil {
		return updated, err
	}
	if err := b.hooks.RunAfterUpdate(ctx, t, updated); err != nil {
		return nil, err
	}
	b.maybePublishFileEvent(ctx, t, "uploaded", updated)
	// A confirmed child retires its parent's bytes (delete-on-supersede).
	// The parent row stays for history and stable old links — only the
	// object goes, and backend lifecycle rules are the recovery window.
	// Best-effort: the child is confirmed either way, and a failed delete
	// must not strand a good upload. Quota note: whoever called update
	// writes the −StorageDelta for the retired bytes — the engine keeps
	// no quota ledger (see quotas-and-rate-limits.md).
	if parentID, _ := updated["supersedes_id"].(string); parentID != "" {
		if prow, err := b.ds.GetByID(ctx, t, AllColumns(t), parentID); err == nil && prow != nil {
			if pkey, _ := prow["storage_key"].(string); pkey != "" {
				_ = store.Delete(ctx, pkey)
			}
		}
	}
	return updated, nil
}

// downloadURLField returns a presigned GET URL for a confirmed file. The row
// resolves through the same permission and scope path as the table's by-id
// read: the caller needs `read` on the table (BeforeRead) and the row must
// be in their scope (AfterRead). A row the caller may not read answers the
// same "not found" a missing id gets, so the field never confirms that an
// id exists.
func (b *schemaBuilder) downloadURLField(t ir.TableDef) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.String),
		Args: graphql.FieldConfigArgument{
			"id":        &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.ID)},
			"expiresIn": expiresInArg(),
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			id, _ := p.Args["id"].(string)
			ttl, err := linkTTL(p.Args)
			if err != nil {
				return nil, err
			}
			inner, ok := b.storages[t.Name]
			if !ok || inner == nil {
				return nil, fmt.Errorf("file %q has no storage backend configured", t.Name)
			}
			if err := b.hooks.RunBeforeRead(p.Context, t, id); err != nil {
				return nil, fmt.Errorf("file row %s not found", id)
			}
			row, err := b.ds.GetByID(p.Context, t, AllColumns(t), id)
			if err != nil {
				return nil, err
			}
			if row == nil {
				return nil, fmt.Errorf("file row %s not found", id)
			}
			if err := b.hooks.RunAfterRead(p.Context, t, row); err != nil {
				return nil, fmt.Errorf("file row %s not found", id)
			}
			storageKey, _ := row["storage_key"].(string)
			if storageKey == "" {
				return nil, fmt.Errorf("file row %s has no storage_key", id)
			}
			kind, _ := row["kind"].(string)
			store, err := pickStorage(inner, t.File.Storages, kind)
			if err != nil {
				return nil, err
			}
			signed, err := store.PresignedDownload(p.Context, storageKey, ttl)
			if err != nil {
				return nil, fmt.Errorf("presign download: %w", err)
			}
			return signed.URL, nil
		},
	}
}

// maybePublishFileEvent fires <file>.<action> on the eventbus when t
// is a file block and the DataSource also implements EventPublisher.
func (b *schemaBuilder) maybePublishFileEvent(ctx context.Context, t ir.TableDef, action string, row map[string]any) {
	if t.File == nil {
		return
	}
	maybePublishEvent(ctx, b.ds, t, action, row)
}

// mimeMatches checks the @mimetypes whitelist.
func mimeMatches(got string, allowed []string) bool {
	for _, want := range allowed {
		if got == want {
			return true
		}
		if strings.HasSuffix(want, "/*") {
			if strings.HasPrefix(got, want[:len(want)-1]) {
				return true
			}
		}
	}
	return false
}

// newUUIDHex generates a 32-hex-char identifier. Used for file row
// PKs at requestUpload time, before the row hits the DB. We avoid the
// google/uuid dependency here to keep the storage package lean —
// the same string format the rest of the engine emits.
func newUUIDHex() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	// Format as a standard UUID.
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	dst := make([]byte, 36)
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst)
}

// isReferenceStorage reports whether the storage adapter is a reference
// type (Drive, OneDrive, Dropbox) that stores external file IDs rather
// than controlling bytes. The engine skips byte-level size verification
// for reference adapters.
func isReferenceStorage(s storage.Storage) bool {
	r, ok := s.(storage.ReferenceStorage)
	return ok && r.IsReference()
}

// pickStorage selects the right storage.Storage from inner for a request.
// When kind is empty and there is exactly one adapter, that adapter is
// returned. When kind is specified it must match a declared adapter name.
// For multi-storage blocks with no kind supplied, an error is returned.
func pickStorage(inner map[string]storage.Storage, declared []ir.StorageConfig, kind string) (storage.Storage, error) {
	if kind == "" {
		if len(inner) == 1 {
			for _, s := range inner {
				return s, nil
			}
		}
		// Build sorted list of valid kinds for the error message.
		kinds := make([]string, 0, len(declared))
		for _, sc := range declared {
			kinds = append(kinds, sc.Adapter)
		}
		return nil, fmt.Errorf("kind is required for this file block — valid values: %s", strings.Join(kinds, ", "))
	}
	store, ok := inner[kind]
	if !ok {
		kinds := make([]string, 0, len(declared))
		for _, sc := range declared {
			kinds = append(kinds, sc.Adapter)
		}
		return nil, fmt.Errorf("unknown storage kind %q — valid values: %s", kind, strings.Join(kinds, ", "))
	}
	return store, nil
}

// adapterForStore returns the adapter name (key) that maps to store in inner.
// Used to normalise the kind after pickStorage selects a default.
func adapterForStore(inner map[string]storage.Storage, store storage.Storage) string {
	for k, s := range inner {
		if s == store {
			return k
		}
	}
	return ""
}

func toInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	}
	return 0
}
