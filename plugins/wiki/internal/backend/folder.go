package backend

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"example.com/omni-plugin-wiki/internal/wikitree"
)

// The repository's own folders beside the pages. The wiki knows them by these
// names whether or not its pages are in a folder of their own (InFolder).
const (
	StaticDir  = "static"  // shared images and other files: /images/x is static/images/x
	ArchiveDir = "pdf"     // the archive of published pages
	DraftsDir  = "_drafts" // comments files of drafts made by older versions
)

// IsRepoFolder reports whether dir is, or is in, one of the folders above.
func IsRepoFolder(dir string) bool { return besidePages(dir + "/") }

func besidePages(p string) bool {
	first, _, ok := strings.Cut(p, "/")
	return ok && (first == StaticDir || first == ArchiveDir || first == DraftsDir)
}

// InFolder is the store in with its folder dir as the wiki's root: dir/guides/x.md
// is the page guides/x.md. It is the one place where the wiki's paths and the
// repository's differ, and the one place they are converted, both ways: in what
// is asked (reads, commits, uploads, history) and in what is answered (listings,
// changes, versions, conflicts, the headers of diffs).
//
// A page's path always leads into dir. A file that is no page does too, unless it
// is in the repository's static, pdf or _drafts folder: those keep their place at
// the repository's root and their names. A folder of one of those names inside dir
// holds pages like any other, but its other files are not reached. Everything else
// outside dir is in no listing, and a draft's changes there are named only in
// Changes.Outside.
//
// The capabilities are in's own.
//
// **Requires:** dir is "" for the repository's root, or a clean relative path that
// IsRepoFolder denies.
// **Ensures:** the root folder answers in itself.
// **invariant:** two paths of the wiki never name one file of the repository, and
// a listed path leads back to the file it was listed for.
func InFolder(in Store, dir string) Store {
	if dir == "" {
		return in
	}
	side := regexp.MustCompile(`(^|[\s"])([ab])/` + regexp.QuoteMeta(dir) + `/`)
	return folderStore{in: in, dir: dir, side: side}
}

type folderStore struct {
	in  Store
	dir string
	// side finds dir after the a/ or b/ of a diff's header.
	side *regexp.Regexp
}

var _ interface {
	Store
	Versions
	Committer
	Drafter
	Publisher
	DraftFiles
	Blobs
} = folderStore{}

// repo is where the repository has the wiki's path p.
//
// **On a path that is not clean and relative:** an error, so nothing asked of the
// wiki reaches a file outside its folder.
func (f folderStore) repo(p string) (string, error) {
	if p == "" || p == "." || p != path.Clean(p) || strings.HasPrefix(p, "/") || p == ".." || strings.HasPrefix(p, "../") {
		return "", fmt.Errorf("wiki: %q is not a path in the wiki", p)
	}
	if besidePages(p) && !wikitree.IsPage(p) {
		return p, nil
	}
	return f.dir + "/" + p, nil
}

// wiki is the wiki's path for the repository's p; false when it has none.
func (f folderStore) wiki(p string) (string, bool) {
	page := wikitree.IsPage(p)
	if rest, ok := strings.CutPrefix(p, f.dir+"/"); ok {
		return rest, page || !besidePages(rest)
	}
	return p, !page && besidePages(p)
}

// name is wiki for a path that has to be told even when the wiki has none: it is
// then written from the content folder, "../ci.yml".
func (f folderStore) name(p string) string {
	if w, ok := f.wiki(p); ok {
		return w
	}
	return strings.Repeat("../", strings.Count(f.dir, "/")+1) + p
}

func (f folderStore) files(in []FileMeta) []FileMeta {
	var out []FileMeta
	for _, m := range in {
		if p, ok := f.wiki(m.Path); ok {
			m.Path = p
			out = append(out, m)
		}
	}
	return out
}

func (f folderStore) conflicts(in []ConflictFile) []ConflictFile {
	for i := range in {
		in[i].Path = f.name(in[i].Path)
	}
	return in
}

// part is the store below as T.
func part[T any](f folderStore, c Capability) (T, error) {
	v, ok := As[T](f.in, c)
	if !ok {
		return v, fmt.Errorf("wiki: the store has no %q capability", c)
	}
	return v, nil
}

func (f folderStore) Capabilities() []Capability { return f.in.Capabilities() }

func (f folderStore) List(ctx context.Context) ([]FileMeta, error) {
	l, err := f.in.List(ctx)
	return f.files(l), err
}

func (f folderStore) Read(ctx context.Context, p string) ([]byte, error) {
	at, err := f.repo(p)
	if err != nil {
		return nil, err
	}
	return f.in.Read(ctx, at)
}

func (f folderStore) Head(ctx context.Context) (string, error) {
	v, err := part[Versions](f, CapVersions)
	if err != nil {
		return "", err
	}
	return v.Head(ctx)
}

func (f folderStore) ReadVersion(ctx context.Context, version string) ([]byte, error) {
	v, err := part[Versions](f, CapVersions)
	if err != nil {
		return nil, err
	}
	return v.ReadVersion(ctx, version)
}

func (f folderStore) History(ctx context.Context, worktree, p string, limit int) ([]HistoryEntry, error) {
	v, err := part[Versions](f, CapVersions)
	if err != nil {
		return nil, err
	}
	at, err := f.repo(p)
	if err != nil {
		return nil, err
	}
	out, err := v.History(ctx, worktree, at, limit)
	for i := range out {
		out[i].Diff = f.diff(out[i].Diff)
	}
	return out, err
}

func (f folderStore) Changed(ctx context.Context, worktree, p string) (time.Time, error) {
	v, err := part[Versions](f, CapVersions)
	if err != nil {
		return time.Time{}, err
	}
	at, err := f.repo(p)
	if err != nil {
		return time.Time{}, err
	}
	return v.Changed(ctx, worktree, at)
}

// diff is a diff of one file with the wiki's path in its headers. The lines of
// the file itself are left as they are.
func (f folderStore) diff(d string) string {
	head, body := d, ""
	if i := strings.Index(d, "\n@@"); i >= 0 {
		head, body = d[:i], d[i:]
	}
	return f.side.ReplaceAllString(head, "$1$2/") + body
}

func (f folderStore) Commit(ctx context.Context, req CommitRequest) (CommitResult, error) {
	c, err := part[Committer](f, CapCommit)
	if err != nil {
		return CommitResult{}, err
	}
	ops := make([]CommitOp, len(req.Ops)) // the caller keeps its own
	for i, op := range req.Ops {
		if op.Path, err = f.repo(op.Path); err != nil {
			return CommitResult{}, err
		}
		ops[i] = op
	}
	req.Ops = ops
	res, err := c.Commit(ctx, req)
	if err != nil {
		return CommitResult{}, err
	}
	if res.Versions != nil {
		versions := make(map[string]string, len(res.Versions))
		for p, v := range res.Versions {
			versions[f.name(p)] = v
		}
		res.Versions = versions
	}
	for i := range res.Stale {
		res.Stale[i].Path = f.name(res.Stale[i].Path)
	}
	res.Files = f.conflicts(res.Files)
	return res, nil
}

func (f folderStore) Drafts(ctx context.Context) ([]DraftRow, error) {
	d, err := part[Drafter](f, CapDrafts)
	if err != nil {
		return nil, err
	}
	return d.Drafts(ctx)
}

func (f folderStore) CreateDraft(ctx context.Context, name string) (Draft, error) {
	d, err := part[Drafter](f, CapDrafts)
	if err != nil {
		return Draft{}, err
	}
	return d.CreateDraft(ctx, name)
}

func (f folderStore) DiscardDraft(ctx context.Context, draftID string) error {
	d, err := part[Drafter](f, CapDrafts)
	if err != nil {
		return err
	}
	return d.DiscardDraft(ctx, draftID)
}

func (f folderStore) Changes(ctx context.Context, draft string) (Changes, error) {
	d, err := part[Drafter](f, CapDrafts)
	if err != nil {
		return Changes{}, err
	}
	res, err := d.Changes(ctx, draft)
	if err != nil {
		return Changes{}, err
	}
	files := make([]Change, 0, len(res.Files))
	for _, c := range res.Files {
		p, ok := f.wiki(c.Path)
		if !ok {
			res.Outside = append(res.Outside, c.Path)
			continue
		}
		c.Path = p
		files = append(files, c)
	}
	res.Files = files
	return res, nil
}

func (f folderStore) Publish(ctx context.Context, req PublishRequest) (PublishResult, error) {
	p, err := part[Publisher](f, CapPublish)
	if err != nil {
		return PublishResult{}, err
	}
	res, err := p.Publish(ctx, req)
	if err != nil {
		return PublishResult{}, err
	}
	res.Files = f.conflicts(res.Files)
	return res, nil
}

func (f folderStore) ReadMeta(ctx context.Context, draft string, pick MetaPick) (MetaState, error) {
	d, err := part[DraftFiles](f, CapDraftFiles)
	if err != nil {
		return MetaState{}, err
	}
	return d.ReadMeta(ctx, draft, pick)
}

func (f folderStore) WriteMeta(ctx context.Context, draft string, base *string, ops []MetaOp) (MetaWriteResult, error) {
	d, err := part[DraftFiles](f, CapDraftFiles)
	if err != nil {
		return MetaWriteResult{}, err
	}
	return d.WriteMeta(ctx, draft, base, ops)
}

func (f folderStore) DraftDetails(ctx context.Context, draft string) (DraftDetails, error) {
	d, err := part[DraftFiles](f, CapDraftFiles)
	if err != nil {
		return DraftDetails{}, err
	}
	return d.DraftDetails(ctx, draft)
}

func (f folderStore) Assets(ctx context.Context) ([]FileMeta, error) {
	b, err := part[Blobs](f, CapBlobs)
	if err != nil {
		return nil, err
	}
	l, err := b.Assets(ctx)
	return f.files(l), err
}

func (f folderStore) Listing(ctx context.Context) (Listing, error) {
	b, err := part[Blobs](f, CapBlobs)
	if err != nil {
		return Listing{}, err
	}
	l, err := b.Listing(ctx)
	if err != nil {
		return Listing{}, err
	}
	return Listing{Head: l.Head, Pages: f.files(l.Pages), Assets: f.files(l.Assets)}, nil
}

func (f folderStore) Stat(ctx context.Context, worktree, p string) (exists bool, sha256 string, err error) {
	b, err := part[Blobs](f, CapBlobs)
	if err != nil {
		return false, "", err
	}
	at, err := f.repo(p)
	if err != nil {
		return false, "", err
	}
	return b.Stat(ctx, worktree, at)
}

func (f folderStore) WriteFile(ctx context.Context, worktree, p, fileID, sha256, message string) (string, error) {
	b, err := part[Blobs](f, CapBlobs)
	if err != nil {
		return "", err
	}
	at, err := f.repo(p)
	if err != nil {
		return "", err
	}
	return b.WriteFile(ctx, worktree, at, fileID, sha256, message)
}

func (f folderStore) Export(ctx context.Context, worktree, p, groupID string) (fileID string, missing bool, err error) {
	b, err := part[Blobs](f, CapBlobs)
	if err != nil {
		return "", false, err
	}
	at, err := f.repo(p)
	if err != nil {
		return "", false, err
	}
	return b.Export(ctx, worktree, at, groupID)
}
