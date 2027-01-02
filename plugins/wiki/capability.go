package main

import (
	"context"
	"errors"
	"fmt"

	"example.com/omni-plugin-wiki/internal/backend"
)

// What the plugin does beyond reading is asked of the store, one capability at
// a time, through backend.As. Nothing outside internal/backend names a
// concrete store type (TestNoConcreteGitStoreOutsideBackend), main's one
// construction site aside.

// errDraftsNeedGit is what every missing capability is (errors.Is): only the
// git backend has any beyond reading.
var errDraftsNeedGit = errors.New("wiki: this needs the git backend")

// errNeeds is the answer of a handler whose capability the store lacks.
func errNeeds(c backend.Capability) error {
	return fmt.Errorf("%w: the store has no %q capability", errDraftsNeedGit, c)
}

// capable is st as the T that c stands for.
//
// **On a store without c, or no store:** errNeeds(c).
func capable[T any](st backend.Store, c backend.Capability) (T, error) {
	v, ok := backend.As[T](st, c)
	if !ok {
		return v, errNeeds(c)
	}
	return v, nil
}

func (s *server) versions() (backend.Versions, error) {
	return capable[backend.Versions](s.src, backend.CapVersions)
}

func (s *server) committer() (backend.Committer, error) {
	return capable[backend.Committer](s.src, backend.CapCommit)
}

func (s *server) drafter() (backend.Drafter, error) {
	return capable[backend.Drafter](s.src, backend.CapDrafts)
}

func (s *server) publisher() (backend.Publisher, error) {
	return capable[backend.Publisher](s.src, backend.CapPublish)
}

func (s *server) draftFiles() (backend.DraftFiles, error) {
	return capable[backend.DraftFiles](s.src, backend.CapDraftFiles)
}

func (s *server) blobs() (backend.Blobs, error) {
	return capable[backend.Blobs](s.src, backend.CapBlobs)
}

func (s *server) times(st backend.Store) (backend.Times, error) {
	return capable[backend.Times](st, backend.CapTimes)
}

// needDrafts is what every handler that works on a draft's changes and details
// asks first.
//
// **Ensures:** nil means the store has drafts and draft files, and s.val can
// snapshot it.
// **On error:** errNeeds of the first capability missing.
func (s *server) needDrafts() error {
	if _, err := s.drafter(); err != nil {
		return err
	}
	if _, err := s.draftFiles(); err != nil {
		return err
	}
	if s.val == nil {
		return errNeeds(backend.CapVersions)
	}
	return nil
}

// The calls below ask for their capability and make one store call, so code
// deep in a handler answers errNeeds like the handler itself.

func (s *server) changes(ctx context.Context, draft string) (backend.Changes, error) {
	d, err := s.drafter()
	if err != nil {
		return backend.Changes{}, err
	}
	return d.Changes(ctx, draft)
}

func (s *server) draftRows(ctx context.Context) ([]backend.DraftRow, error) {
	d, err := s.drafter()
	if err != nil {
		return nil, err
	}
	return d.Drafts(ctx)
}

// readMeta reads the named files of a draft's details, so a page's review is
// not downloaded by everything that wants another file.
func (s *server) readMeta(ctx context.Context, draft string, names ...string) (backend.MetaState, error) {
	return s.pickMeta(ctx, draft, backend.MetaPick{Names: names})
}

func (s *server) pickMeta(ctx context.Context, draft string, pick backend.MetaPick) (backend.MetaState, error) {
	f, err := s.draftFiles()
	if err != nil {
		return backend.MetaState{}, err
	}
	return f.ReadMeta(ctx, draft, pick)
}

func (s *server) writeMeta(ctx context.Context, draft string, base *string, ops []backend.MetaOp) (backend.MetaWriteResult, error) {
	f, err := s.draftFiles()
	if err != nil {
		return backend.MetaWriteResult{}, err
	}
	return f.WriteMeta(ctx, draft, base, ops)
}

func (s *server) detailsOf(ctx context.Context, draft string) (backend.DraftDetails, error) {
	f, err := s.draftFiles()
	if err != nil {
		return backend.DraftDetails{}, err
	}
	return f.DraftDetails(ctx, draft)
}

func (s *server) commit(ctx context.Context, req backend.CommitRequest) (backend.CommitResult, error) {
	c, err := s.committer()
	if err != nil {
		return backend.CommitResult{}, err
	}
	return c.Commit(ctx, req)
}
