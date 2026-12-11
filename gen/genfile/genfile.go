// Package genfile defines the File type shared by the code generators.
//
// **invariant:** none — see individual exported symbols.
package genfile

// File is one generated file. Path is slash-separated and relative to the
// generated/ root.
type File struct {
	Path    string
	Content []byte
}
