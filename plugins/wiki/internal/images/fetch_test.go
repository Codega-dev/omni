package images

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func pngBytes(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestIsPublic(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0", "224.0.0.1",
		"255.255.255.255", "198.18.0.1", "::1", "::", "fe80::1", "fd00::1", "ff02::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1", "64:ff9b::7f00:1",
		"2002:7f00:1::", "::127.0.0.1"} {
		if isPublic(netip.AddrPortFrom(netip.MustParseAddr(a), 80)) {
			t.Errorf("%s is taken for public", a)
		}
	}
	for _, a := range []string{"8.8.8.8", "93.184.216.34", "2606:4700::1111", "::ffff:8.8.8.8"} {
		if !isPublic(netip.AddrPortFrom(netip.MustParseAddr(a), 443)) {
			t.Errorf("%s is refused", a)
		}
	}
}

func TestFetch(t *testing.T) {
	pic := pngBytes(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/a.jpg", func(w http.ResponseWriter, _ *http.Request) { // a wrong name and type
		w.Header().Set("Content-Type", "text/plain")
		w.Write(pic)
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/a.jpg", http.StatusFound) })
	mux.HandleFunc("/loop", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/loop", http.StatusFound) })
	mux.HandleFunc("/file", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
	})
	mux.HandleFunc("/login", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("<html><body>Sign in</body></html>")) })
	mux.HandleFunc("/svg", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`))
	})
	mux.HandleFunc("/half", func(w http.ResponseWriter, _ *http.Request) { w.Write(pic[:12]) })
	mux.HandleFunc("/big", func(w http.ResponseWriter, _ *http.Request) {
		w.Write(pic)
		w.Write(make([]byte, MaxBytes))
	})
	site := httptest.NewServer(mux)
	defer site.Close()
	here := Fetcher{Allowed: func(netip.AddrPort) bool { return true }}

	for _, p := range []string{"/a.jpg", "/moved"} {
		data, ext, err := here.Fetch(t.Context(), site.URL+p)
		if err != nil || ext != ".png" || !bytes.Equal(data, pic) {
			t.Errorf("%s: %d bytes, %q, %v", p, len(data), ext, err)
		}
	}
	for p, want := range map[string]error{"/loop": ErrFetch, "/file": ErrFetch, "/none": ErrFetch, "/login": ErrUploadType, "/svg": ErrUploadType, "/half": ErrBadImage, "/big": ErrTooLarge} {
		if _, _, err := here.Fetch(t.Context(), site.URL+p); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", p, err, want)
		}
	}
	for _, a := range []string{"file:///etc/passwd", "ftp://example.com/a.png", "//example.com/a.png", "a.png", ""} {
		if _, _, err := here.Fetch(t.Context(), a); !errors.Is(err, ErrFetch) {
			t.Errorf("%q: %v", a, err)
		}
	}
}

// TestFetch_StaysOffThisNetwork is the check itself: the same site, by number and by
// name, and by way of a redirect.
func TestFetch_StaysOffThisNetwork(t *testing.T) {
	asked := false
	site := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked = true }))
	defer site.Close()
	byName := strings.Replace(site.URL, "127.0.0.1", "localhost", 1)
	for _, a := range []string{site.URL, byName, strings.Replace(site.URL, "127.0.0.1", "[::ffff:127.0.0.1]", 1)} {
		if _, _, err := (Fetcher{}).Fetch(t.Context(), a); !errors.Is(err, ErrFetch) || strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: %v", a, err)
		}
	}
	if asked {
		t.Error("the site was asked")
	}
	inner := netip.MustParseAddrPort(strings.TrimPrefix(site.URL, "http://"))
	front := httptest.NewServer(http.RedirectHandler(site.URL, http.StatusFound))
	defer front.Close()
	onlyFront := Fetcher{Allowed: func(to netip.AddrPort) bool { return to.Port() != inner.Port() }}
	if _, _, err := onlyFront.Fetch(t.Context(), front.URL); !errors.Is(err, errNotPublic) || asked {
		t.Errorf("a redirect led inside: %v", err)
	}
}
