package sign

import (
	"context"
	"fmt"
	"sort"

	"example.com/omni-plugin-wiki/internal/validate"
)

// memSource is an in-memory validate.Source: blob ids are the paths.
type memSource map[string]string

func (m memSource) Head(context.Context, string) (string, error) { return "head", nil }

func (m memSource) Listing(context.Context, string) (validate.Listing, error) {
	l := validate.Listing{Head: "head"}
	for p := range m {
		l.Files = append(l.Files, validate.File{Path: p, Version: p})
	}
	sort.Slice(l.Files, func(i, j int) bool { return l.Files[i].Path < l.Files[j].Path })
	return l, nil
}

func (m memSource) Blob(_ context.Context, version string) ([]byte, error) {
	s, ok := m[version]
	if !ok {
		return nil, fmt.Errorf("no blob %s", version)
	}
	return []byte(s), nil
}
