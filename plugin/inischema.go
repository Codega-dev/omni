package plugin

import (
	"example.com/omni/inischema"
)

// Ini-driven schemas live in example.com/omni/inischema now that the
// library serves non-plugin consumers too (server settings validation).
// Everything below re-exports it so existing plugins keep compiling
// unchanged; new consumers import inischema directly.

type (
	// IniSecret declares one env-only schema field.
	IniSecret = inischema.IniSecret
	// IniSchemaOption tunes ParseIniSchema.
	IniSchemaOption = inischema.IniSchemaOption
	// IniFiles resolves a plugin's ini layout onto its roles.
	IniFiles = inischema.IniFiles
)

// WithSecret declares one env-only field.
func WithSecret(s IniSecret) IniSchemaOption { return inischema.WithSecret(s) }

// WithRestartDefault sets RestartRequired for fields carrying no restart:
// directive.
func WithRestartDefault(restart bool) IniSchemaOption {
	return inischema.WithRestartDefault(restart)
}

// WithFieldLabel overrides one field's label.
func WithFieldLabel(name, label string) IniSchemaOption {
	return inischema.WithFieldLabel(name, label)
}

// WithFieldType overrides one field's type.
func WithFieldType(name, typ string) IniSchemaOption {
	return inischema.WithFieldType(name, typ)
}

// WithFieldOptions overrides one field's enum options (implies enum).
func WithFieldOptions(name string, options ...string) IniSchemaOption {
	return inischema.WithFieldOptions(name, options...)
}

// WithFieldRequired overrides one field's required flag.
func WithFieldRequired(name string, required bool) IniSchemaOption {
	return inischema.WithFieldRequired(name, required)
}

// WithFieldRestart overrides one field's restart flag.
func WithFieldRestart(name string, restart bool) IniSchemaOption {
	return inischema.WithFieldRestart(name, restart)
}

// WithFieldDefault overrides one field's schema default.
func WithFieldDefault(name string, v any) IniSchemaOption {
	return inischema.WithFieldDefault(name, v)
}

// WithFieldFormat overrides one field's presentation format.
func WithFieldFormat(name, format string) IniSchemaOption {
	return inischema.WithFieldFormat(name, format)
}

// ParseIniSchema derives a config schema from a shipped ini file.
func ParseIniSchema(path string, opts ...IniSchemaOption) ([]ConfigField, error) {
	return inischema.ParseIniSchema(path, opts...)
}

// ResolveIniFiles maps one plugin's ini layout onto its roles.
func ResolveIniFiles(prod string, overlays, devfiles, bases []string) IniFiles {
	return inischema.ResolveIniFiles(prod, overlays, devfiles, bases)
}

// FirstExisting returns the first path that exists, or "" when none does.
func FirstExisting(paths ...string) string { return inischema.FirstExisting(paths...) }

// RepoConfigBase returns the repoDir-anchored candidate for a shipped
// plugin ini file. Multi-project stacks need it; see inischema for details.
func RepoConfigBase(repoDir, file string) []string { return inischema.RepoConfigBase(repoDir, file) }

// RepoDirFromArgs reads the dev supervisor's --repo-dir flag from a plugin's
// arguments ("" when absent); pass os.Args[1:] and hand the result to
// RepoConfigBase.
func RepoDirFromArgs(args []string) string { return inischema.RepoDirFromArgs(args) }

// ProjectFromArgs reads the dev supervisor's --project flag from a plugin's
// arguments ("" when absent); pass os.Args[1:] and hand the result to
// ProjectDatabaseURL.
func ProjectFromArgs(args []string) string { return inischema.ProjectFromArgs(args) }

// ProjectSlug reduces a project name to the Postgres-safe slug every
// per-project database name derives from.
func ProjectSlug(base string) (string, error) { return inischema.ProjectSlug(base) }

// ProjectDatabaseURL shapes a database-owning plugin's DEFAULT URL per
// project (omni_<project>_<plugin>) so `omni dev --all` servers never share
// tables. **invariant:** an explicitly configured URL always wins; apply
// this only as the fallback for an unset key.
func ProjectDatabaseURL(defaultURL, project, plugin string) string {
	return inischema.ProjectDatabaseURL(defaultURL, project, plugin)
}

// ReadConfigMerged reads every existing file in paths, merging pairs with
// earlier paths winning per key.
func ReadConfigMerged(paths ...string) map[string]string {
	return inischema.ReadConfigMerged(paths...)
}

// ReadConfigFile reads key=value pairs from path WITHOUT touching the
// process environment. Prefer this for non-secret configuration.
func ReadConfigFile(path string) (map[string]string, bool) {
	return inischema.ReadConfigFile(path)
}

// ReadConfigFirst returns the merged pairs from the first file in paths
// that exists, or nil, false when none exists.
func ReadConfigFirst(paths ...string) (map[string]string, bool) {
	return inischema.ReadConfigFirst(paths...)
}
