package validate

import (
	"context"
	"slices"
	"strings"
)

// FileKind is a kind of file besides pages that the engine checks, such as a list of
// pages: what is wrong in it may depend on any file of the tree.
type FileKind struct {
	// Ext is what the names of its files end in, such as ".manifest".
	Ext string
	// Parse reads a file once, whatever trees it is in. The result is shared.
	Parse func(src []byte) any
	// Check answers the findings in files, the view's files of this kind by path, as
	// Parse gave them. It is asked once for a view.
	Check func(v *View, files map[string]any) map[string][]Finding
}

// WithFiles has files of these kinds checked with the pages.
func WithFiles(kinds ...FileKind) Option {
	return func(e *Engine) { e.kinds = append(e.kinds, kinds...) }
}

// other is a parsed file that is no page.
type other struct{ data any }

func (k FileKind) read(src []byte) other { return other{k.Parse(src)} }

func kindOf(kinds []FileKind, file string) (FileKind, bool) {
	i := slices.IndexFunc(kinds, func(k FileKind) bool { return strings.HasSuffix(file, k.Ext) })
	if i < 0 {
		return FileKind{}, false
	}
	return kinds[i], true
}

// readOther puts f in s.others when it is of a kind that is checked.
func (e *Engine) readOther(ctx context.Context, s *Snapshot, f File) error {
	k, ok := kindOf(e.kinds, f.Path)
	if !ok {
		return nil
	}
	key := k.Ext + "\x00" + f.Version
	e.mu.Lock()
	o, ok := e.read[key]
	e.mu.Unlock()
	if !ok {
		raw, err := e.src.Blob(ctx, f.Version)
		if err != nil {
			return err
		}
		o = k.read(raw)
		e.mu.Lock()
		if len(e.read) >= maxParsed {
			clear(e.read)
		}
		e.read[key] = o
		e.mu.Unlock()
	}
	if s.others == nil {
		s.others = map[string]other{}
	}
	s.others[f.Path] = o
	return nil
}

// otherFindings is what the kinds' checks find in the view, by file.
func (v *View) otherFindings() map[string][]Finding {
	v.checked.Do(func() {
		v.checks = map[string][]Finding{}
		for _, k := range v.snap.kinds {
			files := map[string]any{}
			for p, o := range v.snap.others {
				if strings.HasSuffix(p, k.Ext) && !v.removed[p] {
					files[p] = o.data
				}
			}
			for p, o := range v.others {
				if strings.HasSuffix(p, k.Ext) {
					files[p] = o.data
				}
			}
			if len(files) == 0 {
				continue
			}
			for p, fs := range k.Check(v, files) {
				v.checks[p] = fs
			}
		}
	})
	return v.checks
}

// Languages is how the wiki keeps its languages.
func (v *View) Languages() Languages { return v.snap.langs }

// Files lists every file of the view, in no order.
func (v *View) Files() []string {
	out := make([]string, 0, len(v.snap.files)+len(v.overlay))
	for p := range v.snap.files {
		if _, over := v.overlay[p]; !over && !v.removed[p] {
			out = append(out, p)
		}
	}
	for p := range v.overlay {
		out = append(out, p)
	}
	return out
}
