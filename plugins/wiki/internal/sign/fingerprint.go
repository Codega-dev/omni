package sign

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"

	"example.com/omni-plugin-wiki/internal/validate"
)

// FingerprintPrefix starts every fingerprint this package makes, and names the
// encoding: a change of what is covered or how it is encoded changes it.
const FingerprintPrefix = "v1:"

// BlobLookup finds a repository file's blob id.
//
// **Ensures:** ok is false for a path the tree does not hold.
type BlobLookup func(path string) (blob string, ok bool)

// MissingImageError is a page image that names a repository file the tree does
// not hold. It is not skipped: a fingerprint over less than the page shows
// would let that image change unnoticed.
type MissingImageError struct {
	Page   string // the page's path
	Target string // the address as the page writes it
}

// Error describes the missing image.
func (e *MissingImageError) Error() string {
	return fmt.Sprintf("sign: %s shows %s, which the repository does not hold", e.Page, e.Target)
}

// Fingerprint is what a signature covers: SHA-256 over the page's exact bytes
// without its `signed:` key, then, for each repository image the page shows,
// sorted by path, the image's path and blob id. It is returned as "v1:" and
// the lowercase hex digest.
//
// Images are the ones internal/validate finds in the page: Markdown images,
// including those in table cells and written as references. Addresses on other
// hosts, in other schemes, or only a #anchor name no repository file and are
// covered by their text in the page alone. An address resolves as validate
// resolves it: relative to the page's folder, or from the repository root when
// it starts with "/", with "images/..." also reaching "static/images/...",
// percent-escapes decoded and any query or fragment dropped. An image shown
// twice, or under two spellings of one file, counts once.
//
// The encoding is unambiguous: a fixed tag, then each field as an 8-byte
// big-endian length followed by its bytes, and the image count.
//
// **Requires:** pagePath is the page's repository-relative path with "/"
// separators; blobs is the lookup of the tree the page is in.
//
// **Ensures:** WriteSigned never changes the result; the result changes when
// any other byte of the page changes, or an image's blob id does.
//
// **On an image the tree does not hold:** returns *MissingImageError.
func Fingerprint(pagePath string, page []byte, blobs BlobLookup) (string, error) {
	files := map[string]string{}
	for _, im := range validate.Parse(page).Images {
		file, blob, named, found := resolveImage(pagePath, im.Target, blobs)
		if !named {
			continue
		}
		if !found {
			return "", &MissingImageError{Page: pagePath, Target: im.Target}
		}
		files[file] = blob
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	h := sha256.New()
	put := func(b []byte) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	put([]byte("omni-wiki-signature"))
	put([]byte("v1"))
	put(Strip(page))
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(paths)))
	h.Write(n[:])
	for _, p := range paths {
		put([]byte(p))
		put([]byte(files[p]))
	}
	return FingerprintPrefix + hex.EncodeToString(h.Sum(nil)), nil
}

// schemeRE matches a URL scheme such as https:, data: or icon:.
var schemeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// resolveImage follows one image address written in page from, as validate's
// image rule does.
//
// **Ensures:** named is false for an address that names no repository file;
// found is true, with the file and its blob, when it names one the lookup
// holds.
func resolveImage(from, target string, blobs BlobLookup) (file, blob string, named, found bool) {
	t := strings.TrimSpace(target)
	if t == "" || strings.HasPrefix(t, "//") || schemeRE.MatchString(t) || strings.HasPrefix(t, "#") {
		return "", "", false, false
	}
	written := t
	if i := strings.IndexByte(written, '#'); i >= 0 {
		written = written[:i]
	}
	if i := strings.IndexByte(written, '?'); i >= 0 {
		written = written[:i]
	}
	if written == "" {
		return "", "", false, false
	}
	decoded := written
	if d, err := url.PathUnescape(written); err == nil {
		decoded = d
	}
	var p string
	if strings.HasPrefix(decoded, "/") {
		p = strings.TrimPrefix(path.Clean(decoded), "/")
	} else {
		p = path.Join(path.Dir(from), decoded)
	}
	if p == ".." || strings.HasPrefix(p, "../") {
		return "", "", true, false
	}
	cands := []string{p}
	if strings.HasPrefix(p, "images/") {
		cands = append(cands, "static/"+p)
	}
	if blobs == nil {
		return "", "", true, false
	}
	for _, c := range cands {
		if b, ok := blobs(c); ok && b != "" {
			return c, b, true, true
		}
	}
	return "", "", true, false
}
