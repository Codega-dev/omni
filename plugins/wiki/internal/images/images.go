// Package images defines the rules for wiki page image references, upload
// paths, names and content, matching the riki wiki's conventions.
//
// **invariant:** every accepted image path is a clean path relative to the
// content source root; no reference may escape above it (ErrOutside).
package images

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/image/bmp"
	"golang.org/x/image/webp"
)

// Size and dimension limits imposed by the riki wiki.
const (
	MaxBytes  = 25 << 20
	MaxSide   = 12000
	MaxPixels = 100_000_000
)

// Sentinel errors returned (wrapped) by ResolveRef, ResolveUploadRef and Check.
var (
	ErrNotLocal   = errors.New("images: reference is not a local path")
	ErrOutside    = errors.New("images: reference escapes the content root")
	ErrNotImage   = errors.New("images: extension is not an image type")
	ErrUploadRef  = errors.New("images: upload reference must be images/<name>")
	ErrEmpty      = errors.New("images: image is empty")
	ErrTooLarge   = errors.New("images: image exceeds the size limit")
	ErrBadImage   = errors.New("images: content does not match an image")
	ErrDimensions = errors.New("images: image dimensions exceed the limit")
	ErrUploadType = errors.New("images: only PNG, JPEG, GIF, WebP and BMP images can be uploaded, each under its own type")
)

// uploadTypes are the images an upload link is made for: by extension, the
// media type the uploader must declare. They are the ones garnish draws.
//
// SVG is left out on purpose. It is a document, not a picture: it can hold
// script, and a link to one that is opened rather than shown runs it on the
// storage's origin, as whoever saved it wrote it. Telling a harmless one apart
// takes a sanitiser, and garnish does not draw SVG in a page at all.
var uploadTypes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".bmp":  "image/bmp",
}

// CheckDeclared checks what somebody says of an image before an upload link is
// made: a plain file name with an extension of uploadTypes, that extension's
// media type, and a size of 1 to MaxBytes.
func CheckDeclared(name, mime string, size int64) error {
	if _, err := ResolveUploadRef("page.md", "images/"+name); err != nil {
		return err
	}
	if want := uploadTypes[strings.ToLower(path.Ext(name))]; want == "" || mime != want {
		return ErrUploadType
	}
	if size <= 0 {
		return ErrEmpty
	}
	if size > MaxBytes {
		return fmt.Errorf("%w: it is %d bytes, over %d", ErrTooLarge, size, MaxBytes)
	}
	return nil
}

// CheckUploaded is Check for bytes that came through an upload link, to be saved
// as name: only the types of uploadTypes, and every one of them has to have a
// header its decoder reads, not just the right first bytes.
func CheckUploaded(name string, data []byte) error {
	ext := strings.ToLower(path.Ext(name))
	if uploadTypes[ext] == "" {
		return ErrUploadType
	}
	if err := Check(name, data); err != nil {
		return err
	}
	decode := map[string]func(io.Reader) (image.Config, error){".webp": webp.DecodeConfig, ".bmp": bmp.DecodeConfig}[ext]
	if decode == nil {
		return nil // Check has read it
	}
	cfg, err := decode(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%w: %q: %v", ErrBadImage, name, err)
	}
	return checkDimensions(name, cfg)
}

var validExts = map[string]bool{
	".png":  true,
	".jpg":  true,
	".jpeg": true,
	".gif":  true,
	".webp": true,
	".bmp":  true,
	".svg":  true,
	".avif": true,
	".ico":  true,
}

var schemeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// ResolveRef maps a markdown image reference in the page at pagePath to a
// clean path relative to the content source root.
func ResolveRef(pagePath, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("%w: empty reference", ErrNotLocal)
	}
	if strings.ContainsAny(ref, "\\\x00") {
		return "", fmt.Errorf("%w: %q contains a forbidden character", ErrNotLocal, ref)
	}
	if schemeRE.MatchString(ref) {
		return "", fmt.Errorf("%w: %q has a scheme", ErrNotLocal, ref)
	}
	if strings.HasPrefix(ref, "//") {
		return "", fmt.Errorf("%w: %q is scheme-relative", ErrNotLocal, ref)
	}
	if i := strings.IndexAny(ref, "?#"); i >= 0 {
		ref = ref[:i]
	}
	decoded, err := url.PathUnescape(ref)
	if err != nil {
		return "", fmt.Errorf("%w: %q: %v", ErrNotLocal, ref, err)
	}
	ref = decoded

	var out string
	switch {
	case strings.HasPrefix(ref, "/static/"):
		out = path.Clean(strings.TrimPrefix(ref, "/"))
	case strings.HasPrefix(ref, "/"):
		out = "static" + path.Clean(ref)
	default:
		out = path.Clean(path.Join(path.Dir(pagePath), ref))
	}

	if out == ".." || strings.HasPrefix(out, "../") || strings.HasPrefix(out, "/") {
		return "", fmt.Errorf("%w: %q resolves to %q", ErrOutside, ref, out)
	}
	if !validExts[strings.ToLower(path.Ext(out))] {
		return "", fmt.Errorf("%w: %q", ErrNotImage, out)
	}
	return out, nil
}

// ResolveUploadRef validates a write reference, which must name a file directly
// under images/ (or /images/), and returns its resolved content-source path.
func ResolveUploadRef(pagePath, ref string) (string, error) {
	var name string
	switch {
	case strings.HasPrefix(ref, "images/"):
		name = strings.TrimPrefix(ref, "images/")
	case strings.HasPrefix(ref, "/images/"):
		name = strings.TrimPrefix(ref, "/images/")
	default:
		return "", fmt.Errorf("%w: %q", ErrUploadRef, ref)
	}
	if name == "" || len(name) > 255 || name == "." || name == ".." ||
		strings.ContainsAny(name, "/\\\x00") || !validExts[strings.ToLower(path.Ext(name))] {
		return "", fmt.Errorf("%w: %q", ErrUploadRef, ref)
	}
	return ResolveRef(pagePath, ref)
}

// NumberedName returns the riki wiki's collision name: name itself for n <= 0,
// and the stem plus _n plus the extension for n >= 1.
func NumberedName(name string, n int) string {
	if n <= 0 {
		return name
	}
	ext := path.Ext(name)
	return strings.TrimSuffix(name, ext) + "_" + strconv.Itoa(n) + ext
}

// Check validates that data is a non-empty image of the type named by name's
// extension, within the riki wiki's size and dimension limits, and matches its
// declared format's header.
func Check(name string, data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: %q", ErrEmpty, name)
	}
	if len(data) > MaxBytes {
		return fmt.Errorf("%w: %q is %d bytes", ErrTooLarge, name, len(data))
	}
	ext := strings.ToLower(path.Ext(name))
	if !validExts[ext] {
		return fmt.Errorf("%w: %q", ErrNotImage, name)
	}
	if !matchesHeader(ext, data) {
		return fmt.Errorf("%w: %q does not have a %s header", ErrBadImage, name, ext)
	}
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif":
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("%w: %q: %v", ErrBadImage, name, err)
		}
		return checkDimensions(name, cfg)
	}
	return nil
}

func checkDimensions(name string, cfg image.Config) error {
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return fmt.Errorf("%w: %q has invalid dimensions %dx%d", ErrBadImage, name, cfg.Width, cfg.Height)
	}
	if cfg.Width > MaxSide || cfg.Height > MaxSide ||
		int64(cfg.Width)*int64(cfg.Height) > MaxPixels {
		return fmt.Errorf("%w: %q is %dx%d", ErrDimensions, name, cfg.Width, cfg.Height)
	}
	return nil
}

func matchesHeader(ext string, data []byte) bool {
	switch ext {
	case ".png":
		return bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n"))
	case ".jpg", ".jpeg":
		return bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF})
	case ".gif":
		return bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))
	case ".webp":
		return len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP"
	case ".bmp":
		return bytes.HasPrefix(data, []byte("BM"))
	case ".ico":
		return bytes.HasPrefix(data, []byte{0x00, 0x00, 0x01, 0x00})
	case ".avif":
		return len(data) >= 12 && string(data[4:8]) == "ftyp" &&
			(string(data[8:12]) == "avif" || string(data[8:12]) == "avis")
	case ".svg":
		head := data
		if bytes.HasPrefix(head, []byte{0xEF, 0xBB, 0xBF}) {
			head = head[3:]
		}
		if len(head) > 1024 {
			head = head[:1024]
		}
		return bytes.Contains(bytes.ToLower(head), []byte("<svg"))
	}
	return false
}
