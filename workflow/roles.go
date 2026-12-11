package workflow

import (
	"fmt"
	"strings"
)

// Reserved role-list entries. They read the caller's account kind
// instead of a GroupRoles membership.
const (
	RoleKindHuman  = "kind:human"
	RoleKindPlugin = "kind:plugin"
)

const roleKindPrefix = "kind:"

const rolePluginPrefix = "plugin:"

// ValidateRoles checks a transition's role list: every entry is a
// non-empty string with no surrounding space, an entry beginning "kind:"
// is one of the two reserved entries, and no entry repeats. Whether a
// named role exists is deliberately not checked: roles are created per
// group, often after the workflow is seeded.
func ValidateRoles(roles []string) error {
	seen := make(map[string]bool, len(roles))
	for i, r := range roles {
		if r == "" {
			return fmt.Errorf("roles[%d] is empty", i)
		}
		if strings.TrimSpace(r) != r {
			return fmt.Errorf("roles[%d] %q has surrounding space", i, r)
		}
		if strings.HasPrefix(r, roleKindPrefix) && r != RoleKindHuman && r != RoleKindPlugin {
			return fmt.Errorf("roles[%d] %q is not a reserved kind entry (%s, %s)", i, r, RoleKindHuman, RoleKindPlugin)
		}
		if seen[r] {
			return fmt.Errorf("roles[%d] %q appears twice", i, r)
		}
		seen[r] = true
	}
	return nil
}

// Admits reports whether a caller of the given account kind ("human",
// "plugin" or "service") holding the named roles may cross an edge with this
// list. An empty list admits everyone; otherwise the caller needs
// kind:<callerKind> or any entry present in held. There is no kind:service
// entry (ValidateRoles refuses it), so a service caller is admitted only by a
// named role it holds.
func Admits(roles []string, callerKind string, held []string) bool {
	if len(roles) == 0 {
		return true
	}
	have := make(map[string]bool, len(held))
	for _, h := range held {
		have[h] = true
	}
	for _, r := range roles {
		if r == roleKindPrefix+callerKind || have[r] {
			return true
		}
	}
	return false
}

// MayAdmitHuman is for a client that does not know which roles the person
// holds: true when the list is empty, contains kind:human, or names any
// role that is neither a kind: entry nor a plugin: entry. A plugin's own
// role (plugin:<name>) never counts as one a person might hold, so a
// client does not offer plugin-only edges to people.
func MayAdmitHuman(roles []string) bool {
	if len(roles) == 0 {
		return true
	}
	for _, r := range roles {
		if r == RoleKindHuman || (!strings.HasPrefix(r, roleKindPrefix) && !strings.HasPrefix(r, rolePluginPrefix)) {
			return true
		}
	}
	return false
}
