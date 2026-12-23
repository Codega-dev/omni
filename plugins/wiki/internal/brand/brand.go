package brand

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Limits on a brand picture: at most 2 MiB and 4000 pixels a side.
const (
	maxPictureBytes = 2 << 20
	maxPictureSide  = 4000
)

// Brand is whose a printed document is: the values of brand.json and the
// pictures it names. Every field is optional, and the zero Brand leaves no
// trace. Cover and Accent are zero when unset.
type Brand struct {
	// Name is the short name of the organisation.
	Name string
	// LegalName is the full name in the legal line, e.g. "Harbour Ferry
	// Company Ltd".
	LegalName string
	// Website is printed as written.
	Website string
	// Logo is the picture at the head of the cover, or nil when unset.
	Logo image.Image
	// Mark is the small picture beside the title in the running header, or
	// nil when unset.
	Mark image.Image
	// Cover is the ground colour of the cover; its alpha is 0 when unset.
	Cover color.RGBA
	// Accent colours what the document adds to the text; its alpha is 0
	// when unset.
	Accent color.RGBA

	confidential map[string]string
	logoName     string
	markName     string
	logoBytes    []byte
	markBytes    []byte
}

// Load reads the brand in dir: brand.json and the PNG pictures it names.
// An empty dir means no brand and returns the zero Brand with no error. Every
// key of brand.json is optional, an empty brand.json is the zero Brand, and an
// unknown key is an error. A fault returns the zero Brand and an error naming
// the key that caused it (brand.json for a general file fault).
//
// **Ensures:** the returned Logo and Mark are PNG pictures of at most 2 MiB
// and 4000 pixels a side, read from within dir; Cover and Accent parse as
// #rrggbb or are zero.
func Load(dir string) (Brand, error) {
	if dir == "" {
		return Brand{}, nil
	}
	data, err := os.ReadFile(filepath.Join(dir, "brand.json"))
	if err != nil {
		return Brand{}, fmt.Errorf("brand.json: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return Brand{}, nil
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return Brand{}, fmt.Errorf("brand.json: %w", err)
	}
	if raw == nil {
		return Brand{}, nil
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		switch k {
		case "name", "legal_name", "website", "confidential", "logo", "mark", "colors":
		default:
			return Brand{}, fmt.Errorf("%s: unknown key", k)
		}
	}

	var b Brand
	for _, field := range []struct {
		key string
		dst *string
	}{
		{"name", &b.Name},
		{"legal_name", &b.LegalName},
		{"website", &b.Website},
		{"logo", &b.logoName},
		{"mark", &b.markName},
	} {
		if err := decodeString(raw, field.key, field.dst); err != nil {
			return Brand{}, err
		}
	}

	if v, ok := raw["confidential"]; ok && !isNull(v) {
		if err := json.Unmarshal(v, &b.confidential); err != nil {
			return Brand{}, fmt.Errorf("confidential: %w", err)
		}
	}
	if v, ok := raw["colors"]; ok && !isNull(v) {
		var colors map[string]json.RawMessage
		if err := json.Unmarshal(v, &colors); err != nil {
			return Brand{}, fmt.Errorf("colors: %w", err)
		}
		colorKeys := make([]string, 0, len(colors))
		for k := range colors {
			colorKeys = append(colorKeys, k)
		}
		sort.Strings(colorKeys)
		for _, k := range colorKeys {
			if k != "cover" && k != "accent" {
				return Brand{}, fmt.Errorf("colors.%s: unknown key", k)
			}
		}
		if err := decodeColor(colors, "cover", &b.Cover); err != nil {
			return Brand{}, err
		}
		if err := decodeColor(colors, "accent", &b.Accent); err != nil {
			return Brand{}, err
		}
	}

	if b.logoName != "" {
		img, rawBytes, err := loadPicture(dir, "logo", b.logoName)
		if err != nil {
			return Brand{}, err
		}
		b.Logo, b.logoBytes = img, rawBytes
	}
	if b.markName != "" {
		img, rawBytes, err := loadPicture(dir, "mark", b.markName)
		if err != nil {
			return Brand{}, err
		}
		b.Mark, b.markBytes = img, rawBytes
	}
	return b, nil
}

// Confidential returns the confidentiality notice for lang: the text of that
// language when present, else the English text ("en"), else "".
func (b Brand) Confidential(lang string) string {
	if s := b.confidential[lang]; s != "" {
		return s
	}
	return b.confidential["en"]
}

// Hash is a SHA-256 digest, hex-encoded, over the file's fields and the
// pictures' bytes, for cache keys. The same inputs always give the same
// digest; changing a field or a picture's bytes changes it.
func (b Brand) Hash() string {
	h := sha256.New()
	writeString := func(s string) {
		fmt.Fprintf(h, "%d:", len(s))
		io.WriteString(h, s)
	}
	writeBytes := func(p []byte) {
		fmt.Fprintf(h, "%d:", len(p))
		h.Write(p)
	}

	writeString(b.Name)
	writeString(b.LegalName)
	writeString(b.Website)

	langs := make([]string, 0, len(b.confidential))
	for lang := range b.confidential {
		langs = append(langs, lang)
	}
	sort.Strings(langs)
	writeString(strconv.Itoa(len(langs)))
	for _, lang := range langs {
		writeString(lang)
		writeString(b.confidential[lang])
	}

	writeString(b.logoName)
	writeString(b.markName)
	h.Write([]byte{b.Cover.R, b.Cover.G, b.Cover.B, b.Cover.A})
	h.Write([]byte{b.Accent.R, b.Accent.G, b.Accent.B, b.Accent.A})
	writeBytes(b.logoBytes)
	writeBytes(b.markBytes)
	return hex.EncodeToString(h.Sum(nil))
}

func decodeString(raw map[string]json.RawMessage, key string, dst *string) error {
	v, ok := raw[key]
	if !ok || isNull(v) {
		return nil
	}
	if err := json.Unmarshal(v, dst); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return nil
}

func decodeColor(colors map[string]json.RawMessage, key string, dst *color.RGBA) error {
	v, ok := colors[key]
	if !ok || isNull(v) {
		return nil
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return fmt.Errorf("colors.%s: %w", key, err)
	}
	c, err := parseColor(s)
	if err != nil {
		return fmt.Errorf("colors.%s: %w", key, err)
	}
	*dst = c
	return nil
}

func parseColor(s string) (color.RGBA, error) {
	if s == "" {
		return color.RGBA{}, nil
	}
	if len(s) != 7 || s[0] != '#' {
		return color.RGBA{}, fmt.Errorf("%q is not a #rrggbb colour", s)
	}
	v, err := strconv.ParseUint(s[1:], 16, 32)
	if err != nil {
		return color.RGBA{}, fmt.Errorf("%q is not a #rrggbb colour", s)
	}
	return color.RGBA{
		R: uint8(v >> 16),
		G: uint8(v >> 8),
		B: uint8(v),
		A: 0xff,
	}, nil
}

func isNull(v json.RawMessage) bool {
	return string(bytes.TrimSpace(v)) == "null"
}

func loadPicture(dir, key, name string) (image.Image, []byte, error) {
	full, err := picturePath(dir, key, name)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.Open(full)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", key, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxPictureBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", key, err)
	}
	if len(data) > maxPictureBytes {
		return nil, nil, fmt.Errorf("%s: picture is larger than %d bytes", key, maxPictureBytes)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: not a PNG picture: %w", key, err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxPictureSide || cfg.Height > maxPictureSide {
		return nil, nil, fmt.Errorf("%s: picture is %dx%d; at most %d pixels a side", key, cfg.Width, cfg.Height, maxPictureSide)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: not a PNG picture: %w", key, err)
	}
	return img, data, nil
}

func picturePath(dir, key, name string) (string, error) {
	leaves := fmt.Errorf("%s: %q leaves the brand folder", key, name)
	if filepath.IsAbs(name) {
		return "", leaves
	}
	for _, part := range strings.Split(filepath.ToSlash(name), "/") {
		if part == ".." {
			return "", leaves
		}
	}
	full := filepath.Join(dir, name)
	rel, err := filepath.Rel(dir, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", leaves
	}
	return full, nil
}
