package inischema

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"example.com/omni/internal/pluginproto"
)

// Config value types a plugin schema field can declare. Aliases over
// internal/pluginproto so callers declare schemas against the SDK surface
// only (plugin modules cannot import internal/*).
type ConfigField = pluginproto.ConfigField

const (
	ConfigString = pluginproto.ConfigString
	ConfigInt    = pluginproto.ConfigInt
	ConfigFloat  = pluginproto.ConfigFloat
	ConfigBool   = pluginproto.ConfigBool
	ConfigEnum   = pluginproto.ConfigEnum
	ConfigSecret = pluginproto.ConfigSecret
)

// Ini-driven schemas: the shipped .ini file is the single source of truth
// for a plugin's operator-editable settings, so the plugins page can never
// drift from the RPM. The comment block above each key becomes the form's
// hint text; the value infers the editor type; trailing directives declare
// what inference cannot know:
//
//	; Relay port: 587 (STARTTLS) or 465 (implicit TLS).
//	; label: SMTP port, type: int, restart: true
//	COMMS_SMTP_PORT = 587
//
//	; Log level.
//	; options: debug|info|warn|error
//	LOG_LEVEL = info
//
// A commented-out key (`; KEY = value`) declares a field that is unset by
// default but documented: the value becomes the schema Default. Supported
// directives are label, type (string/int/float/bool/enum), options (implies
// enum), required, and restart. Unknown `word:` lines stay doc prose.
//
// Secrets never live in the ini (the envconfig sweep and docs/kb/
// configuration.md forbid it): declare them in code with WithSecret and
// supply their values from the environment in the caller, exactly like the
// existing loadXConfigFrom(values, secrets) split. A `type: secret`
// directive in the ini is refused, as are any directives on an ini key
// naming a WithSecret field (they would silently not apply). The SDK
// itself reads no environment.
//
// Dev isolation rides file layers, not env values: ResolveIniFiles answers
// which file supplies the schema (the complete shipped file, never a
// partial overlay), which files merge for reads (prod alone when installed;
// else the per-dev overlay, then the committed dev file, then the shipped
// base), and which file takes GUI saves (prod when installed, else the
// gitignored overlay, so dev saves never dirty the checked-in file).
//
// The dev file (configs/<name>.dev.ini, committed) is sparse: it names
// only keys where the shipped base carries an active prod value that is
// wrong for dev. A BLANK value means "use the code default" and wins over
// the base; an absent key falls through to it. Dev files never carry
// secrets (env-only, like every ini).
//
// **invariant:** ParseIniSchema reads the environment never; secret values
// reach DeclareConfig only through the caller's secrets map.

// IniSecret declares one env-only field: it joins the derived schema with
// Type secret, takes its value from the caller's secrets map (never the
// ini), and is refused on sets / kept out of the file by the existing
// serveConfigSet plumbing. After names an ini field the secret renders
// below, Before one it renders above; both empty appends it after all ini
// fields.
type IniSecret struct {
	Name            string
	Label           string
	Doc             string
	Required        bool
	RestartRequired bool
	After           string
	Before          string
}

// IniSchemaOption tunes ParseIniSchema. Code options win over ini
// directives, which win over inference — the ini stays the source of
// truth, the options cover what it cannot say (secrets) or must not
// repeat on every key (a universal restart default).
type IniSchemaOption func(*iniSchemaOpts)

type iniSchemaOpts struct {
	secrets        []IniSecret
	restartDefault bool
	labels         map[string]string
	types          map[string]string
	options        map[string][]string
	required       map[string]bool
	restart        map[string]bool
	defaults       map[string]any
	formats        map[string]string
}

// WithSecret declares one env-only field (see IniSecret). The value never
// comes from the ini: a smuggled ini key of the same name is ignored.
func WithSecret(s IniSecret) IniSchemaOption {
	return func(o *iniSchemaOpts) { o.secrets = append(o.secrets, s) }
}

// WithRestartDefault sets RestartRequired for fields carrying no restart:
// directive. False when unset, so new plugins opt into restart noise;
// converted plugins whose dialers build once at startup pass true to keep
// today's behavior.
func WithRestartDefault(restart bool) IniSchemaOption {
	return func(o *iniSchemaOpts) { o.restartDefault = restart }
}

// WithFieldLabel overrides one field's label.
func WithFieldLabel(name, label string) IniSchemaOption {
	return func(o *iniSchemaOpts) {
		if o.labels == nil {
			o.labels = map[string]string{}
		}
		o.labels[name] = label
	}
}

// WithFieldType overrides one field's type (one of the Config* constants).
func WithFieldType(name, typ string) IniSchemaOption {
	return func(o *iniSchemaOpts) {
		if o.types == nil {
			o.types = map[string]string{}
		}
		o.types[name] = typ
	}
}

// WithFieldOptions overrides one field's enum options (implies enum).
func WithFieldOptions(name string, options ...string) IniSchemaOption {
	return func(o *iniSchemaOpts) {
		if o.options == nil {
			o.options = map[string][]string{}
		}
		o.options[name] = append([]string(nil), options...)
	}
}

// WithFieldRequired overrides one field's required flag.
func WithFieldRequired(name string, required bool) IniSchemaOption {
	return func(o *iniSchemaOpts) {
		if o.required == nil {
			o.required = map[string]bool{}
		}
		o.required[name] = required
	}
}

// WithFieldRestart overrides one field's restart flag.
func WithFieldRestart(name string, restart bool) IniSchemaOption {
	return func(o *iniSchemaOpts) {
		if o.restart == nil {
			o.restart = map[string]bool{}
		}
		o.restart[name] = restart
	}
}

// WithFieldDefault overrides one field's schema default.
func WithFieldDefault(name string, v any) IniSchemaOption {
	return func(o *iniSchemaOpts) {
		if o.defaults == nil {
			o.defaults = map[string]any{}
		}
		o.defaults[name] = v
	}
}

// WithFieldFormat overrides one field's presentation format ("csv": the
// string renders as an inline item list; the wire value stays a string).
func WithFieldFormat(name, format string) IniSchemaOption {
	return func(o *iniSchemaOpts) {
		if o.formats == nil {
			o.formats = map[string]string{}
		}
		o.formats[name] = format
	}
}

// iniDirectiveKeys are the only lowercase `word:` comment lines consumed
// as schema directives; anything else stays doc prose. Lowercase-only is
// load-bearing: prose sentences starting with a capitalised word
// ("Options: interval=...") must never parse, so authors write directives
// lowercase and the parser matches them exactly.
var iniDirectiveKeys = map[string]bool{
	"label": true, "type": true, "options": true, "required": true, "restart": true,
	"format": true,
}

// iniCommentedKey matches a commented-out field declaration (`; KEY =
// value`). The key must be ALL_CAPS with whitespace before the `=` so
// prose carrying an assignment ("set FOO=false for that style") never
// declares a field — commented declarations always space the `=`.
var iniCommentedKey = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)\s+=\s*(.*)$`)

// iniDirectiveLine matches a `key: value` comment line. The key lookup is
// exact lowercase (see iniDirectiveKeys): a capitalised prose opener like
// "Options: ..." matches the shape but never the table, so it stays doc.
var iniDirectiveLine = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_-]*)\s*:\s*(.*)$`)

// ParseIniSchema derives a plugin's config schema from its shipped ini
// file: file order, comment blocks as Doc, inferred or directed types,
// and code-declared secrets. An active line always wins its key: it
// replaces a prior commented-out declaration (the comment was an example,
// the active line is live), while a repeated active line keeps the first
// (matching iniconfig.Pairs). An empty path or unreadable file is an error
// naming the path — a malformed shipped ini is undeployable, so callers
// fail fast rather than serve a half schema.
func ParseIniSchema(path string, opts ...IniSchemaOption) ([]ConfigField, error) {
	o := &iniSchemaOpts{}
	for _, opt := range opts {
		opt(o)
	}
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("config: no schema file (all candidates missing)")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("config: read schema %s: %w", path, err)
	}
	defer f.Close()

	type pendingField struct {
		name      string
		raw       string
		commented bool
		doc       []string
		dirs      map[string]string
		// docMark is len(pendingDoc) when a commented declaration is
		// emitted: the replace path below slices only the lines added
		// since, so shared prose never duplicates.
		docMark int
	}
	var ordered []pendingField
	seen := map[string]int{}
	secretNames := map[string]bool{}
	for _, s := range o.secrets {
		secretNames[s.Name] = true
	}
	var pendingDoc []string
	pendingDirs := map[string]string{}
	resetPending := func() {
		pendingDoc = nil
		pendingDirs = map[string]string{}
	}
	emit := func(name, raw string, commented bool) error {
		if secretNames[name] {
			// The value still loads from the ini (peer-auth defaults
			// carry no secret), but the form field is code-declared:
			// directives here would silently not apply, so refuse
			// them loudly instead of drifting.
			if len(pendingDirs) > 0 {
				return fmt.Errorf("field %q is env-only (WithSecret): directives %v belong on the WithSecret declaration, not the ini", name, pendingDirs)
			}
			resetPending()
			return nil
		}
		if idx, ok := seen[name]; ok {
			// An active line replaces a prior commented-out
			// declaration (example yielded to live) but inherits
			// its hint: directives between example and live line
			// would otherwise orphan the prose above the example.
			// Anything else keeps the first and drops the
			// repeat's comments.
			if !commented && ordered[idx].commented {
				merged := map[string]string{}
				for k, v := range ordered[idx].dirs {
					merged[k] = v
				}
				for k, v := range pendingDirs {
					merged[k] = v
				}
				extra := pendingDoc
				if mark := ordered[idx].docMark; mark <= len(pendingDoc) && mark > 0 {
					extra = pendingDoc[mark:]
				}
				ordered[idx] = pendingField{name: name, raw: raw, commented: false,
					doc: append(append([]string(nil), ordered[idx].doc...), extra...), dirs: merged}
			}
			resetPending()
			return nil
		}
		seen[name] = len(ordered)
		doc := append([]string(nil), pendingDoc...)
		dirs := map[string]string{}
		for k, v := range pendingDirs {
			dirs[k] = v
		}
		ordered = append(ordered, pendingField{name: name, raw: raw, commented: commented, doc: doc, dirs: dirs, docMark: len(pendingDoc)})
		// A commented-out declaration shares its prose block with the
		// siblings below it (one comment, several `; KEY =` lines), so
		// only directives reset — the doc carries forward until a blank
		// line or a live line ends the block.
		pendingDirs = map[string]string{}
		if !commented {
			pendingDoc = nil
		}
		return nil
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			// A blank line ends the header preamble or separates blocks:
			// pending comments attach to the next field only.
			pendingDoc = nil
			pendingDirs = map[string]string{}
			continue
		}
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			body := strings.TrimSpace(trimmed[1:])
			if m := iniCommentedKey.FindStringSubmatch(body); m != nil {
				if err := emit(m[1], strings.TrimSpace(m[2]), true); err != nil {
					return nil, fmt.Errorf("config: %s: %w", path, err)
				}
				continue
			}
			if m := iniDirectiveLine.FindStringSubmatch(body); m != nil {
				if iniDirectiveKeys[m[1]] {
					pendingDirs[m[1]] = strings.TrimSpace(m[2])
					continue
				}
			}
			// Bare `;` spacer lines carry no prose.
			if body != "" {
				pendingDoc = append(pendingDoc, body)
			}
			continue
		}
		idx := strings.IndexByte(trimmed, '=')
		if idx < 1 {
			continue
		}
		name := strings.TrimSpace(trimmed[:idx])
		if name == "" {
			continue
		}
		if err := emit(name, strings.TrimSpace(trimmed[idx+1:]), false); err != nil {
			return nil, fmt.Errorf("config: %s: %w", path, err)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("config: read schema %s: %w", path, err)
	}

	fields := make([]ConfigField, 0, len(ordered)+len(o.secrets))
	for _, pf := range ordered {
		cf, err := iniSchemaField(pf.name, pf.raw, pf.doc, pf.dirs, o)
		if err != nil {
			return nil, fmt.Errorf("config: %s: %w", path, err)
		}
		fields = append(fields, cf)
	}
	for _, s := range o.secrets {
		fields = insertSecret(fields, s, o)
	}
	return fields, nil
}

// iniSchemaField builds one ConfigField from a parsed ini entry. Precedence
// is code option, then ini directive, then inference (or the humanized
// label / restart default for presentation-only attributes).
func iniSchemaField(name, raw string, doc []string, dirs map[string]string, o *iniSchemaOpts) (ConfigField, error) {
	cf := ConfigField{Name: name}
	if v, ok := o.labels[name]; ok {
		cf.Label = v
	} else if v, ok := dirs["label"]; ok && v != "" {
		cf.Label = v
	} else {
		cf.Label = humanizeKey(name)
	}
	if len(doc) > 0 {
		cf.Doc = strings.Join(doc, " ")
	}

	typ := ""
	if v, ok := o.types[name]; ok {
		typ = v
	} else if v, ok := dirs["type"]; ok && v != "" {
		typ = strings.ToLower(v)
	}
	options := o.options[name]
	if optsRaw, ok := dirs["options"]; ok && options == nil {
		options = splitOptions(optsRaw)
	}
	if options != nil && typ == "" {
		typ = ConfigEnum
	}
	if options != nil && typ != ConfigEnum {
		return ConfigField{}, fmt.Errorf("field %q: options: implies enum, but type: is %q", name, typ)
	}
	if typ == "" {
		typ = inferIniType(raw)
	}
	switch typ {
	case ConfigString, ConfigInt, ConfigFloat, ConfigBool, ConfigEnum:
		// Usable as declared.
	case ConfigSecret:
		return ConfigField{}, fmt.Errorf("field %q: type: secret is refused — secrets never live in the ini; declare %q with WithSecret and supply it from the environment", name, name)
	default:
		return ConfigField{}, fmt.Errorf("field %q: unknown type %q (want string, int, float, bool, enum)", name, typ)
	}
	cf.Type = typ
	cf.Options = options
	if typ == ConfigEnum && len(options) == 0 {
		return ConfigField{}, fmt.Errorf("field %q: enum needs options: (or WithFieldOptions)", name)
	}

	if v, ok := o.required[name]; ok {
		cf.Required = v
	} else if v, ok := dirs["required"]; ok {
		b, err := parseIniBool(v)
		if err != nil {
			return ConfigField{}, fmt.Errorf("field %q: bad required: %q (want true or false)", name, v)
		}
		cf.Required = b
	}
	if v, ok := o.restart[name]; ok {
		cf.RestartRequired = v
	} else if v, ok := dirs["restart"]; ok {
		b, err := parseIniBool(v)
		if err != nil {
			return ConfigField{}, fmt.Errorf("field %q: bad restart: %q (want true or false)", name, v)
		}
		cf.RestartRequired = b
	} else {
		cf.RestartRequired = o.restartDefault
	}

	if v, ok := o.defaults[name]; ok {
		cf.Default = v
	} else if strings.TrimSpace(raw) != "" {
		cf.Default = iniTypedValue(raw)
	}

	format := ""
	if v, ok := o.formats[name]; ok {
		format = v
	} else if v, ok := dirs["format"]; ok {
		format = v
	}
	if format != "" && !iniKnownFormats[strings.ToLower(format)] {
		return ConfigField{}, fmt.Errorf("field %q: unknown format %q (want csv)", name, format)
	}
	cf.Format = strings.ToLower(format)
	return cf, nil
}

// iniKnownFormats are the presentation formats a directive may declare.
// Unknown values fail the parse loudly: a typo'd directive must break the
// build, not silently render a plain input.
var iniKnownFormats = map[string]bool{"csv": true}

// insertSecret splices a code-declared secret into the derived fields at
// its anchor (After: below the named field, Before: above it) so the form
// order matches the hand-written schema it replaces. A missing anchor (or
// none) appends at the end.
func insertSecret(fields []ConfigField, s IniSecret, o *iniSchemaOpts) []ConfigField {
	cf := ConfigField{Name: s.Name, Label: s.Label, Type: ConfigSecret, Doc: s.Doc,
		Required: s.Required, RestartRequired: s.RestartRequired}
	if cf.Label == "" {
		cf.Label = humanizeKey(s.Name)
	}
	if v, ok := o.labels[s.Name]; ok {
		cf.Label = v
	}
	if v, ok := o.restart[s.Name]; ok {
		cf.RestartRequired = v
	}
	if v, ok := o.required[s.Name]; ok {
		cf.Required = v
	}
	if s.After == "" && s.Before == "" {
		return append(fields, cf)
	}
	for i, f := range fields {
		if s.After != "" && f.Name == s.After {
			fields = append(fields[:i+1:i+1], append([]ConfigField{cf}, fields[i+1:]...)...)
			return fields
		}
		if s.Before != "" && f.Name == s.Before {
			fields = append(fields[:i:i], append([]ConfigField{cf}, fields[i:]...)...)
			return fields
		}
	}
	return append(fields, cf)
}

// humanizeKey renders an UPPER_SNAKE key as a form label ("CHAT_VOICE_MODEL_DIR"
// becomes "Chat voice model dir"). Authors polish display names with a label:
// directive; this only fills the gaps.
func humanizeKey(key string) string {
	label := strings.ToLower(strings.ReplaceAll(key, "_", " "))
	if label == "" {
		return key
	}
	return strings.ToUpper(label[:1]) + label[1:]
}

// inferIniType guesses the editor kind from the raw ini value: an explicit
// type: directive (or quoted value, which forces string) always wins.
func inferIniType(raw string) string {
	t := strings.TrimSpace(raw)
	if len(t) >= 2 {
		if (t[0] == '"' && t[len(t)-1] == '"') || (t[0] == '\'' && t[len(t)-1] == '\'') {
			return ConfigString
		}
	}
	switch strings.ToLower(t) {
	case "true", "false":
		return ConfigBool
	}
	if _, err := strconv.Atoi(t); err == nil {
		return ConfigInt
	}
	if _, err := strconv.ParseFloat(t, 64); err == nil {
		return ConfigFloat
	}
	return ConfigString
}

// iniTypedValue coerces a raw ini value to the Go type its schema field
// carries, so Defaults validate and the form seeds correctly.
func iniTypedValue(raw string) any {
	t := strings.TrimSpace(raw)
	if len(t) >= 2 {
		if (t[0] == '"' && t[len(t)-1] == '"') || (t[0] == '\'' && t[len(t)-1] == '\'') {
			return t[1 : len(t)-1]
		}
	}
	switch strings.ToLower(t) {
	case "true":
		return true
	case "false":
		return false
	}
	if n, err := strconv.Atoi(t); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(t, 64); err == nil {
		return f
	}
	return t
}

// splitOptions divides an options: directive on | (preferred) or commas.
func splitOptions(raw string) []string {
	sep := ","
	if strings.Contains(raw, "|") {
		sep = "|"
	}
	var out []string
	for _, part := range strings.Split(raw, sep) {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseIniBool reads a strict true/false directive value.
func parseIniBool(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("not a bool: %q", raw)
	}
}

// IniFiles resolves the three roles in a plugin's ini configuration (see
// the package comment): Schema is the complete commented file the schema
// derives from (never a partial overlay or dev file); Read merges in
// order with earlier entries winning; Write takes GUI saves.
type IniFiles struct {
	// Prod is the RPM-installed file (empty when unresolved — callers
	// always pass it literally, it is included for Read/Write
	// decisions, not discovery).
	Prod string
	// Schema is the first existing of prod, then the shipped bases.
	Schema string
	// Read merges in order: prod alone when installed (today's
	// first-file-wins, byte for byte); else the dev overlays, the
	// committed dev files, and the shipped bases. Missing files are
	// skipped by ReadConfigMerged.
	Read []string
	// Write is prod when installed, else the existing overlay, else the
	// first creatable overlay candidate (its directory exists).
	Write string
}

// ResolveIniFiles maps one plugin's ini layout onto its roles. overlays
// are the per-dev GUI-save targets (gitignored *.local.ini, one spelling
// per plausible CWD); devfiles are the committed dev defaults
// (configs/<name>.dev.ini, same spellings); bases are the shipped
// read-only sources in lookup order. The shared fallback is never a write
// target, so dev saves never dirty the checked-in file; overlays and dev
// files never apply in prod.
func ResolveIniFiles(prod string, overlays, devfiles, bases []string) IniFiles {
	f := IniFiles{Prod: prod}
	f.Schema = FirstExisting(append([]string{prod}, bases...)...)
	if _, err := os.Stat(prod); err == nil {
		f.Read = []string{prod}
		f.Write = prod
		return f
	}
	f.Read = append(append(append([]string{}, overlays...), devfiles...), bases...)
	f.Write = ""
	for _, o := range overlays {
		if _, err := os.Stat(o); err == nil {
			f.Write = o
			return f
		}
	}
	for _, o := range overlays {
		if st, err := os.Stat(filepath.Dir(o)); err == nil && st.IsDir() {
			f.Write = o
			return f
		}
	}
	if len(overlays) > 0 {
		f.Write = overlays[0]
	}
	return f
}

// FirstExisting returns the first path that exists, or "" when none does.
func FirstExisting(paths ...string) string {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// RepoConfigBase returns the repoDir-anchored candidate for a shipped
// plugin ini file (configs/<file> under the checkout the dev supervisor
// builds from). Multi-project `dev --all` stacks run each server with a
// different working directory, so CWD-relative candidates resolve for the
// checkout project and miss everywhere else; the supervisor passes
// --repo-dir (see RepoDirFromArgs) to every plugin it starts, so anchoring
// there keeps every stack resolving the same shipped base. Empty when
// repoDir is empty — production uses the RPM path and single-project dev
// uses the CWD spellings.
//
// Callers resolve it lazily, after main has parsed the flag:
//
//	func searchBases() []string {
//		return append(plugin.RepoConfigBase(repoAnchor, "search-plugin.ini"), searchBasePaths...)
//	}
func RepoConfigBase(repoDir, file string) []string {
	if d := strings.TrimSpace(repoDir); d != "" {
		return []string{filepath.Join(d, "configs", file)}
	}
	return nil
}

// RepoDirFromArgs reads the supervisor's --repo-dir flag (either
// --repo-dir=DIR or --repo-dir DIR) out of a plugin's arguments, returning
// "" when absent. Other arguments are ignored, so a plugin that has no
// flags of its own can call it with os.Args[1:] directly.
func RepoDirFromArgs(args []string) string {
	for i, a := range args {
		if v, ok := strings.CutPrefix(a, "--repo-dir="); ok {
			return strings.TrimSpace(v)
		}
		if a == "--repo-dir" && i+1 < len(args) {
			return strings.TrimSpace(args[i+1])
		}
	}
	return ""
}

// ProjectFromArgs reads the supervisor's --project flag (either
// --project=NAME or --project NAME) out of a plugin's arguments, returning
// "" when absent: production and single-project dev pass none. Other
// arguments are ignored, so a plugin that has no flags of its own can call
// it with os.Args[1:] directly.
func ProjectFromArgs(args []string) string {
	for i, a := range args {
		if v, ok := strings.CutPrefix(a, "--project="); ok {
			return strings.TrimSpace(v)
		}
		if a == "--project" && i+1 < len(args) {
			return strings.TrimSpace(args[i+1])
		}
	}
	return ""
}

// ProjectSlug reduces a project name (a directory base) to a Postgres-safe
// slug: lowercase alphanumerics and underscores, cropped to keep omni_<slug>
// inside the 63-byte identifier limit. It is the one slug rule: the
// project-server provisioner and every plugin database name derive from it.
func ProjectSlug(base string) (string, error) {
	var b strings.Builder
	for _, r := range strings.ToLower(base) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == ' ' || r == '.':
			b.WriteByte('_')
		}
	}
	slug := strings.Trim(b.String(), "_")
	if slug == "" {
		return "", fmt.Errorf("directory name %q has no database-safe characters", base)
	}
	if len(slug) > 58 {
		slug = slug[:58]
	}
	return slug, nil
}

// ProjectDatabaseURL shapes the DEFAULT database URL of a plugin that owns a
// database: with a non-empty project it returns defaultURL with its database
// replaced by omni_<ProjectSlug(project)>_<plugin>, keeping user, host and
// query, so `omni dev --all` servers never share a plugin's tables. It
// returns defaultURL unchanged when project is empty, when the slug rule
// rejects it, or when defaultURL does not parse.
//
// **invariant:** an explicitly configured URL always wins; callers apply this
// only as the fallback for an unset key, never over a configured value.
func ProjectDatabaseURL(defaultURL, project, plugin string) string {
	if strings.TrimSpace(project) == "" {
		return defaultURL
	}
	slug, err := ProjectSlug(project)
	if err != nil {
		return defaultURL
	}
	u, err := url.Parse(defaultURL)
	if err != nil {
		return defaultURL
	}
	u.Path = "/omni_" + slug + "_" + plugin
	u.RawPath = ""
	return u.String()
}

// ReadConfigMerged reads every existing file in paths, merging pairs with
// earlier paths winning per key. Missing files are skipped, so one call
// covers the dev overlay over the repo fallback. It never touches the
// process environment — non-secret configuration stays in the returned
// map (the caller threads it into its Config struct), while secrets
// arrive separately from the secrets file (never the ini).
func ReadConfigMerged(paths ...string) map[string]string {
	out := map[string]string{}
	for i := len(paths) - 1; i >= 0; i-- {
		if m, ok := ReadConfigFile(paths[i]); ok {
			for k, v := range m {
				out[k] = v
			}
		}
	}
	return out
}

// CheckPairs validates ini pairs against derived fields, returning one
// warning per problem, sorted by key for stable logs. Unknown keys (typos
// the loader would silently ignore) and values that do not parse as their
// declared type warn; empty values (unset uses the default) always pass,
// as do strings. A non-empty value on a secret-typed field warns —
// secrets must never appear in the ini file.
//
// It never fails: callers log the warnings and boot anyway. A typo'd key
// must surface, never brick a restart.
func CheckPairs(pairs map[string]string, fields []ConfigField) []string {
	byName := make(map[string]ConfigField, len(fields))
	for _, f := range fields {
		byName[f.Name] = f
	}
	var keys []string
	for k := range pairs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		raw := strings.TrimSpace(pairs[k])
		f, ok := byName[k]
		if !ok {
			out = append(out, fmt.Sprintf("config: %q is unknown (ignored — typo?)", k))
			continue
		}
		if raw == "" {
			continue
		}
		switch f.Type {
		case ConfigSecret:
			out = append(out, fmt.Sprintf("config: %q must never appear in the ini file (env-only)", k))
		case ConfigInt:
			if _, err := strconv.Atoi(raw); err != nil {
				out = append(out, fmt.Sprintf("config: %q = %q is not an int", k, raw))
			}
		case ConfigFloat:
			if _, err := strconv.ParseFloat(raw, 64); err != nil {
				out = append(out, fmt.Sprintf("config: %q = %q is not a number", k, raw))
			}
		case ConfigBool:
			if _, err := parseIniBool(raw); err != nil {
				out = append(out, fmt.Sprintf("config: %q = %q is not true or false", k, raw))
			}
		case ConfigEnum:
			hit := false
			for _, o := range f.Options {
				if raw == o {
					hit = true
					break
				}
			}
			if !hit {
				out = append(out, fmt.Sprintf("config: %q = %q is not one of %s", k, raw, strings.Join(f.Options, ", ")))
			}
		}
	}
	return out
}
