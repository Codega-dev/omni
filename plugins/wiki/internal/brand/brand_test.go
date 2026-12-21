package brand

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeBrandJSON(t *testing.T, dir, text string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "brand.json"), []byte(text))
}

func writePNG(t *testing.T, path string, w, h int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, buf.Bytes())
}

func TestLoadBrand(t *testing.T) {
	wantEmpty := func(t *testing.T, b Brand, _ string) {
		t.Helper()
		if !reflect.DeepEqual(b, Brand{}) {
			t.Errorf("Brand = %+v, want the zero Brand", b)
		}
	}

	tests := []struct {
		name  string
		setup func(t *testing.T) string
		fault []string // substrings the error must name; empty means success
		check func(t *testing.T, b Brand, dir string)
	}{
		{
			name:  "no folder",
			setup: func(t *testing.T) string { return "" },
			check: wantEmpty,
		},
		{
			name: "missing folder",
			setup: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "absent")
			},
			fault: []string{"brand.json"},
		},
		{
			name: "an empty file",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writeBrandJSON(t, dir, "")
				return dir
			},
			check: wantEmpty,
		},
		{
			name: "an empty brand object",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writeBrandJSON(t, dir, "{}")
				return dir
			},
			check: wantEmpty,
		},
		{
			name: "a full brand",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writePNG(t, filepath.Join(dir, "logo.png"), 4, 3)
				writePNG(t, filepath.Join(dir, "mark.png"), 5, 2)
				writeBrandJSON(t, dir, `{
					"name": "Harbour Ferry",
					"legal_name": "Harbour Ferry Company Ltd",
					"website": "https://harbour-ferry.example",
					"confidential": {
						"en": "Internal - Harbour Ferry only",
						"de": "Intern - nur fuer den Faehrdienst"
					},
					"logo": "logo.png",
					"mark": "mark.png",
					"colors": {"cover": "#0b3d5c", "accent": "#e08a1e"}
				}`)
				return dir
			},
			check: func(t *testing.T, b Brand, dir string) {
				t.Helper()
				if b.Name != "Harbour Ferry" {
					t.Errorf("Name = %q", b.Name)
				}
				if b.LegalName != "Harbour Ferry Company Ltd" {
					t.Errorf("LegalName = %q", b.LegalName)
				}
				if b.Website != "https://harbour-ferry.example" {
					t.Errorf("Website = %q", b.Website)
				}
				if b.Logo == nil || b.Logo.Bounds().Dx() != 4 || b.Logo.Bounds().Dy() != 3 {
					t.Errorf("Logo = %v, want a 4x3 picture", b.Logo)
				}
				if b.Mark == nil || b.Mark.Bounds().Dx() != 5 || b.Mark.Bounds().Dy() != 2 {
					t.Errorf("Mark = %v, want a 5x2 picture", b.Mark)
				}
				if want := (color.RGBA{R: 0x0b, G: 0x3d, B: 0x5c, A: 0xff}); b.Cover != want {
					t.Errorf("Cover = %#v, want %#v", b.Cover, want)
				}
				if want := (color.RGBA{R: 0xe0, G: 0x8a, B: 0x1e, A: 0xff}); b.Accent != want {
					t.Errorf("Accent = %#v, want %#v", b.Accent, want)
				}
				if got := b.Confidential("de"); got != "Intern - nur fuer den Faehrdienst" {
					t.Errorf("Confidential(de) = %q", got)
				}
				if got := b.Confidential("fr"); got != "Internal - Harbour Ferry only" {
					t.Errorf("Confidential(fr) = %q, want the English fallback", got)
				}
				if h := b.Hash(); len(h) != 64 {
					t.Errorf("Hash() = %q, want 64 hex digits", h)
				}
			},
		},
		{
			name: "half a brand",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writeBrandJSON(t, dir, `{
					"name": "Harbour Ferry",
					"website": "https://harbour-ferry.example"
				}`)
				return dir
			},
			check: func(t *testing.T, b Brand, _ string) {
				t.Helper()
				if b.Name != "Harbour Ferry" || b.Website != "https://harbour-ferry.example" {
					t.Errorf("Name/Website = %q/%q", b.Name, b.Website)
				}
				if b.LegalName != "" || b.Logo != nil || b.Mark != nil {
					t.Errorf("unset picture/legal name loaded: %+v", b)
				}
				if b.Cover != (color.RGBA{}) || b.Accent != (color.RGBA{}) {
					t.Errorf("unset colours loaded: cover=%#v accent=%#v", b.Cover, b.Accent)
				}
				if b.Confidential("en") != "" {
					t.Errorf("Confidential(en) = %q, want empty", b.Confidential("en"))
				}
			},
		},
		{
			name: "bad JSON",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writeBrandJSON(t, dir, `{"name": `)
				return dir
			},
			fault: []string{"brand.json"},
		},
		{
			name: "an unknown key",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writeBrandJSON(t, dir, `{"name": "Harbour Ferry", "colours": {"cover": "#000000"}}`)
				return dir
			},
			fault: []string{"colours"},
		},
		{
			name: "an unknown colour key",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writeBrandJSON(t, dir, `{"colors": {"ground": "#000000"}}`)
				return dir
			},
			fault: []string{"colors.ground"},
		},
		{
			name: "a picture that is not PNG",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writeFile(t, filepath.Join(dir, "logo.png"), []byte("GIF89a, not a PNG"))
				writeBrandJSON(t, dir, `{"logo": "logo.png"}`)
				return dir
			},
			fault: []string{"logo", "PNG"},
		},
		{
			name: "a picture that is too big in bytes",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writeFile(t, filepath.Join(dir, "logo.png"), bytes.Repeat([]byte{0}, maxPictureBytes+1))
				writeBrandJSON(t, dir, `{"logo": "logo.png"}`)
				return dir
			},
			fault: []string{"logo", "larger than"},
		},
		{
			name: "a picture that is too wide",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writePNG(t, filepath.Join(dir, "mark.png"), maxPictureSide+1, 1)
				writeBrandJSON(t, dir, `{"mark": "mark.png"}`)
				return dir
			},
			fault: []string{"mark", "pixels a side"},
		},
		{
			name: "a name with ..",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writePNG(t, filepath.Join(filepath.Dir(dir), "mark.png"), 2, 2)
				writeBrandJSON(t, dir, `{"mark": "../mark.png"}`)
				return dir
			},
			fault: []string{"mark", "leaves the brand folder"},
		},
		{
			name: "a bad colour",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writeBrandJSON(t, dir, `{"colors": {"cover": "#12345"}}`)
				return dir
			},
			fault: []string{"colors.cover", "#rrggbb"},
		},
		{
			name: "the language fallback",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writeBrandJSON(t, dir, `{
					"confidential": {
						"en": "Internal - Harbour Ferry only",
						"de": "Intern - nur fuer den Faehrdienst"
					}
				}`)
				return dir
			},
			check: func(t *testing.T, b Brand, _ string) {
				t.Helper()
				if got := b.Confidential("de"); got != "Intern - nur fuer den Faehrdienst" {
					t.Errorf("Confidential(de) = %q", got)
				}
				if got := b.Confidential("en"); got != "Internal - Harbour Ferry only" {
					t.Errorf("Confidential(en) = %q", got)
				}
				if got := b.Confidential("fr"); got != "Internal - Harbour Ferry only" {
					t.Errorf("Confidential(fr) = %q, want the English fallback", got)
				}
			},
		},
		{
			name: "the language fallback without English",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				writeBrandJSON(t, dir, `{"confidential": {"de": "Intern"}}`)
				return dir
			},
			check: func(t *testing.T, b Brand, _ string) {
				t.Helper()
				if got := b.Confidential("de"); got != "Intern" {
					t.Errorf("Confidential(de) = %q", got)
				}
				if got := b.Confidential("fr"); got != "" {
					t.Errorf("Confidential(fr) = %q, want empty", got)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.setup(t)
			b, err := Load(dir)
			if len(tc.fault) > 0 {
				if err == nil {
					t.Fatalf("Load(%q) succeeded; want a fault naming %v", dir, tc.fault)
				}
				for _, want := range tc.fault {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("Load error = %q, want it to name %q", err, want)
					}
				}
				if !reflect.DeepEqual(b, Brand{}) {
					t.Errorf("Load on fault returned %+v, want the zero Brand", b)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load(%q): %v", dir, err)
			}
			if tc.check != nil {
				tc.check(t, b, dir)
			}
		})
	}
}

func TestBrandHash(t *testing.T) {
	dir := t.TempDir()
	writePNG(t, filepath.Join(dir, "logo.png"), 2, 2)
	writeBrandJSON(t, dir, `{"name": "Harbour Ferry", "logo": "logo.png"}`)

	first, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if first.Hash() != second.Hash() {
		t.Errorf("same folder gave different hashes: %s vs %s", first.Hash(), second.Hash())
	}

	writePNG(t, filepath.Join(dir, "logo.png"), 3, 3)
	changed, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if changed.Hash() == first.Hash() {
		t.Errorf("Hash() did not change when the picture bytes changed: %s", first.Hash())
	}
}
