package main

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// webappHandler serves the static single-page web app (the garnish designer
// compiled to WebAssembly: index.html + the .wasm module + wasm_exec.js) out of dir.
// It is mounted at the mux's "/" catch-all, so it answers any request a more
// specific API route (/query, /auth/, /files/, …) did not claim.
//
// Two things the stock http.FileServer gets wrong for a wasm app are fixed
// here:
//
//   - .wasm must be served as application/wasm, or the browser's
//     WebAssembly.instantiateStreaming rejects the response. Linux hosts
//     frequently lack a .wasm entry in /etc/mime.types, so we set it
//     explicitly rather than trusting mime.TypeByExtension.
//   - The wasm module and wasm_exec.js are content-hashed by the build, but
//     index.html is not; we send no-cache for index.html so a redeploy is
//     picked up immediately, and long-lived immutable caching for the
//     fingerprinted assets.
//
// An app that has a 404.html is asked about addresses it has no file for, as
// static hosts do (GitHub and GitLab Pages, Netlify, Cloudflare Pages): the
// page is the answer to a browser that navigates there, with the status 404.
// So an app can lead an address of an earlier site to its own form of it. A
// request for anything but a page, such as a script or a picture, and an app
// without the file get the plain 404.
//
// HTML pages also carry a Content-Security-Policy (webappcsp.go). apiOrigin
// is the server's public origin, which the app calls for its API.
func webappHandler(dir, apiOrigin string, storageOrigins func() []string) http.Handler {
	fs := http.FileServer(http.Dir(dir))
	index := &webappPolicy{path: filepath.Join(dir, "index.html"), apiOrigin: apiOrigin, storageOrigins: storageOrigins}
	missing := &webappPolicy{path: filepath.Join(dir, "404.html"), apiOrigin: apiOrigin, storageOrigins: storageOrigins}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Security headers for the app surface:
		//   - nosniff: don't let a browser MIME-sniff a response into something
		//     executable.
		//   - no-referrer: never emit a Referer — defence in depth so a URL (and
		//     anything ever briefly in it, like an SSO token) can't leak to a
		//     third party the page contacts.
		//   - DENY framing: the designer is never meant to be embedded, so this
		//     blocks click-jacking.
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		// The SPA's only document is index.html, served for "/" and by name.
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			if policy := index.get(); policy != "" {
				w.Header().Set("Content-Security-Policy", policy)
			}
		}

		if wantsPage(r) && !pathExists(dir+filepath.FromSlash(path.Clean("/"+r.URL.Path))) {
			if page, err := os.ReadFile(missing.path); err == nil {
				w.Header().Set("Content-Security-Policy", missing.get())
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
				w.WriteHeader(http.StatusNotFound)
				if r.Method == http.MethodGet {
					_, _ = w.Write(page)
				}
				return
			}
		}

		ext := strings.ToLower(filepath.Ext(r.URL.Path))
		switch ext {
		case ".wasm":
			w.Header().Set("Content-Type", "application/wasm")
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		case ".js":
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		case ".ttf":
			w.Header().Set("Content-Type", "font/ttf")
			// Only a content-hashed font (name.<12 lowercase hex>.ttf) may be
			// cached immutably, and only when it actually exists: a missing
			// font must not be answered with the immutable header.
			rawPath := dir + filepath.FromSlash(r.URL.Path)
			brPath := rawPath + ".br"
			if hasContentHash(r.URL.Path) && (fileExists(rawPath) || fileExists(brPath)) {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
		default:
			// index.html and the SPA shell: never cache, so a redeploy is live
			// on the next reload.
			w.Header().Set("Cache-Control", "no-cache")
		}

		// Precompressed Brotli: the wasm is large (~56 MiB raw → ~9 MiB Brotli),
		// so we ship a <file>.br alongside it (built once by build-webapp.sh, not
		// per request — on-the-fly brotli of a body this size costs minutes of
		// CPU). When the client accepts br and the sibling exists, serve it with
		// Content-Encoding: br and the original Content-Type; the browser's
		// WebAssembly.instantiateStreaming transparently decompresses it.
		if br := dir + filepath.FromSlash(r.URL.Path) + ".br"; (ext == ".wasm" || ext == ".ttf") &&
			acceptsBrotli(r) && fileExists(br) {
			w.Header().Set("Content-Encoding", "br")
			w.Header().Add("Vary", "Accept-Encoding")
			// Content-Type (application/wasm) was set above; http.ServeFile
			// honours a pre-set Content-Type instead of sniffing the .br file.
			http.ServeFile(w, r, br)
			return
		}
		fs.ServeHTTP(w, r)
	})
}

// hasContentHash reports whether path's file name ends in a dot, exactly 12
// lowercase hex digits and .ttf — the content-hash form a hashed font is
// shipped under.
func hasContentHash(path string) bool {
	base := path
	if i := strings.LastIndexByte(base, '/'); i >= 0 {
		base = base[i+1:]
	}
	if !strings.HasSuffix(base, ".ttf") {
		return false
	}
	stem := base[:len(base)-len(".ttf")]
	if len(stem) < 14 { // at least one name character, dot, 12 hex digits
		return false
	}
	if stem[len(stem)-13] != '.' {
		return false
	}
	for _, c := range stem[len(stem)-12:] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// wantsPage reports whether r is a browser going to an address, rather than a
// page asking for a file.
func wantsPage(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.Contains(r.Header.Get("Accept"), "text/html")
}

// acceptsBrotli reports whether the request's Accept-Encoding lists br.
func acceptsBrotli(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept-Encoding"), "br")
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}
