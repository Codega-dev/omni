// Package sign holds the rules of the wiki's electronic signatures as pure
// functions: who must sign a page or a change to one, what a signature covers,
// who has signed, how the page's `signed:` block is read and written, and when a
// publisher may keep a published page's signatures across a minor correction.
//
// Nothing here reads a clock, a file, a repository or the network. Callers pass
// page bytes, a lookup of image blob ids and event rows, and get answers back.
//
// A page's text is split with internal/frontmatter, its images are found with
// internal/validate, and its YAML is read with the same library they use.
//
// Images are those internal/validate reports: Markdown images, including in
// table cells and written as references. Raw HTML images, such as <img>, are
// not covered by a fingerprint, because the wiki does not draw raw HTML and
// validate.Parse does not report it. Revisit this if either changes.
//
// **invariant:** No function in this package performs I/O, reads the time, or
// keeps state between calls; the same inputs always give the same outputs, and
// no function modifies a slice it is given.
//
// **invariant:** A requirement that cannot be read is Unknown, never None.
// Callers must treat Unknown as blocking.
//
// **invariant:** A published page loses a signer, or is deleted, only with the
// signature of someone it names (WhoMustSign). A signature on a page and one on
// its deletion have different fingerprints, whatever the page holds.
//
// **invariant:** The fingerprint of a page is the same before and after
// WriteSigned, and Strip(WriteSigned(p, e)) equals Strip(p): the `signed:` key
// is the only thing the fingerprint leaves out and the only thing WriteSigned
// touches.
//
// **invariant:** WriteSigned and the minor-correction rewrite change no byte
// outside the `signed:` key (and, for a correction, the one-line version entry
// or the whole front matter block), whatever the line endings, the comments, the
// key order or the final newline.
//
// **invariant:** State depends on the set of event rows only, never on the
// order they arrive in; a person's rows are ordered by their sequence number, and
// ties in it by time and then a fixed total order, with a withdrawal beating a
// signature.
//
// **invariant:** A signature counts only when it matches a non-empty current
// fingerprint exactly.
package sign
