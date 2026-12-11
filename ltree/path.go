package ltree

import (
	"fmt"
	"strings"
)

// Label converts an identifier — typically a UUID — into a single ltree
// label: hyphens become underscores, because an ltree label is limited to
// letters, digits, and underscores.
func Label(id string) string {
	return strings.ReplaceAll(id, "-", "_")
}

// Child returns the ltree path of a node whose parent has path parent and
// whose own identifier is id. A node with no parent (parent == "") gets a
// single-label path. It returns an error if parent is not a valid path, or if
// id does not yield a valid label.
func Child(parent, id string) (string, error) {
	label := Label(id)
	if !validLabel(label) {
		return "", fmt.Errorf("ltree: %q does not yield a valid label", id)
	}
	if parent == "" {
		return label, nil
	}
	if !Valid(parent) {
		return "", fmt.Errorf("ltree: parent path %q is invalid", parent)
	}
	return parent + "." + label, nil
}

// Valid reports whether path is a well-formed ltree path: dot-separated
// labels, each a non-empty run of letters, digits, and underscores. The empty
// path — a root carrying no labels — is valid.
func Valid(path string) bool {
	if path == "" {
		return true
	}
	for _, label := range strings.Split(path, ".") {
		if !validLabel(label) {
			return false
		}
	}
	return true
}

// validLabel reports whether s is a single, non-empty ltree label.
func validLabel(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}
