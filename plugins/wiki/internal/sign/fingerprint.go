package sign

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"maps"
	"slices"
	"sort"
	"strings"

	"example.com/omni-plugin-wiki/internal/validate"
)

// FingerprintPrefix starts every fingerprint this package makes, and names the
// encoding: a change of what is covered or how it is encoded changes it.
const FingerprintPrefix = "v1:"

// DeletionPrefix is FingerprintPrefix for DeletionFingerprint.
const DeletionPrefix = "deletion-v1:"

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
// covered by their text in the page alone. An address resolves with
// validate.ResolveImage: relative to the page's folder, or from the repository root when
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
	files, missing := shownImages(pagePath, page, blobs)
	if len(missing) > 0 {
		return "", &MissingImageError{Page: pagePath, Target: missing[0]}
	}
	e := newEncoder("omni-wiki-signature", "v1")
	e.put(string(Strip(page)))
	e.putImages(files)
	return FingerprintPrefix + e.sum(), nil
}

// DeletionFingerprint is what a signature on the deletion of a page covers:
// SHA-256 over the page's path, its exact bytes as published, `signed:` key
// included, and the path and blob id of each repository image it shows. It is
// returned as "deletion-v1:" and the lowercase hex digest.
//
// The encoding is Fingerprint's with a tag of its own as the first field, so
// the two never hash the same bytes: a signature on a page cannot count as one
// on its deletion, nor the other way round. An image the tree does not hold is
// no error, since the page is going: after the images it holds come the number
// of addresses that name a missing one, and those addresses, sorted.
//
// **Requires:** published and blobs are the page and its tree on trunk.
// **Ensures:** the result changes when any byte of the published page, its path
// or an image it shows changes.
func DeletionFingerprint(pagePath string, published []byte, blobs BlobLookup) string {
	files, missing := shownImages(pagePath, published, blobs)
	e := newEncoder("omni-wiki-signature-deletion", "v1")
	e.put(pagePath)
	e.put(string(published))
	e.putImages(files)
	sort.Strings(missing)
	e.count(len(missing))
	for _, m := range missing {
		e.put(m)
	}
	return DeletionPrefix + e.sum()
}

// IsDeletion reports whether a fingerprint is one of DeletionFingerprint.
func IsDeletion(fingerprint string) bool { return strings.HasPrefix(fingerprint, DeletionPrefix) }

// shownImages are the repository images a page shows, as path to blob id, and
// the addresses, in document order, that name an image the tree does not hold.
func shownImages(pagePath string, page []byte, blobs BlobLookup) (files map[string]string, missing []string) {
	files = map[string]string{}
	for _, im := range validate.Parse(page).Images {
		file, named := validate.ResolveImage(func(p string) bool { return blobOf(blobs, p) != "" }, pagePath, im.Target)
		switch {
		case !named:
		case file == "":
			missing = append(missing, im.Target)
		default:
			files[file] = blobOf(blobs, file)
		}
	}
	return files, missing
}

// encoder hashes fields so that no two lists of fields give the same bytes:
// each is its length as 8 big-endian bytes and then itself.
type encoder struct{ h hash.Hash }

// newEncoder starts with a tag, which says what is being hashed, and the
// version of its encoding.
func newEncoder(tag, version string) encoder {
	e := encoder{sha256.New()}
	e.put(tag)
	e.put(version)
	return e
}

func (e encoder) count(n int) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(n))
	e.h.Write(b[:])
}

func (e encoder) put(s string) {
	e.count(len(s))
	e.h.Write([]byte(s))
}

// putImages adds the number of images, and each one's path and blob id, sorted
// by path.
func (e encoder) putImages(files map[string]string) {
	e.count(len(files))
	for _, p := range slices.Sorted(maps.Keys(files)) {
		e.put(p)
		e.put(files[p])
	}
}

func (e encoder) sum() string { return hex.EncodeToString(e.h.Sum(nil)) }

// blobOf is a path's blob id in the tree, "" when the tree does not hold it. A
// nil lookup is an empty tree.
func blobOf(blobs BlobLookup, path string) string {
	if blobs == nil {
		return ""
	}
	if b, ok := blobs(path); ok {
		return b
	}
	return ""
}
