package inischema

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRepoConfigBase pins the multi-project dev contract: with a repo dir
// (the dev supervisor always passes --repo-dir), the shipped base resolves
// under the checkout regardless of process CWD; empty, there is no
// candidate (production uses the RPM path, single-project dev uses CWD
// spellings).
func TestRepoConfigBase(t *testing.T) {
	root := filepath.Join("x", "checkout")
	got := RepoConfigBase(root, "search-plugin.ini")
	want := []string{filepath.Join("x", "checkout", "configs", "search-plugin.ini")}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("RepoConfigBase = %v, want %v", got, want)
	}
	if got := RepoConfigBase("", "search-plugin.ini"); got != nil {
		t.Fatalf("RepoConfigBase without a repo dir = %v, want nil", got)
	}
}

// TestRepoDirFromArgs: both flag spellings parse, other arguments are
// ignored, and the environment is never consulted.
func TestRepoDirFromArgs(t *testing.T) {
	t.Setenv("OMNI_REPO_DIR", "/from/env")
	cases := []struct {
		args []string
		want string
	}{
		{nil, ""},
		{[]string{"--other", "x"}, ""},
		{[]string{"--repo-dir=/a/b"}, "/a/b"},
		{[]string{"--x", "--repo-dir", "/a/b"}, "/a/b"},
		{[]string{"--repo-dir"}, ""},
	}
	for _, tc := range cases {
		if got := RepoDirFromArgs(tc.args); got != tc.want {
			t.Errorf("RepoDirFromArgs(%v) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

// TestProjectFromArgs: both flag spellings parse and other arguments are
// ignored.
func TestProjectFromArgs(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{nil, ""},
		{[]string{"--repo-dir=/a"}, ""},
		{[]string{"--project=codega"}, "codega"},
		{[]string{"--x", "--project", "my proj"}, "my proj"},
		{[]string{"--project"}, ""},
	}
	for _, tc := range cases {
		if got := ProjectFromArgs(tc.args); got != tc.want {
			t.Errorf("ProjectFromArgs(%v) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

// TestProjectSlug: the one slug rule keeps only database-safe characters,
// rejects names with none, and crops so omni_<slug> fits Postgres's
// 63-byte identifier limit.
func TestProjectSlug(t *testing.T) {
	for dir, want := range map[string]string{
		"codega":     "codega",
		"My Project": "my_project",
		"acme-corp.": "acme_corp",
		"garnish2":   "garnish2",
	} {
		got, err := ProjectSlug(dir)
		if err != nil || got != want {
			t.Errorf("ProjectSlug(%q) = (%q, %v), want (%q, nil)", dir, got, err, want)
		}
	}
	if _, err := ProjectSlug("---"); err == nil {
		t.Error("ProjectSlug(---) should fail: nothing database-safe left")
	}
	long, err := ProjectSlug(strings.Repeat("a", 100))
	if err != nil || len("omni_"+long) > 63 {
		t.Errorf("long slug not cropped: %q (omni_+=%d)", long, len("omni_"+long))
	}
}

// TestProjectDatabaseURL: a project swaps only the database name; with no
// project, an unusable project name or an unparsable URL the default is
// returned untouched.
func TestProjectDatabaseURL(t *testing.T) {
	const def = "postgres://u:p@localhost:5432/omni_search?sslmode=disable"
	cases := []struct {
		name, def, project, plugin, want string
	}{
		{"project", def, "codega", "search", "postgres://u:p@localhost:5432/omni_codega_search?sslmode=disable"},
		{"slugged", def, "My Project", "relay", "postgres://u:p@localhost:5432/omni_my_project_relay?sslmode=disable"},
		{"no project", def, "", "search", def},
		{"blank project", def, "  ", "search", def},
		{"unusable project", def, "---", "search", def},
		{"unparsable url", "postgres://u:p@host:bad/db", "codega", "search", "postgres://u:p@host:bad/db"},
	}
	for _, tc := range cases {
		if got := ProjectDatabaseURL(tc.def, tc.project, tc.plugin); got != tc.want {
			t.Errorf("%s: ProjectDatabaseURL = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// writeTempIni drops content at dir/name and returns the path.
func writeTempIni(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func fieldByName(t *testing.T, fields []ConfigField, name string) ConfigField {
	t.Helper()
	for _, f := range fields {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("field %q missing (have %v)", name, fieldNames(fields))
	return ConfigField{}
}

func fieldNames(fields []ConfigField) []string {
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, f.Name)
	}
	return out
}

// TestParseIniSchema_DocTypeDirectives pins the core promise: the comment
// above each line populates the form hint, values infer the editor type,
// and directives declare what inference cannot know.
func TestParseIniSchema_DocTypeDirectives(t *testing.T) {
	dir := t.TempDir()
	path := writeTempIni(t, dir, "demo-plugin.ini", `# header preamble, never a hint.

# Port the server listens on.
# label: Port
# type: int
# required: true
# restart: true
PORT = 8080

# Log level.
# options: debug|info|warn|error
LOG_LEVEL = info

# Human name.
DISPLAY_NAME = "8080"

# Ratio cap, unset by default.
# type: float
; RATIO = 0.75

# Feature flag.
# restart: false
VERBOSE = true
`)
	fields, err := ParseIniSchema(path, WithRestartDefault(true))
	if err != nil {
		t.Fatalf("ParseIniSchema: %v", err)
	}
	if len(fields) != 5 {
		t.Fatalf("fields = %v, want 5", fieldNames(fields))
	}
	// File order is preserved for the form.
	wantOrder := []string{"PORT", "LOG_LEVEL", "DISPLAY_NAME", "RATIO", "VERBOSE"}
	for i, name := range wantOrder {
		if fields[i].Name != name {
			t.Errorf("fields[%d] = %q, want %q (file order)", i, fields[i].Name, name)
		}
	}

	port := fieldByName(t, fields, "PORT")
	if port.Type != ConfigInt || port.Label != "Port" || !port.Required || !port.RestartRequired {
		t.Errorf("PORT = %+v, want int/Port/required/restart", port)
	}
	if port.Doc != "Port the server listens on." {
		t.Errorf("PORT.Doc = %q", port.Doc)
	}
	if port.Default != 8080 {
		t.Errorf("PORT.Default = %v (%T), want 8080", port.Default, port.Default)
	}

	level := fieldByName(t, fields, "LOG_LEVEL")
	if level.Type != ConfigEnum || level.Label != "Log level" {
		t.Errorf("LOG_LEVEL = %+v, want enum/Log level", level)
	}
	if len(level.Options) != 4 || level.Options[0] != "debug" || level.Options[3] != "error" {
		t.Errorf("LOG_LEVEL.Options = %v", level.Options)
	}

	name := fieldByName(t, fields, "DISPLAY_NAME")
	if name.Type != ConfigString || name.Default != "8080" {
		t.Errorf("DISPLAY_NAME = %+v, want quoted string staying a string", name)
	}

	ratio := fieldByName(t, fields, "RATIO")
	if ratio.Type != ConfigFloat || ratio.Default != 0.75 {
		t.Errorf("RATIO = %+v, want float 0.75 from the commented default", ratio)
	}

	verbose := fieldByName(t, fields, "VERBOSE")
	if verbose.Type != ConfigBool || verbose.Default != true {
		t.Errorf("VERBOSE = %+v, want bool true", verbose)
	}
	if verbose.RestartRequired {
		t.Error("VERBOSE.RestartRequired: per-field restart: false must beat WithRestartDefault(true)")
	}
}

// TestParseIniSchema_SecretsStayInCode pins the split: env-only fields are
// declared in code, an ini key of the same name is ignored for schema, and
// a type: secret directive in the ini is refused outright.
func TestParseIniSchema_SecretsStayInCode(t *testing.T) {
	dir := t.TempDir()
	path := writeTempIni(t, dir, "demo-plugin.ini", `# Relay host.
HOST = mail.example.com

# Smuggled secret: must never surface.
API_TOKEN = ini-secret
`)
	fields, err := ParseIniSchema(path,
		WithSecret(IniSecret{Name: "API_TOKEN", Label: "API token", Doc: "Set via env.", After: "HOST"}),
	)
	if err != nil {
		t.Fatalf("ParseIniSchema: %v", err)
	}
	if len(fields) != 2 {
		t.Fatalf("fields = %v, want HOST + API_TOKEN", fieldNames(fields))
	}
	if fields[0].Name != "HOST" || fields[1].Name != "API_TOKEN" {
		t.Errorf("order = %v, want secret spliced After its anchor", fieldNames(fields))
	}
	tok := fields[1]
	if tok.Type != ConfigSecret || tok.Label != "API token" || tok.Doc != "Set via env." {
		t.Errorf("secret = %+v", tok)
	}
	if tok.Default != nil {
		t.Errorf("secret Default = %v, want nil (the ini value must not leak)", tok.Default)
	}

	bad := writeTempIni(t, dir, "bad-plugin.ini", "# smuggled\n# type: secret\nAPI_TOKEN =\n")
	if _, err := ParseIniSchema(bad); err == nil {
		t.Error("type: secret in the ini passed, want refusal")
	}

	directiveOnSecret := writeTempIni(t, dir, "directive-secret.ini", "# Relay host.\nHOST = h\n# Prod URL.\n# label: Database URL\nDB_URL = postgres:///x\n")
	if _, err := ParseIniSchema(directiveOnSecret, WithSecret(IniSecret{Name: "DB_URL"})); err == nil {
		t.Error("directives on an env-only key passed, want refusal (they would silently not apply)")
	}
}

// TestParseIniSchema_RejectsBadDirectives: a typo'd directive fails the
// parse loudly (CI pins the real files; packaging must never ship one).
func TestParseIniSchema_RejectsBadDirectives(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct{ name, body string }{
		{"bad type", "# type: integer\nPORT = 1\n"},
		{"enum without options", "# type: enum\nMODE = a\n"},
		{"options with scalar type", "# type: int\n# options: a|b\nN = 1\n"},
		{"bad required", "# required: yes\nHOST = h\n"},
		{"bad restart", "# restart: sometimes\nHOST = h\n"},
		{"bad format", "# format: yaml\nHOST = h\n"},
	} {
		path := writeTempIni(t, dir, tc.name+".ini", tc.body)
		if _, err := ParseIniSchema(path); err == nil {
			t.Errorf("%s passed, want an error", tc.name)
		}
	}
}

// TestParseIniSchema_FormatCSV: a format: directive rides the schema so
// the form can render an item list; the wire type stays a string.
func TestParseIniSchema_FormatCSV(t *testing.T) {
	dir := t.TempDir()
	path := writeTempIni(t, dir, "demo-plugin.ini", "# Comma-separated drivers.\n# format: csv\nDRIVERS = oidc,email\n")
	fields, err := ParseIniSchema(path)
	if err != nil {
		t.Fatalf("ParseIniSchema: %v", err)
	}
	if len(fields) != 1 {
		t.Fatalf("fields = %v, want DRIVERS only", fieldNames(fields))
	}
	if fields[0].Type != ConfigString || fields[0].Format != "csv" {
		t.Errorf("DRIVERS = %+v, want string type with csv format", fields[0])
	}
}

// TestParseIniSchema_MissingFile names the path: callers fail fast with an
// actionable message, never a half schema.
func TestParseIniSchema_MissingFile(t *testing.T) {
	if _, err := ParseIniSchema(""); err == nil {
		t.Error("empty path passed")
	}
	if _, err := ParseIniSchema(filepath.Join(t.TempDir(), "absent.ini")); err == nil {
		t.Error("absent file passed")
	}
}

// TestParseIniSchema_RealFiles guards the shipped inis: every field the
// plugins page renders still derives, with the labels, types, hints, and
// required flags the hand-written schemas carried. An ini edit that breaks
// a directive fails here, before packaging.
func TestParseIniSchema_RealFiles(t *testing.T) {
	// Tests run with CWD = the plugin package dir: the repo fallbacks are
	// one level up, mirroring each plugin's own base candidates.
	for _, tc := range []struct {
		path   string
		opts   []IniSchemaOption
		fields map[string]ConfigField
	}{
		{"../configs/chat-plugin.ini", []IniSchemaOption{WithRestartDefault(true)}, map[string]ConfigField{
			"CHAT_VOICE_MODEL_DIR":   {Label: "Voice model directory", Type: ConfigString, RestartRequired: true},
			"CHAT_VOICE_CONCURRENCY": {Label: "Voice concurrency", Type: ConfigInt, RestartRequired: true},
			"ORT_LIB_PATH":           {Label: "ONNX Runtime library", Type: ConfigString, RestartRequired: true},
		}},
		{"../configs/comms-plugin.ini", []IniSchemaOption{WithRestartDefault(true)}, map[string]ConfigField{
			"OMNI_ENDPOINT":           {Label: "Omni endpoint", Type: ConfigString, RestartRequired: true},
			"COMMS_SMTP_HOST":         {Label: "SMTP host", Type: ConfigString, Required: true, RestartRequired: true},
			"COMMS_SMTP_PORT":         {Label: "SMTP port", Type: ConfigInt, RestartRequired: true},
			"COMMS_USE_STARTTLS":      {Label: "Use STARTTLS", Type: ConfigBool, RestartRequired: true},
			"COMMS_MAX_RECIPIENTS":    {Label: "Max recipients", Type: ConfigInt, RestartRequired: true},
			"COMMS_FROM_ADDRESS":      {Label: "From address", Type: ConfigString, Required: true, RestartRequired: true},
			"COMMS_IMAP_TLS":          {Label: "IMAP TLS", Type: ConfigBool, RestartRequired: true},
			"COMMS_INBOX_POLL_SECS":   {Label: "Inbox poll seconds", Type: ConfigInt, RestartRequired: true},
			"COMMS_TWILIO_SID":        {Label: "Twilio SID", Type: ConfigString, RestartRequired: true},
			"COMMS_WHATSAPP_PHONE_ID": {Label: "WhatsApp phone ID", Type: ConfigString, RestartRequired: true},
		}},
		{"../configs/relay-plugin.ini", []IniSchemaOption{
			WithRestartDefault(true),
			WithSecret(IniSecret{Name: "RELAY_DATABASE_URL", RestartRequired: true, After: "OMNI_ENDPOINT"}),
		}, map[string]ConfigField{
			"OMNI_ENDPOINT":        {Label: "Omni endpoint", Type: ConfigString, RestartRequired: true},
			"RELAY_DATABASE_URL":   {Type: ConfigSecret, RestartRequired: true},
			"RELAY_WORKERS":        {Label: "Workers", Type: ConfigInt, RestartRequired: true},
			"RELAY_POLL_INTERVAL":  {Label: "Poll interval", Type: ConfigString, RestartRequired: true},
			"RELAY_RETENTION_DAYS": {Label: "Retention days", Type: ConfigInt, RestartRequired: true},
			"RELAY_MAX_ATTEMPTS":   {Label: "Max attempts", Type: ConfigInt, RestartRequired: true},
			"RELAY_SCHEDULES":      {Label: "Relay schedules", Type: ConfigString, RestartRequired: true},
			"RELAY_EVENT_RULES":    {Label: "Relay event rules", Type: ConfigString, RestartRequired: true},
		}},
		{"../configs/search-plugin.ini", []IniSchemaOption{
			WithRestartDefault(true),
			WithSecret(IniSecret{Name: "SEARCH_DATABASE_URL", RestartRequired: true, Before: "EMBED_MODEL_DIR"}),
			WithSecret(IniSecret{Name: "LLM_API_KEY", RestartRequired: true, After: "LLM_MODEL"}),
		}, map[string]ConfigField{
			"SEARCH_DATABASE_URL":          {Type: ConfigSecret, RestartRequired: true},
			"EMBED_MODEL":                  {Label: "Embed model", Type: ConfigString, RestartRequired: true},
			"EMBED_INDEX_ENDPOINTS":        {Label: "Remote embedding endpoints", Type: ConfigString, RestartRequired: true, Format: "csv"},
			"EMBED_INDEX_CONCURRENCY":      {Label: "Remote embedding concurrency", Type: ConfigInt, RestartRequired: true},
			"LLM_ENDPOINT":                 {Label: "LLM endpoint", Type: ConfigString, RestartRequired: true},
			"LLM_MODEL":                    {Label: "LLM model", Type: ConfigString, RestartRequired: true},
			"LLM_API_KEY":                  {Type: ConfigSecret, RestartRequired: true},
			"LLM_INPUT_PRICE_PER_MILLION":  {Label: "Input price /M", Type: ConfigFloat, RestartRequired: true},
			"LLM_OUTPUT_PRICE_PER_MILLION": {Label: "Output price /M", Type: ConfigFloat, RestartRequired: true},
			"CACHE_QUERY_TTL":              {Label: "Query cache TTL", Type: ConfigString, RestartRequired: true},
			"CACHE_QUERY_MAX":              {Label: "Query cache max", Type: ConfigInt, RestartRequired: true},
			"SEARCH_SOURCES":               {Label: "Sources", Type: ConfigString, RestartRequired: true, Format: "csv"},
			"SEARCH_KB_ROOTS":              {Label: "KB checkout roots", Type: ConfigString, RestartRequired: true, Format: "csv"},
		}},
		{"../configs/wiki-plugin.ini", []IniSchemaOption{WithRestartDefault(true)}, map[string]ConfigField{
			"OMNI_ENDPOINT":       {Label: "Omni endpoint", Type: ConfigString, RestartRequired: true},
			"WIKI_BACKEND":        {Label: "Backend", Type: ConfigEnum, RestartRequired: true},
			"WIKI_GIT_WORKTREE":   {Label: "Git worktree", Type: ConfigString, RestartRequired: true},
			"WIKI_CONTENT_DIR":    {Label: "Content folder", Type: ConfigString, RestartRequired: true},
			"WIKI_SEARCH_REPO_ID": {Label: "Search repo id", Type: ConfigString, RestartRequired: true},
		}},
		{"../configs/git-plugin.ini", []IniSchemaOption{WithRestartDefault(true)}, map[string]ConfigField{
			"OMNI_ENDPOINT":     {Label: "Omni endpoint", Type: ConfigString, RestartRequired: true},
			"GIT_REPO_URL":      {Label: "Repository URL", Type: ConfigString, Required: true, RestartRequired: true},
			"GIT_REPO_DIR":      {Label: "Repository directory", Type: ConfigString, RestartRequired: true},
			"GIT_SSH_KEY":       {Label: "SSH private key", Type: ConfigString, RestartRequired: true},
			"GIT_DRAFT_PREFIX":  {Label: "Draft prefix", Type: ConfigString, RestartRequired: true},
			"GIT_PULL_INTERVAL": {Label: "Pull interval", Type: ConfigString, RestartRequired: true},

			"GIT_COMMAND_TIMEOUT": {Label: "Time for a git command", Type: ConfigString, RestartRequired: true},
			"GIT_CLONE_TIMEOUT":   {Label: "Time for a clone", Type: ConfigString, RestartRequired: true},
		}},
		{"../configs/auth-plugin.ini", []IniSchemaOption{WithRestartDefault(true)}, map[string]ConfigField{
			"OMNI_ENDPOINT":         {Label: "Omni endpoint", Type: ConfigString, RestartRequired: true},
			"AUTH_DRIVERS":          {Label: "Drivers", Type: ConfigString, RestartRequired: true, Format: "csv"},
			"AUTH_OIDC_PROVIDERS":   {Label: "OIDC providers", Type: ConfigString, RestartRequired: true},
			"AUTH_OTP_TTL":          {Label: "Email OTP TTL", Type: ConfigString, RestartRequired: true},
			"AUTH_OTP_LENGTH":       {Label: "Email OTP length", Type: ConfigInt, RestartRequired: true},
			"AUTH_OTP_MAX_ATTEMPTS": {Label: "Email OTP max attempts", Type: ConfigInt, RestartRequired: true},
			"AUTH_AD_URL":           {Label: "AD URL (stub)", Type: ConfigString, RestartRequired: true},
		}},
		{"../configs/accounting-plugin.ini", []IniSchemaOption{WithRestartDefault(true)}, map[string]ConfigField{
			"OMNI_ENDPOINT":                    {Label: "Omni endpoint", Type: ConfigString, RestartRequired: true},
			"ACCOUNTING_BASE_CURRENCY":         {Label: "Base currency", Type: ConfigString, Required: true, RestartRequired: true},
			"ACCOUNTING_FISCAL_START":          {Label: "Fiscal year start", Type: ConfigString, RestartRequired: true},
			"ACCOUNTING_APPROVAL_THRESHOLD":    {Label: "Approval threshold", Type: ConfigFloat, RestartRequired: true},
			"ACCOUNTING_AUTO_MATCH_CONFIDENCE": {Label: "Auto-match confidence", Type: ConfigFloat, RestartRequired: true},
		}},
		{"../configs/omni.ini", nil, map[string]ConfigField{
			"PORT":                    {Label: "Port", Type: ConfigInt},
			"DATABASE_URL":            {Label: "Database URL", Type: ConfigString},
			"OMNI_SCHEMA_DIR":         {Label: "Schema directory", Type: ConfigString},
			"MIGRATE_DATABASE_URL":    {Label: "Migration database URL", Type: ConfigString},
			"OMNI_PLUGINS_DIR":        {Label: "Plugin drop-in directory", Type: ConfigString},
			"OMNI_WEBAPP_DIR":         {Label: "Webapp directory", Type: ConfigString},
			"OMNI_APPS_DIR":           {Label: "Web apps directory", Type: ConfigString},
			"B2_BUCKET":               {Label: "B2 bucket", Type: ConfigString},
			"OAUTH_REDIRECT_BASE":     {Label: "OAuth redirect base", Type: ConfigString},
			"OAUTH_ALLOWED_REDIRECTS": {Label: "OAuth allowed redirects", Type: ConfigString},
			"TLS_CERT_FILE":           {Label: "TLS cert file", Type: ConfigString},
			"HTTPS_PORT":              {Label: "HTTPS port", Type: ConfigInt},
			"AUDIT_RETENTION_YEARS":   {Label: "Audit retention", Type: ConfigInt},
			"SCHEMA_ENDPOINTS":        {Label: "Schema endpoints", Type: ConfigString},
			"OMNI_BACKUP_MAX_AGE":     {Label: "Backup max age", Type: ConfigString},
			"STATE_FILE":              {Label: "Backup health state file", Type: ConfigString},
		}},
	} {
		fields, err := ParseIniSchema(tc.path, tc.opts...)
		if err != nil {
			t.Fatalf("ParseIniSchema(%s): %v", tc.path, err)
		}
		for name, want := range tc.fields {
			got := fieldByName(t, fields, name)
			if got.Type != want.Type || got.Format != want.Format ||
				got.Required != want.Required || got.RestartRequired != want.RestartRequired {
				t.Errorf("%s %s = %+v, want %+v", tc.path, name, got, want)
			}
			// Secrets are code-declared (labels/docs live on the
			// WithSecret in the plugin, not the ini); ini fields
			// always carry both.
			if got.Type == ConfigSecret {
				continue
			}
			if got.Label != want.Label {
				t.Errorf("%s %s label = %q, want %q", tc.path, name, got.Label, want.Label)
			}
			// Fields sharing one prose block with the sibling above
			// carry no hint of their own (the block reads for both).
			if sharedHint[tc.path+"/"+name] {
				continue
			}
			if got.Doc == "" {
				t.Errorf("%s %s carries no Doc (the ini comment must populate the hint)", tc.path, name)
			}
		}
	}
}

// sharedHint names fields whose hint is the prose block of the sibling
// above them (one comment block, two editors): they render label-only,
// which reads fine in order, so the Doc assertion stands down for them.
var sharedHint = map[string]bool{
	"../configs/search-plugin.ini/LLM_MODEL":                    true,
	"../configs/search-plugin.ini/LLM_INPUT_PRICE_PER_MILLION":  true,
	"../configs/search-plugin.ini/LLM_OUTPUT_PRICE_PER_MILLION": true,
}

// TestCheckPairs_WarnsNotFails: unknown keys, mistyped values, and
// smuggled secrets warn (sorted, stable); empties and strings pass; the
// caller always boots.
func TestCheckPairs_WarnsNotFails(t *testing.T) {
	fields := []ConfigField{
		{Name: "PORT", Type: ConfigInt},
		{Name: "RATIO", Type: ConfigFloat},
		{Name: "VERBOSE", Type: ConfigBool},
		{Name: "MODE", Type: ConfigEnum, Options: []string{"a", "b"}},
		{Name: "HOST", Type: ConfigString},
		{Name: "TOKEN", Type: ConfigSecret},
	}
	warns := CheckPairs(map[string]string{
		"TYPOPORT": "1",
		"PORT":     "abc",
		"RATIO":    "lots",
		"VERBOSE":  "maybe",
		"MODE":     "c",
		"TOKEN":    "smuggled",
		"EMPTY_OK": "",
	}, append(fields, ConfigField{Name: "EMPTY_OK", Type: ConfigString}))
	if len(warns) != 6 {
		t.Fatalf("warnings = %v, want 6 (unknown, int, float, bool, enum, secret)", warns)
	}
	for i := 1; i < len(warns); i++ {
		if warns[i-1] > warns[i] {
			t.Errorf("warnings unsorted: %v", warns)
		}
	}
	if out := CheckPairs(nil, fields); len(out) != 0 {
		t.Errorf("nil pairs warned: %v", out)
	}
	if out := CheckPairs(map[string]string{"PORT": "", "HOST": ""}, fields); len(out) != 0 {
		t.Errorf("empty values warned: %v", out)
	}
}

// TestParseIniSchema_SharedProseBlock: consecutive commented fields under
// one prose block all inherit it — each still carries its own directives,
// and no hint duplicates.
func TestParseIniSchema_SharedProseBlock(t *testing.T) {
	dir := t.TempDir()
	path := writeTempIni(t, dir, "demo-plugin.ini", `# Backup dial-out.
# label: Socket
; SOCK = /run/x.sock
# label: State
; STATE = /var/lib/x/state
`)
	fields, err := ParseIniSchema(path)
	if err != nil {
		t.Fatalf("ParseIniSchema: %v", err)
	}
	if len(fields) != 2 {
		t.Fatalf("fields = %v, want SOCK + STATE", fieldNames(fields))
	}
	for _, f := range fields {
		if !strings.Contains(f.Doc, "Backup dial-out.") {
			t.Errorf("%s.Doc = %q, want the shared prose", f.Name, f.Doc)
		}
	}
	if fields[0].Label != "Socket" || fields[1].Label != "State" {
		t.Errorf("labels = %q/%q, want per-field directives", fields[0].Label, fields[1].Label)
	}
}

// TestReadConfigMerged_Precedence pins the dev layering: earlier paths win
// per key, missing files are skipped, and the fallback still fills keys
// the overlay never saved.
func TestReadConfigMerged_Precedence(t *testing.T) {
	dir := t.TempDir()
	prod := writeTempIni(t, dir, "prod.ini", "A = prod\nB = prod\n")
	overlay := writeTempIni(t, dir, "overlay.ini", "B = dev\n")
	fallback := writeTempIni(t, dir, "fallback.ini", "B = base\nC = base\n")

	got := ReadConfigMerged(prod, overlay, fallback)
	if got["A"] != "prod" || got["B"] != "prod" || got["C"] != "base" {
		t.Errorf("prod installed reads prod first: %v", got)
	}
	got = ReadConfigMerged(overlay, fallback)
	if got["B"] != "dev" || got["C"] != "base" {
		t.Errorf("dev overlay wins, fallback fills: %v", got)
	}
	got = ReadConfigMerged(filepath.Join(dir, "absent.ini"), fallback)
	if got["C"] != "base" {
		t.Errorf("missing files skip: %v", got)
	}
}

// TestResolveIniFiles_Roles pins the four roles: prod installed means
// prod everywhere; dev means schema from the shipped base, reads merged
// overlay over dev file over base, and saves to the overlay — never the
// shared file. The dev file's blanks win over the base (code defaults
// rule); absent keys fall through to it.
func TestResolveIniFiles_Roles(t *testing.T) {
	dir := t.TempDir()
	prod := filepath.Join(dir, "prod.ini")
	overlay := filepath.Join(dir, "dev.local.ini")
	devfile := writeTempIni(t, dir, "base.dev.ini", "B =\n")
	base := writeTempIni(t, dir, "base.ini", "A = 1\nB = 2\n")

	// Prod installed: prod everywhere, nothing else consulted.
	if err := os.WriteFile(prod, []byte("A = prod\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := ResolveIniFiles(prod, []string{overlay}, []string{devfile}, []string{base})
	if f.Schema != prod || f.Write != prod {
		t.Errorf("prod roles = %+v, want prod for schema+write", f)
	}
	if len(f.Read) != 1 || f.Read[0] != prod {
		t.Errorf("prod reads prod alone: %v", f.Read)
	}

	// Dev: schema from base, overlay for saves, merged reads.
	if err := os.Remove(prod); err != nil {
		t.Fatal(err)
	}
	f = ResolveIniFiles(prod, []string{overlay}, []string{devfile}, []string{base})
	if f.Schema != base {
		t.Errorf("dev schema = %q, want the shipped base (never a partial overlay)", f.Schema)
	}
	if f.Write != overlay {
		t.Errorf("dev write = %q, want the overlay (never the shared file)", f.Write)
	}
	if len(f.Read) != 3 || f.Read[0] != overlay || f.Read[1] != devfile || f.Read[2] != base {
		t.Fatalf("dev reads overlay over dev file over base: %v", f.Read)
	}
	got := ReadConfigMerged(f.Read...)
	if got["A"] != "1" {
		t.Errorf("absent keys fall through to base: %v", got)
	}
	if got["B"] != "" {
		t.Errorf("dev-file blanks win over base (code default rules): %v", got)
	}
}

// TestParseIniSchema_CapitalisedProseStaysDoc: a comment line opening with
// a capitalised word ("Options: ...") is prose, never a directive —
// directives are lowercase-only.
func TestParseIniSchema_CapitalisedProseStaysDoc(t *testing.T) {
	dir := t.TempDir()
	path := writeTempIni(t, dir, "demo-plugin.ini", `# Content sources, comma-separated.
# Options: interval=<duration> (default 5m). An omitted id is derived.
SOURCES =
`)
	fields, err := ParseIniSchema(path)
	if err != nil {
		t.Fatalf("ParseIniSchema: %v", err)
	}
	if len(fields) != 1 {
		t.Fatalf("fields = %v, want SOURCES only", fieldNames(fields))
	}
	src := fields[0]
	if src.Type != ConfigString {
		t.Errorf("SOURCES.Type = %q, want string (the prose must not imply enum)", src.Type)
	}
	if src.Doc == "" || !strings.Contains(src.Doc, "Options:") {
		t.Errorf("SOURCES.Doc = %q, want the prose kept whole", src.Doc)
	}
}

// TestParseIniSchema_ActiveOverridesCommented: a commented example before
// the live line must not steal the field — the active line's own comment
// block (hints and directives) wins, and the example value never becomes
// the schema default.
func TestParseIniSchema_ActiveOverridesCommented(t *testing.T) {
	dir := t.TempDir()
	path := writeTempIni(t, dir, "demo-plugin.ini", `# The remote to clone.
#   e.g. REPO = git@example.com:org/repo.git
# label: Repository URL
# required: true
REPO =
`)
	fields, err := ParseIniSchema(path)
	if err != nil {
		t.Fatalf("ParseIniSchema: %v", err)
	}
	if len(fields) != 1 {
		t.Fatalf("fields = %v, want REPO once", fieldNames(fields))
	}
	repo := fields[0]
	if repo.Label != "Repository URL" || !repo.Required {
		t.Errorf("REPO = %+v, want the active line's label/required", repo)
	}
	if repo.Default != nil {
		t.Errorf("REPO.Default = %v, want nil (the commented example is not a default)", repo.Default)
	}
	if !strings.Contains(repo.Doc, "The remote to clone.") {
		t.Errorf("REPO.Doc = %q, want the active block's hint", repo.Doc)
	}
}

// TestParseIniSchema_ReplaceMergesExampleDoc: directives between a
// commented example and the live line must not orphan the prose above the
// example — the live field inherits the whole hint.
func TestParseIniSchema_ReplaceMergesExampleDoc(t *testing.T) {
	dir := t.TempDir()
	path := writeTempIni(t, dir, "demo-plugin.ini", `# Providers as JSON.
# PROVIDERS = [{"name":"g"}]
# label: Providers
PROVIDERS =
`)
	fields, err := ParseIniSchema(path)
	if err != nil {
		t.Fatalf("ParseIniSchema: %v", err)
	}
	if len(fields) != 1 {
		t.Fatalf("fields = %v, want PROVIDERS once", fieldNames(fields))
	}
	prov := fields[0]
	if prov.Label != "Providers" {
		t.Errorf("PROVIDERS.Label = %q, want the directive", prov.Label)
	}
	if !strings.Contains(prov.Doc, "Providers as JSON.") {
		t.Errorf("PROVIDERS.Doc = %q, want the example's hint inherited", prov.Doc)
	}
}

// TestParseIniSchema_SkippedKeysDropTheirComments: a smuggled ini key for
// a code secret (or a repeated key) takes no schema slot and its comment
// block must not leak onto the next field's hint.
func TestParseIniSchema_SkippedKeysDropTheirComments(t *testing.T) {
	dir := t.TempDir()
	path := writeTempIni(t, dir, "demo-plugin.ini", `# Database URL for the plugin's tables.
DB_URL = postgres:///x

# Concurrent workers.
WORKERS = 4
`)
	fields, err := ParseIniSchema(path, WithSecret(IniSecret{Name: "DB_URL"}))
	if err != nil {
		t.Fatalf("ParseIniSchema: %v", err)
	}
	if len(fields) != 2 {
		t.Fatalf("fields = %v, want WORKERS + DB_URL(secret)", fieldNames(fields))
	}
	workers := fieldByName(t, fields, "WORKERS")
	if strings.Contains(workers.Doc, "Database") {
		t.Errorf("WORKERS.Doc = %q, carries the skipped key's comment", workers.Doc)
	}
}

// TestParseIniSchema_BeforeAnchor splices a secret above its anchor so a
// leading secret keeps its form position.
func TestParseIniSchema_BeforeAnchor(t *testing.T) {
	dir := t.TempDir()
	path := writeTempIni(t, dir, "demo-plugin.ini", `# Vector directory.
VEC_DIR = data
`)
	fields, err := ParseIniSchema(path, WithSecret(IniSecret{Name: "DB_URL", Before: "VEC_DIR"}))
	if err != nil {
		t.Fatalf("ParseIniSchema: %v", err)
	}
	if len(fields) != 2 || fields[0].Name != "DB_URL" || fields[1].Name != "VEC_DIR" {
		t.Errorf("order = %v, want secret Before its anchor", fieldNames(fields))
	}
}
