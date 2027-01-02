package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

// Data files are the text files kept beside the pages that link to them: a table of
// values, a sample configuration, a word list. They are listed, read, saved, moved and
// published like pages, but they have no title, front matter, comments or signatures.

// maxDataFile is the largest data file that is opened as text or saved. A larger one
// can still be downloaded.
const maxDataFile = 1 << 20

// codeInvalidJSON is the finding for a .json file that is not JSON.
const codeInvalidJSON = "invalid_json"

// isDataFile reports whether p has the extension of a data file, in any case.
func isDataFile(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".json", ".yaml", ".yml", ".csv", ".txt":
		return true
	}
	return false
}

// isAttachment reports whether p has the extension of a file that a page can link to and
// that is no text: a document, a picture, a recording, an archive. Such a file is only
// downloaded. The list is closed, so that a repository that keeps its pages beside other
// things gives its readers none of those.
func isAttachment(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".pdf", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx", ".odt", ".ods", ".odp", ".rtf",
		".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".svg", ".mp3", ".mp4", ".zip":
		return true
	}
	return false
}

// checkDataPath refuses a path that no data file of the wiki can have.
//
// **Ensures:** nil means p has a data file's extension and passes checkBesidePages.
func checkDataPath(p string) error {
	if !isDataFile(p) {
		return fmt.Errorf("wiki: %q is not a data file (.json, .yaml, .yml, .csv or .txt)", p)
	}
	return checkBesidePages(p)
}

// checkDownloadPath refuses a path that is neither a data file's nor an attachment's.
//
// **Ensures:** nil means p has the extension of one and passes checkBesidePages.
func checkDownloadPath(p string) error {
	if !isDataFile(p) && !isAttachment(p) {
		return fmt.Errorf("wiki: %q is not a kind of file that the wiki gives out", p)
	}
	return checkBesidePages(p)
}

// checkBesidePages refuses a file that is not among the wiki's pages.
//
// **Ensures:** nil means p is clean and relative, has no file or folder whose name
// starts with a dot (a repository's own settings), and is in none of the repository's
// folders beside the pages.
func checkBesidePages(p string) error {
	if err := checkRelPath(p); err != nil {
		return err
	}
	for seg := range strings.SplitSeq(p, "/") {
		if strings.HasPrefix(seg, ".") {
			return fmt.Errorf("wiki: %q: a name that starts with a dot is not the wiki's", p)
		}
	}
	if backend.IsRepoFolder(path.Dir(p)) {
		return fmt.Errorf("wiki: %q is not in the wiki's pages", p)
	}
	return nil
}

// resolveFilePath is resolvePagePath for a request that may name a data file by path.
func resolveFilePath(slug, p string) (string, error) {
	if p = strings.TrimSpace(p); isDataFile(p) {
		return p, checkDataPath(p)
	}
	return resolvePagePath(slug, p)
}

// filesAt is every file of the published pages, or of a draft, by path.
//
// **Requires:** a store with versions.
func (s *server) filesAt(ctx context.Context, draft string) (*validate.Snapshot, error) {
	if s.val == nil {
		return nil, errNeeds(backend.CapVersions)
	}
	snap, err := s.val.Snapshot(ctx, draft)
	if err != nil && draft != "" {
		return nil, fmt.Errorf("wiki: draft %s: %w", draft, err)
	}
	return snap, err
}

// dataPaths are the data files of the published pages, or of a draft, sorted. A store
// without versions has none.
func (s *server) dataPaths(ctx context.Context, draft string) ([]string, error) {
	if s.val == nil {
		return nil, nil
	}
	snap, err := s.filesAt(ctx, draft)
	if err != nil {
		return nil, err
	}
	var out []string
	for p := range snap.Files() {
		if isDataFile(p) && checkDataPath(p) == nil {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out, nil
}

// dataPage is wiki.page for the data file at p: the whole file is the body and the
// source, whatever it starts with, and its name is the title.
//
// **On a file that is not there:** NOT_FOUND. **On one that is too large or not
// UTF-8 text:** NOT_ALLOWED, because what a client would send back is not the file.
func (s *server) dataPage(ctx context.Context, draft, p, version string) ([]byte, error) {
	if err := checkDataPath(p); err != nil {
		return nil, err
	}
	head := ""
	if version == "" {
		snap, err := s.filesAt(ctx, draft)
		if err != nil {
			return nil, err
		}
		if version = snap.Files()[p]; version == "" {
			return nil, pageNotFound("wiki: file not found: %s", p)
		}
		head = snap.Head
	}
	versions, err := s.versions()
	if err != nil {
		return nil, err
	}
	raw, err := versions.ReadVersion(ctx, version)
	if err != nil {
		return nil, fmt.Errorf("wiki: read %s: %w", p, err)
	}
	if len(raw) > maxDataFile {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: %s is larger than %d KiB, too large to open as text", p, maxDataFile>>10)
	}
	if !utf8.Valid(raw) {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: %s is not UTF-8 text", p)
	}
	return json.Marshal(pageResponse{
		Title: path.Base(p), Path: p, Body: string(raw), Source: string(raw),
		Version: backend.BlobVersion(raw), Head: head,
	})
}

// isDataLink reports whether a link is written to a data file.
func isDataLink(link string) bool {
	link, _, _ = strings.Cut(link, "#")
	link, _, _ = strings.Cut(link, "?")
	return isDataFile(strings.TrimSpace(link))
}

// linkedData is linkedPage for a link written to a data file or an attachment, which the
// page set does not hold.
func (s *server) linkedData(ctx context.Context, draft, from, link string) (string, error) {
	snap, err := s.filesAt(ctx, draft)
	if err != nil {
		return "", err
	}
	has := func(p string) bool {
		return snap.Files()[p] != "" && (strings.HasSuffix(p, ".md") || checkDownloadPath(p) == nil)
	}
	file, _ := validate.ResolveLink(languagesOf(s.scope), has, from, strings.TrimSpace(link))
	if file == "" {
		return "", pageNotFound("wiki: no page or file at %s", link)
	}
	return file, nil
}

// dataContent is fileContent for a data file, whose text is saved as it was sent. It
// may be empty.
func (s *server) dataContent(ctx context.Context, draft string, f fileSave) ([]byte, error) {
	switch {
	case f.source == nil || f.body != nil || f.removeFM:
		return nil, fmt.Errorf("wiki: save %s: send a data file as source: it has no front matter", f.path)
	case f.review != nil:
		return nil, fmt.Errorf("wiki: save %s: a data file has no comments or suggestions", f.path)
	case len(*f.source) > maxDataFile:
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: save %s: a data file can have %d KiB at most", f.path, maxDataFile>>10)
	}
	if f.base == nil {
		snap, err := s.filesAt(ctx, draft)
		if err != nil {
			return nil, err
		}
		if snap.Files()[f.path] == "" {
			return nil, pageNotFound("wiki: file not found: %s (send base_version \"\" to create it)", f.path)
		}
	}
	return []byte(*f.source), nil
}

// checkData adds an error to res for every changed .json file that is not JSON. It is
// new unless the file already was not in before; so, as with a page's errors, a save or
// publish that breaks a file is refused, and one that finds it broken is not. An empty
// file is no error.
//
// overlay is laid over tree, and removed is taken from it, as in validate.NewView.
//
// **On error:** a file that cannot be read.
func (s *server) checkData(ctx context.Context, res *validate.Result, before, tree *validate.Snapshot, changed []string, overlay map[string]string, removed []string) error {
	read := func(snap *validate.Snapshot, p string) (string, error) {
		copied, err := s.pageCopy(ctx, snap.Files()[p])
		if err != nil {
			return "", fmt.Errorf("wiki: read %s: %w", p, err)
		}
		return string(copied.Bytes), nil
	}
	paths := slices.Clone(changed)
	for p := range overlay {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range slices.Compact(paths) {
		if !strings.EqualFold(path.Ext(p), ".json") || checkDataPath(p) != nil {
			continue
		}
		text, saved := overlay[p]
		if !saved {
			if slices.Contains(removed, p) {
				continue
			}
			var err error
			if text, err = read(tree, p); err != nil {
				return err
			}
		}
		finding, bad := jsonFinding(text)
		if !bad {
			continue
		}
		was, err := read(before, p)
		if err != nil {
			return err
		}
		_, already := jsonFinding(was)
		finding.New = !already
		addFinding(res, p, finding)
	}
	return nil
}

// jsonFinding is what is wrong with the text of a .json file. bad is false for JSON and
// for an empty file.
func jsonFinding(text string) (f validate.Finding, bad bool) {
	if strings.TrimSpace(text) == "" {
		return f, false
	}
	var raw json.RawMessage
	err := json.Unmarshal([]byte(text), &raw)
	if err == nil {
		return f, false
	}
	f = validate.Finding{
		Severity: validate.SeverityError, Code: codeInvalidJSON,
		Message: "Invalid JSON: " + err.Error(), Anchor: validate.Anchor{Kind: validate.AnchorFile},
	}
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		// Offset counts the bytes read, the wrong one among them.
		upTo := text[:min(max(int(syntax.Offset)-1, 0), len(text))]
		f.Line = strings.Count(upTo, "\n") + 1
		f.Column = utf8.RuneCountInString(upTo[strings.LastIndex(upTo, "\n")+1:]) + 1
		f.Message = fmt.Sprintf("Invalid JSON: line %d: %v", f.Line, err)
	}
	return f, true
}

// addFinding adds an error to the file at p, in the order validate.Validate gives them.
func addFinding(res *validate.Result, p string, f validate.Finding) {
	i, found := slices.BinarySearchFunc(res.Files, p, func(r validate.FileResult, p string) int { return strings.Compare(r.Path, p) })
	if !found {
		res.Files = slices.Insert(res.Files, i, validate.FileResult{Path: p})
	}
	res.Files[i].Findings = append(res.Files[i].Findings, f)
	res.Counts.Errors++
	if f.New {
		res.Counts.NewErrors++
	}
}

// dataRead is wiki.data.read: a short link to a data file or an attachment, published or
// in a draft, for somebody who follows a link to it and wants the file.
//
// Request: { path | link, from?, draft? }. A link is resolved as wiki.page resolves one.
// Answer: { path, name, file_id, url, expires_at }, or { path, missing: true }. A GET of
// url answers the bytes until expires_at, to whoever sends it and with no grant on
// Files, as wiki.image.read's does.
//
// **invariant:** only a path checkDownloadPath accepts is exported, so who may invoke this
// handler reaches the data files and attachments beside the pages, and nothing else of the
// repository or of Files.
//
// **Requires:** the git backend; an identity naming at least one group.
func (s *server) dataRead(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Path  string `json:"path"`
		Link  string `json:"link"`
		From  string `json:"from"`
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	file, draft := strings.TrimSpace(req.Path), strings.TrimSpace(req.Draft)
	if (file == "") == (strings.TrimSpace(req.Link) == "") {
		return nil, errors.New("wiki: send exactly one of path and link")
	}
	if file == "" {
		if from := strings.TrimSpace(req.From); from != "" {
			if err := checkRelPath(from); err != nil {
				return nil, err
			}
		}
		var err error
		if file, err = s.linkedData(ctx, draft, strings.TrimSpace(req.From), req.Link); err != nil {
			return nil, err
		}
	}
	if err := checkDownloadPath(file); err != nil {
		return nil, err
	}
	blobs, err := s.blobs()
	if err != nil {
		return nil, err
	}
	if s.files == nil {
		return nil, errors.New("wiki: a download requires file storage")
	}
	group, err := callerReadGroup(ctx)
	if err != nil {
		return nil, err
	}
	fileID, missing, err := blobs.Export(ctx, draft, file, group)
	if err != nil {
		return nil, err
	}
	if missing {
		return json.Marshal(struct {
			Path    string `json:"path"`
			Missing bool   `json:"missing"`
		}{file, true})
	}
	expires := time.Now().Add(imageLinkTTL)
	link, err := s.files.link(ctx, fileID, imageLinkTTL)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Path      string `json:"path"`
		Name      string `json:"name"`
		FileID    string `json:"file_id"`
		URL       string `json:"url"`
		ExpiresAt string `json:"expires_at"`
	}{file, path.Base(file), fileID, link, expires.UTC().Format(time.RFC3339)})
}
