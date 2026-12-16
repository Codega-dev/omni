package engine

import (
	"fmt"
	"sort"
	"strings"

	"example.com/omni/gen/ir"
)

// BoundSafeResources returns the lowercased names of the tables in s that
// are bound-safe: @scoped and not @personal.
func BoundSafeResources(s ir.Schema) []string {
	var out []string
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		if t.Directives.Scoped && t.Directives.Personal == "" {
			out = append(out, strings.ToLower(name))
		}
	}
	sort.Strings(out)
	return out
}

// boundNotAvailableError is returned when a bound caller selects a root field
// that is not available to an app. It carries the NOT_AVAILABLE_TO_APP code.
type boundNotAvailableError struct{ field string }

func (e boundNotAvailableError) Error() string {
	if e.field == "" {
		return "field is not available to an app"
	}
	return fmt.Sprintf("field %q is not available to an app", e.field)
}

func (e boundNotAvailableError) Extensions() map[string]any {
	return map[string]any{"code": "NOT_AVAILABLE_TO_APP"}
}

// boundSafeRootFields returns the set of GraphQL root field names generated
// for the bound-safe tables of s.
func boundSafeRootFields(s ir.Schema) map[string]bool {
	out := map[string]bool{}
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		if !t.Directives.Scoped || t.Directives.Personal != "" {
			continue
		}
		base := lowerFirst(name)
		out[base] = true
		out[base+"ByID"] = true
		out[base+"Aggregate"] = true
		out[base+"GroupedBy"] = true
		if len(DwellableColumns(t)) > 0 {
			out[base+"Dwell"] = true
			out[base+"Flows"] = true
		}
		if t.Series != nil {
			out[base+"Series"] = true
		}
		if t.File != nil {
			out[base+"DownloadURL"] = true
			out["requestUpload"+name] = true
			out["requestUpdate"+name] = true
			out["confirmUpload"+name] = true
			out["delete"+name] = true
		} else {
			out["create"+name] = true
			out["create"+name+"Bulk"] = true
			out["update"+name] = true
			out["delete"+name] = true
		}
		out[base+"Events"] = true
	}
	return out
}
