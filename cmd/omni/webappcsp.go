package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The web app keeps its API key in localStorage and receives a fresh one in
// the URL fragment after sign-in, so a single injected script would hand
// the account to an attacker. The Content-Security-Policy limits scripts to
// this origin plus the exact inline blocks index.html ships, identified by
// SHA-256. The hashes come from the built file itself, so a rebuild (which
// rewrites the fingerprinted wasm name inside the inline script) needs no
// change here. Styles may be inline: injected CSS cannot run code, and the
// loader page is built from inline style.

var (
	inlineScriptRE = regexp.MustCompile(`(?is)<script(\s[^>]*)?>(.*?)</script>`)
	inlineStyleRE  = regexp.MustCompile(`(?is)<style(?:\s[^>]*)?>(.*?)</style>`)
	scriptSrcRE    = regexp.MustCompile(`(?i)\ssrc\s*=`)

	// frameMetaRE finds the sites the page asks to show in frames, and
	// frameSiteRE is a site it may ask for: https and a host, whose first
	// label may be a wildcard.
	frameMetaRE = regexp.MustCompile(`(?i)<meta\s+name="omni-frame-src"\s+content="([^"]*)"\s*/?>`)
	frameSiteRE = regexp.MustCompile(`^https://(?:\*\.)?[a-z0-9-]+(?:\.[a-z0-9-]+)+$`)
)

// webappCSP builds the policy for page, an HTML document the app serves.
// apiOrigin is the server's public origin (OAUTH_REDIRECT_BASE); the app
// talks to it by default even when loaded from another host (app.<domain>),
// so connect-src names it alongside 'self', over https and wss.
//
// An app that shows pages of other sites, a film or a shared document, names
// those sites in its page, separated by spaces:
//
//	<meta name="omni-frame-src" content="https://video.example https://*.maps.example">
//
// They become frame-src. A framed page cannot read the app around it; the list
// keeps an app from framing whatever an address in its data says. Anything that
// is not an https site is left out, and without the tag only this origin may be
// framed.
func webappCSP(page []byte, apiOrigin string) string {
	scripts := []string{"'self'", "'wasm-unsafe-eval'"}
	for _, m := range inlineScriptRE.FindAllSubmatch(page, -1) {
		if scriptSrcRE.Match(m[1]) {
			continue // external script: covered by 'self'
		}
		scripts = append(scripts, cspHash(m[2]))
	}
	connect := []string{"'self'"}
	if u, err := url.Parse(strings.TrimSpace(apiOrigin)); err == nil && u.Host != "" {
		connect = append(connect, "https://"+u.Host, "wss://"+u.Host)
	}
	frames := []string{"'self'"}
	if m := frameMetaRE.FindSubmatch(page); m != nil {
		for _, site := range strings.Fields(string(m[1])) {
			if frameSiteRE.MatchString(site) {
				frames = append(frames, site)
			}
		}
	}
	return strings.Join([]string{
		"default-src 'self'",
		"script-src " + strings.Join(scripts, " "),
		"style-src 'self' 'unsafe-inline'",
		"img-src 'self' data: blob:",
		"font-src 'self' data:",
		"connect-src " + strings.Join(connect, " "),
		"frame-src " + strings.Join(frames, " "),
		"object-src 'none'",
		"base-uri 'none'",
		"form-action 'self'",
		"frame-ancestors 'none'",
	}, "; ")
}

// cspHash is the CSP source for an inline block. Browsers hash the element's
// text after the HTML parser has turned CRLF and lone CR into LF, so a file
// built with Windows line endings must be normalized the same way first.
func cspHash(content []byte) string {
	content = bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
	content = bytes.ReplaceAll(content, []byte("\r"), []byte("\n"))
	sum := sha256.Sum256(content)
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// webappPolicy caches the policy for one HTML file, recomputed when the
// file changes on disk (a redeploy replaces index.html in place).
type webappPolicy struct {
	path      string
	apiOrigin string

	mu     sync.Mutex
	mod    time.Time
	size   int64
	policy string
}

// get returns the policy for the file, or "" when it cannot be read; the
// file server then answers the request as it would anyway.
func (p *webappPolicy) get() string {
	info, err := os.Stat(p.path)
	if err != nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.policy != "" && info.ModTime().Equal(p.mod) && info.Size() == p.size {
		return p.policy
	}
	page, err := os.ReadFile(p.path)
	if err != nil {
		return ""
	}
	p.mod, p.size, p.policy = info.ModTime(), info.Size(), webappCSP(page, p.apiOrigin)
	return p.policy
}
