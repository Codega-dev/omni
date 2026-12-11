package main

import (
	"example.com/omni/internal/b2"
)

// blobStore is the slice of the B2 client the backup daemon needs.
// *b2.Client satisfies it in production; tests substitute a fake.
// Introduced for the on-demand pre-migration path, which must run
// without a live bucket — widening existing signatures to the
// interface keeps one implementation honest in both paths.
type blobStore interface {
	Upload(key string, data []byte) error
	Download(key string) ([]byte, error)
	List(prefix string) ([]File, error)
	DeleteFile(fileID, fileName string) error
	LatestFile(prefix string) (*File, error)
}

// File and File alias the b2 shapes so the interface stays
// decoupled from method sets while sharing wire types.
type File = b2.File
