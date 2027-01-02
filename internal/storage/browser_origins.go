package storage

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// BrowserOrigins returns the distinct origins (scheme://host[:port]) of
// the presigned upload and download URLs st hands out for a probe key,
// sorted and de-duplicated. The browser fetches bytes straight from the
// backend, so CSP must name these origins exactly.
//
// It returns nil without presigning for backends whose URLs do not come
// from an external origin: reference storages, KeyMinters (MintKey would
// create objects), and storages omni serves itself via ServeMount.
// Presigning failures and non-absolute/non-http(s) URLs are skipped.
func BrowserOrigins(ctx context.Context, st Storage) []string {
	if st == nil {
		return nil
	}
	if ref, ok := st.(ReferenceStorage); ok && ref.IsReference() {
		return nil
	}
	if _, ok := st.(KeyMinter); ok {
		return nil
	}
	if _, ok := st.(interface{ ServeMount() (string, http.Handler) }); ok {
		return nil
	}

	const probeKey = "_browser-origins-probe"
	ttl := time.Hour
	seen := map[string]struct{}{}
	add := func(raw string) {
		u, err := url.Parse(raw)
		if err != nil || !u.IsAbs() || u.Host == "" {
			return
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return
		}
		origin := u.Scheme + "://" + u.Host
		if strings.Contains(origin, "*") {
			return
		}
		seen[origin] = struct{}{}
	}
	if up, err := st.PresignedUpload(ctx, probeKey, UploadOptions{TTL: ttl}); err == nil {
		add(up.URL)
	}
	if dn, err := st.PresignedDownload(ctx, probeKey, ttl); err == nil {
		add(dn.URL)
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for o := range seen {
		out = append(out, o)
	}
	sort.Strings(out)
	return out
}
