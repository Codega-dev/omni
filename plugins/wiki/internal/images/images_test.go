package images

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"testing"

	"golang.org/x/image/bmp"
)

func TestResolveRef(t *testing.T) {
	ok := []struct {
		page, ref, want string
	}{
		{"dept/page.md", "images/x.png", "dept/images/x.png"},
		{"dept/_index.md", "images/x.png", "dept/images/x.png"},
		{"_index.md", "images/x.png", "images/x.png"},
		{"dept/page.md", "/images/x.png", "static/images/x.png"},
		{"dept/page.md", "/static/images/x.png", "static/images/x.png"},
		{"dept/page.md", "images/a%20b.png", "dept/images/a b.png"},
		{"dept/page.md", "images/x.png?raw=1#y", "dept/images/x.png"},
	}
	for _, tc := range ok {
		got, err := ResolveRef(tc.page, tc.ref)
		if err != nil {
			t.Errorf("ResolveRef(%q, %q) error %v", tc.page, tc.ref, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ResolveRef(%q, %q) = %q, want %q", tc.page, tc.ref, got, tc.want)
		}
	}

	bad := []struct {
		page, ref string
		want      error
	}{
		{"dept/page.md", "../../x.png", ErrOutside},
		{"dept/page.md", "https://x.test/y.png", ErrNotLocal},
		{"dept/page.md", "data:image/png;base64,AA", ErrNotLocal},
		{"dept/page.md", "//x.test/y.png", ErrNotLocal},
		{"dept/page.md", "images/x.txt", ErrNotImage},
	}
	for _, tc := range bad {
		_, err := ResolveRef(tc.page, tc.ref)
		if !errors.Is(err, tc.want) {
			t.Errorf("ResolveRef(%q, %q) error = %v, want %v", tc.page, tc.ref, err, tc.want)
		}
	}
}

func TestResolveUploadRef(t *testing.T) {
	ok := []struct {
		ref, want string
	}{
		{"images/x.png", "dept/images/x.png"},
		{"/images/x.png", "static/images/x.png"},
	}
	for _, tc := range ok {
		got, err := ResolveUploadRef("dept/page.md", tc.ref)
		if err != nil {
			t.Errorf("ResolveUploadRef(%q) error %v", tc.ref, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ResolveUploadRef(%q) = %q, want %q", tc.ref, got, tc.want)
		}
	}

	for _, ref := range []string{"pics/x.png", "images/sub/x.png", "images/", "images/.."} {
		if _, err := ResolveUploadRef("dept/page.md", ref); !errors.Is(err, ErrUploadRef) {
			t.Errorf("ResolveUploadRef(%q) error = %v, want %v", ref, err, ErrUploadRef)
		}
	}
}

func TestNumberedName(t *testing.T) {
	cases := []struct {
		name string
		n    int
		want string
	}{
		{"x.png", 0, "x.png"},
		{"x.png", 1, "x_1.png"},
		{"x.png", 2, "x_2.png"},
		{"a.b.png", 1, "a.b_1.png"},
	}
	for _, tc := range cases {
		if got := NumberedName(tc.name, tc.n); got != tc.want {
			t.Errorf("NumberedName(%q, %d) = %q, want %q", tc.name, tc.n, got, tc.want)
		}
	}
}

func encodeImage(t *testing.T, format string, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&buf, img)
	case "jpeg":
		err = jpeg.Encode(&buf, img, nil)
	}
	if err != nil {
		t.Fatalf("encode %s: %v", format, err)
	}
	return buf.Bytes()
}

func TestCheck(t *testing.T) {
	png1x1 := encodeImage(t, "png", 1, 1)
	jpeg1x1 := encodeImage(t, "jpeg", 1, 1)

	accepted := []struct {
		name string
		data []byte
	}{
		{"x.png", png1x1},
		{"x.jpg", jpeg1x1},
		{"x.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)},
		{"x.webp", []byte("RIFF\x00\x00\x00\x00WEBP")},
		{"x.bmp", []byte("BM\x00\x00")},
		{"x.ico", []byte{0x00, 0x00, 0x01, 0x00}},
		{"x.avif", []byte("\x00\x00\x00\x18ftypavif")},
	}
	for _, tc := range accepted {
		if err := Check(tc.name, tc.data); err != nil {
			t.Errorf("Check(%q) error = %v, want nil", tc.name, err)
		}
	}

	rejected := []struct {
		name string
		data []byte
		want error
	}{
		{"x.png", jpeg1x1, ErrBadImage},
		{"x.png", make([]byte, MaxBytes+1), ErrTooLarge},
		{"x.svg", []byte("hello"), ErrBadImage},
		{"x.png", encodeImage(t, "png", 12001, 1), ErrDimensions},
	}
	for _, tc := range rejected {
		if err := Check(tc.name, tc.data); !errors.Is(err, tc.want) {
			t.Errorf("Check(%q) error = %v, want %v", tc.name, err, tc.want)
		}
	}
}

// TestCheckUploaded: each type an upload link is made for passes with a real
// file, and SVG and the types garnish cannot draw do not, whatever they hold.
func TestCheckUploaded(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	encode := func(f func(io.Writer) error) []byte {
		var b bytes.Buffer
		if err := f(&b); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	webp, err := base64.StdEncoding.DecodeString("UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA==")
	if err != nil {
		t.Fatal(err)
	}
	good := map[string][]byte{
		"a.png":  encode(func(w io.Writer) error { return png.Encode(w, img) }),
		"a.JPG":  encode(func(w io.Writer) error { return jpeg.Encode(w, img, nil) }),
		"a.jpeg": encode(func(w io.Writer) error { return jpeg.Encode(w, img, nil) }),
		"a.gif":  encode(func(w io.Writer) error { return gif.Encode(w, img, nil) }),
		"a.bmp":  encode(func(w io.Writer) error { return bmp.Encode(w, img) }),
		"a.webp": webp,
	}
	for name, data := range good {
		if err := CheckUploaded(name, data); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, data := range map[string][]byte{
		"a.svg": []byte("<svg></svg>"), "a.ico": {0, 0, 1, 0}, "a.avif": []byte("\x00\x00\x00\x00ftypavif"), "a.txt": []byte("x"), "a": good["a.png"],
	} {
		if err := CheckUploaded(name, data); !errors.Is(err, ErrUploadType) {
			t.Errorf("%s: %v, want ErrUploadType", name, err)
		}
	}
	if err := CheckUploaded("a.webp", good["a.webp"][:16]); !errors.Is(err, ErrBadImage) {
		t.Errorf("a WebP cut short: %v", err)
	}
}
