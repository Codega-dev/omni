package source

import (
	"fmt"
	"path"
	"strings"
	"time"
)

// ParseConfig reads the SEARCH_SOURCES setting into specs with OriginConfig.
//
// One entry per source, comma-separated:
//
//	[<id>=]<driver>:<location>[;<key>=<value>…]
//
//	folder:/srv/checkouts/glimmer
//	git:docs/kb;worktree=main
//	code-kb=git:docs/kb;interval=30m
//	table:acme_Notes
//
// The location means location.path for the folder driver and location.subpath
// for the git driver, and location.table for the table driver; extra keys land in Location, except "interval" which is
// parsed as a Go duration. An omitted id is derived as "code-<last path
// segment>".
//
// Include, exclude, and types are deliberately NOT expressible here. The
// defaults are the point of having them in one place, and a source that needs
// to override them is unusual enough to be worth declaring through
// search.source.add rather than growing a nested list grammar inside an
// ini value.
func ParseConfig(raw string) ([]Spec, error) {
	var out []Spec
	seen := map[string]bool{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		spec, err := parseEntry(entry)
		if err != nil {
			return nil, err
		}
		if seen[spec.ID] {
			return nil, fmt.Errorf("SEARCH_SOURCES: duplicate source id %q", spec.ID)
		}
		seen[spec.ID] = true
		out = append(out, spec)
	}
	return out, nil
}

func parseEntry(entry string) (Spec, error) {
	fields := strings.Split(entry, ";")
	head := strings.TrimSpace(fields[0])

	// Optional "<id>=" prefix. Split on the FIRST "=", but only when it comes
	// before the driver's ":" — otherwise "git:docs/kb" with no id but a
	// location containing "=" would be misread as an id assignment.
	id := ""
	if eq := strings.Index(head, "="); eq >= 0 {
		if colon := strings.Index(head, ":"); colon < 0 || eq < colon {
			id = strings.TrimSpace(head[:eq])
			head = strings.TrimSpace(head[eq+1:])
		}
	}

	colon := strings.Index(head, ":")
	if colon < 0 {
		return Spec{}, fmt.Errorf("SEARCH_SOURCES: %q is missing a driver prefix (folder:, git: or table:)", entry)
	}
	driver := strings.TrimSpace(head[:colon])
	location := strings.TrimSpace(head[colon+1:])

	spec := Spec{
		ID:       id,
		Driver:   driver,
		Location: map[string]string{},
		Origin:   OriginConfig,
	}
	switch driver {
	case DriverFolder:
		if location == "" {
			return Spec{}, fmt.Errorf("SEARCH_SOURCES: %q needs a path", entry)
		}
		spec.Location["path"] = location
	case DriverGit:
		if location != "" {
			spec.Location["subpath"] = location
		}
	case DriverTable:
		if location == "" {
			return Spec{}, fmt.Errorf("SEARCH_SOURCES: %q needs a table name (table:<TableName>)", entry)
		}
		spec.Location["table"] = location
	default:
		return Spec{}, fmt.Errorf("SEARCH_SOURCES: %q has unknown driver %q", entry, driver)
	}

	for _, opt := range fields[1:] {
		opt = strings.TrimSpace(opt)
		if opt == "" {
			continue
		}
		k, v, ok := strings.Cut(opt, "=")
		if !ok {
			return Spec{}, fmt.Errorf("SEARCH_SOURCES: option %q in %q is not key=value", opt, entry)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "interval" {
			d, err := time.ParseDuration(v)
			if err != nil {
				return Spec{}, fmt.Errorf("SEARCH_SOURCES: interval %q in %q: %w", v, entry, err)
			}
			spec.Interval = d
			continue
		}
		spec.Location[k] = v
	}

	if spec.ID == "" {
		spec.ID = deriveID(spec)
	}
	if err := spec.Validate(); err != nil {
		return Spec{}, err
	}
	return spec.WithDefaults(), nil
}

// deriveID names a source after the last segment of what it points at:
// folder:/srv/src/glimmer → code-glimmer, git:docs/kb → code-kb, and a bare
// git: (the whole repository) → code-git.
func deriveID(s Spec) string {
	base := ""
	switch s.Driver {
	case DriverFolder:
		base = path.Base(strings.ReplaceAll(strings.TrimRight(s.Location["path"], `/\`), `\`, "/"))
	case DriverTable:
		base = s.Location["table"]
	case DriverGit:
		if sub := strings.Trim(s.Location["subpath"], "/"); sub != "" {
			base = path.Base(sub)
		} else {
			base = "git"
		}
	}
	if base == "" || base == "." || base == "/" {
		base = s.Driver
	}
	return "code-" + base
}
