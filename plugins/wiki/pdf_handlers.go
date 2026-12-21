package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"log"
	"path"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/brand"
	"example.com/omni-plugin-wiki/internal/frontmatter"
	"example.com/omni-plugin-wiki/internal/images"
	"example.com/omni-plugin-wiki/internal/manifest"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
	"go.yaml.in/yaml/v3"
)

// buildPDF is the function used to draw a document. It defaults to
// pdf.Build and is a package variable so tests can substitute a fake
// renderer.
var buildPDF = pdf.Build

var imageRefRE = regexp.MustCompile(`!\[[^\]]*\]\(([^)]+)\)`)

type pdfReply struct {
	FileID  string   `json:"file_id"`
	Name    string   `json:"name"`
	Pages   int      `json:"pages"`
	Bytes   int      `json:"bytes"`
	Partial bool     `json:"partial"`
	LeftOut []string `json:"left_out"`
}

type pdfOutlineEntry struct {
	Level int    `json:"level"`
	Title string `json:"title"`
	Path  string `json:"path"`
}

type pdfOutlineReply struct {
	Title          string            `json:"title"`
	PartialAllowed bool              `json:"partial_allowed"`
	Entries        []pdfOutlineEntry `json:"entries"`
}

func (s *server) pdf(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		GroupID string   `json:"group_id"`
		Path    string   `json:"path"`
		Folder  string   `json:"folder"`
		Guide   string   `json:"guide"`
		Draft   string   `json:"draft"`
		Exclude []string `json:"exclude"`
		Lang    string   `json:"lang"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	groupID := strings.TrimSpace(req.GroupID)
	if groupID == "" || !callerMayAccessPDF(ctx, groupID) {
		return nil, fmt.Errorf("wiki: page not found")
	}

	draft := strings.TrimSpace(req.Draft)
	modeCount := 0
	if strings.TrimSpace(req.Path) != "" {
		modeCount++
	}
	if strings.TrimSpace(req.Folder) != "" {
		modeCount++
	}
	if strings.TrimSpace(req.Guide) != "" {
		modeCount++
	}
	if modeCount != 1 {
		return nil, fmt.Errorf("wiki: page not found")
	}

	// Load the page set (default branch or a draft worktree).
	var pages map[string]*wikitree.Page
	var nodes []*wikitree.PageNode
	if draft == "" {
		if !s.isLoaded() {
			return nil, s.waitingErr()
		}
		s.mu.RLock()
		pages = s.pages
		nodes = s.root
		s.mu.RUnlock()
	} else {
		ps, err := s.buildWorktreePages(ctx, draft)
		if err != nil {
			return nil, err
		}
		pages = ps
		nodes = wikitree.BuildTree(pages)
	}

	scope := s.scope
	if scope.ContentDir == "" {
		scope.ContentDir = "content"
	}
	if scope.DefaultLanguage == "" {
		scope.DefaultLanguage = "en"
	}

	reader, err := s.pdfReader(draft)
	if err != nil {
		return nil, err
	}

	isPartialGuide := false
	var guideRaw []byte
	var guidePath string

	// Determine the document's language up front for brand confidentiality.
	docLang := strings.TrimSpace(req.Lang)

	var (
		doc       pdf.Document
		pdfPages  []pdf.Page
		leftOut   []string
		partial   bool
		title     string
		facts     []pdf.Fact
		signedAll [][]pdf.Signature
		_         = signedAll
	)

	switch {
	case strings.TrimSpace(req.Path) != "":
		pth, err := resolvePagePath("", req.Path)
		if err != nil {
			return nil, fmt.Errorf("wiki: page not found")
		}
		slug := strings.TrimSuffix(pth, ".md")
		p := pages[slug]
		if p == nil || p.Path != pth {
			return nil, fmt.Errorf("wiki: page not found")
		}
		if len(req.Exclude) > 0 {
			return nil, fmt.Errorf("wiki: exclude requires partial: true")
		}
		raw, err := reader.Read(ctx, pth)
		if err != nil {
			return nil, fmt.Errorf("wiki: page not found")
		}
		if docLang == "" {
			docLang = languageForPath(pth, scope)
		}
		t := p.Meta.Title
		if strings.TrimSpace(t) == "" {
			t = strings.TrimSuffix(path.Base(pth), ".md")
		}
		title = t
		markdown := string(p.Body)
		var signed []pdf.Signature
		if draft == "" {
			entries, _ := sign.ReadSigned(raw)
			signed = convertSigned(entries)
		}
		pg := pdf.Page{Level: 1, Title: title, Place: pth, Markdown: markdown, Signed: signed}
		pdfPages = []pdf.Page{pg}
		leftOut = []string{}
		facts = append(facts, factFromPage(p, signed)...)
		year := yearFromSigned(signed)
		if year == 0 {
			year = yearFromCommit(ctx, reader, pth, draft)
		}
		doc.Year = year
		doc.Pages = pdfPages
		doc.Images = collectImages(ctx, reader, pdfPages)
		footer := frontMatterString(raw, "footer")
		pb := toPDFBrand(s.brand, docLang)
		if footer != "" {
			pb.Confidential = footer
		}
		doc.Brand = pb
		doc.Title = title
		doc.Description = p.Meta.Description
		doc.Language = docLang
		doc.Draft = draft != ""
		doc.Facts = facts
		doc.Numbered = false

	case strings.TrimSpace(req.Folder) != "":
		folder := strings.TrimSpace(req.Folder)
		if len(req.Exclude) > 0 {
			return nil, fmt.Errorf("wiki: exclude requires partial: true")
		}
		entries := manifest.Folder(nodes, folder, pages)
		if entries == nil {
			return nil, fmt.Errorf("wiki: page not found")
		}
		if docLang == "" {
			docLang = scope.DefaultLanguage
		}
		signedByPlace := map[string][]pdf.Signature{}
		if draft == "" {
			for _, p := range pages {
				raw, err := reader.Read(ctx, p.Path)
				if err != nil {
					continue
				}
				es, _ := sign.ReadSigned(raw)
				signedByPlace[p.Path] = convertSigned(es)
			}
		}
		pdfPages, leftOut = pdf.Select(entries, nil)
		for i := range pdfPages {
			if draft == "" && pdfPages[i].Place != "" {
				if sigs, ok := signedByPlace[pdfPages[i].Place]; ok {
					pdfPages[i].Signed = sigs
				}
			}
		}
		// title from folder node
		title = folder
		if node := findFolderNode(nodes, folder); node != nil && strings.TrimSpace(node.Title) != "" {
			title = node.Title
		}
		// year from latest signed
		year := 0
		var latest string
		for _, sigs := range signedByPlace {
			if d := latestSigned(sigs); d != "" {
				if latest == "" || parseTime(d).After(parseTime(latest)) {
					latest = d
				}
			}
		}
		if latest != "" {
			year = parseYear(latest)
		}
		if year == 0 {
			// best effort: use first page commit
			for _, p := range pages {
				if d := commitDate(ctx, reader, p.Path, draft); d != "" {
					year = parseYear(d)
					if year != 0 {
						break
					}
				}
			}
		}
		facts = []pdf.Fact{}
		doc.Title = title
		doc.Pages = pdfPages
		doc.Images = collectImages(ctx, reader, pdfPages)
		pb := toPDFBrand(s.brand, docLang)
		doc.Brand = pb
		doc.Language = docLang
		doc.Draft = draft != ""
		doc.Facts = facts
		doc.Year = year
		doc.Numbered = false

	case strings.TrimSpace(req.Guide) != "":
		guidePath, err = resolvePagePath("", req.Guide)
		if err != nil {
			return nil, fmt.Errorf("wiki: page not found")
		}
		slug := strings.TrimSuffix(guidePath, ".md")
		p := pages[slug]
		if p == nil || p.Path != guidePath {
			return nil, fmt.Errorf("wiki: page not found")
		}
		guideRaw, err = reader.Read(ctx, guidePath)
		if err != nil {
			return nil, fmt.Errorf("wiki: page not found")
		}
		isPartialGuide = isPartialFrontMatter(guideRaw)
		if len(req.Exclude) > 0 && !isPartialGuide {
			return nil, fmt.Errorf("wiki: exclude requires partial: true")
		}
		if docLang == "" {
			docLang = languageForPath(guidePath, scope)
		}
		// list files in the guide's language folder
		langFolder := languageFolder(scope, docLang)
		fileList := []string{}
		for _, pg := range pages {
			if rel, ok := strings.CutPrefix(pg.Path, langFolder+"/"); ok {
				fileList = append(fileList, rel)
			}
		}
		sort.Strings(fileList)

		m, _ := manifest.Parse([]byte(p.Body))
		entries, _ := m.Resolve(docLang, fileList)

		pagesByPlace := map[string]*wikitree.Page{}
		for _, pg := range pages {
			if rel, ok := strings.CutPrefix(pg.Path, langFolder+"/"); ok {
				pagesByPlace[rel] = pg
			}
		}
		for i := range entries {
			if entries[i].Place != "" {
				if pg, ok := pagesByPlace[entries[i].Place]; ok {
					entries[i].Markdown = string(pg.Body)
					if strings.TrimSpace(entries[i].Title) == "" {
						entries[i].Title = pg.Meta.Title
					}
				}
			}
			if entries[i].Section != "" && entries[i].Intro != "" {
				if pg, ok := pagesByPlace[entries[i].Intro]; ok {
					entries[i].Markdown = string(pg.Body)
					if strings.TrimSpace(entries[i].Title) == "" {
						entries[i].Title = pg.Meta.Title
					}
				}
			}
		}

		signedByPlace := map[string][]pdf.Signature{}
		if draft == "" {
			for _, pg := range pages {
				if rel, ok := strings.CutPrefix(pg.Path, langFolder+"/"); ok {
					rawp, err := reader.Read(ctx, pg.Path)
					if err != nil {
						continue
					}
					es, _ := sign.ReadSigned(rawp)
					signedByPlace[rel] = convertSigned(es)
				}
			}
		}

		partial = len(req.Exclude) > 0
		pdfPages, leftOut = pdf.Select(entries, req.Exclude)
		for i := range pdfPages {
			if draft == "" && pdfPages[i].Place != "" {
				if sigs, ok := signedByPlace[pdfPages[i].Place]; ok {
					pdfPages[i].Signed = sigs
				}
			}
		}

		title = p.Meta.Title
		if strings.TrimSpace(title) == "" {
			title = strings.TrimSuffix(path.Base(guidePath), ".md")
		}
		var guideSigned []pdf.Signature
		if draft == "" {
			es, _ := sign.ReadSigned(guideRaw)
			guideSigned = convertSigned(es)
		}
		facts = append(facts, factFromPage(p, guideSigned)...)
		year := yearFromSigned(guideSigned)
		if year == 0 {
			year = yearFromCommit(ctx, reader, guidePath, draft)
		}
		// if no signed on guide, try latest among pages
		if year == 0 {
			var latest string
			for _, sigs := range signedByPlace {
				if d := latestSigned(sigs); d != "" {
					if latest == "" || parseTime(d).After(parseTime(latest)) {
						latest = d
					}
				}
			}
			if latest != "" {
				year = parseYear(latest)
			}
		}
		footer := frontMatterString(guideRaw, "footer")
		pb := toPDFBrand(s.brand, docLang)
		if footer != "" {
			pb.Confidential = footer
		}
		doc.Title = title
		doc.Description = p.Meta.Description
		doc.Language = docLang
		doc.Brand = pb
		doc.Draft = draft != ""
		doc.Facts = facts
		doc.Year = year
		doc.Pages = pdfPages
		doc.Images = collectImages(ctx, reader, pdfPages)
		doc.Numbered = false
		if partial {
			doc.Stamp = "Generated " + time.Now().Format("2006-01-02 15:04:05")
		}
	}

	// Ensure leftOut non-nil.
	if leftOut == nil {
		leftOut = []string{}
	}

	// Draw/store.
	var pdfBytes []byte
	var fileID string
	var name string
	if partial {
		b, err := buildPDF(doc)
		if err != nil {
			log.Printf("wiki: build pdf: %v", err)
			return nil, fmt.Errorf("wiki: build pdf")
		}
		pdfBytes = b
	} else {
		// commit for storage key
		commit := ""
		if draft != "" {
			if st, err := s.draftSource(draft); err == nil {
				if h, err := st.Head(ctx); err == nil {
					commit = h
				}
			}
		} else {
			if h, err := s.src.Head(ctx); err == nil {
				commit = h
			}
		}
		if commit == "" {
			commit = contentHash(pages)
		}
		pagePathList := make([]string, 0, len(pdfPages))
		for _, pg := range pdfPages {
			pagePathList = append(pagePathList, pg.Place)
		}
		brandHash := s.brand.Hash()
		buildVersion, buildSum := buildInfo()
		filename := storageName(commit, draft, pagePathList, req.Exclude, docLang, brandHash, buildVersion, buildSum)

		// lookup
		if s.pdfs != nil {
			if id, ok, err := s.pdfs.findPDF(ctx, groupID, filename); err == nil && ok {
				fileID = id
			} else if err != nil {
				log.Printf("wiki: find pdf: %v", err)
				return nil, fmt.Errorf("wiki: pdf storage")
			}
		}
		if fileID == "" {
			b, err := buildPDF(doc)
			if err != nil {
				log.Printf("wiki: build pdf: %v", err)
				return nil, fmt.Errorf("wiki: build pdf")
			}
			pdfBytes = b
			if s.pdfs == nil {
				return nil, fmt.Errorf("wiki: pdf storage")
			}
			id, err := s.pdfs.storePDF(ctx, groupID, filename, pdfBytes)
			if err != nil {
				log.Printf("wiki: store pdf: %v", err)
				return nil, fmt.Errorf("wiki: pdf storage")
			}
			fileID = id
		}
		name = filename
	}

	bytesCount := len(pdfBytes)
	if bytesCount == 0 && fileID != "" && s.files != nil {
		if meta, err := s.files.meta(ctx, fileID); err == nil {
			bytesCount = int(meta.size)
		}
	}

	return json.Marshal(pdfReply{
		FileID:  fileID,
		Name:    name,
		Pages:   len(pdfPages),
		Bytes:   bytesCount,
		Partial: partial,
		LeftOut: leftOut,
	})
}

func (s *server) pdfOutline(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Folder string `json:"folder"`
		Guide  string `json:"guide"`
		Draft  string `json:"draft"`
		Lang   string `json:"lang"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	modeCount := 0
	if strings.TrimSpace(req.Folder) != "" {
		modeCount++
	}
	if strings.TrimSpace(req.Guide) != "" {
		modeCount++
	}
	if modeCount != 1 {
		return nil, fmt.Errorf("wiki: page not found")
	}

	draft := strings.TrimSpace(req.Draft)
	var pages map[string]*wikitree.Page
	var nodes []*wikitree.PageNode
	if draft == "" {
		if !s.isLoaded() {
			return nil, s.waitingErr()
		}
		s.mu.RLock()
		pages = s.pages
		nodes = s.root
		s.mu.RUnlock()
	} else {
		ps, err := s.buildWorktreePages(ctx, draft)
		if err != nil {
			return nil, err
		}
		pages = ps
		nodes = wikitree.BuildTree(pages)
	}

	scope := s.scope
	if scope.ContentDir == "" {
		scope.ContentDir = "content"
	}
	if scope.DefaultLanguage == "" {
		scope.DefaultLanguage = "en"
	}

	reader, err := s.pdfReader(draft)
	if err != nil {
		return nil, err
	}

	if strings.TrimSpace(req.Folder) != "" {
		folder := strings.TrimSpace(req.Folder)
		entries := manifest.Folder(nodes, folder, pages)
		if entries == nil {
			return nil, fmt.Errorf("wiki: page not found")
		}
		title := folder
		if node := findFolderNode(nodes, folder); node != nil && strings.TrimSpace(node.Title) != "" {
			title = node.Title
		}
		outEntries := make([]pdfOutlineEntry, 0, len(entries))
		for _, e := range entries {
			t := e.Title
			if t == "" {
				t = e.Section
			}
			pth := e.Place
			if pth == "" {
				pth = e.Intro
			}
			outEntries = append(outEntries, pdfOutlineEntry{Level: e.Level, Title: t, Path: pth})
		}
		return json.Marshal(pdfOutlineReply{Title: title, PartialAllowed: false, Entries: outEntries})
	}

	guidePath, err := resolvePagePath("", req.Guide)
	if err != nil {
		return nil, fmt.Errorf("wiki: page not found")
	}
	slug := strings.TrimSuffix(guidePath, ".md")
	p := pages[slug]
	if p == nil || p.Path != guidePath {
		return nil, fmt.Errorf("wiki: page not found")
	}
	raw, err := reader.Read(ctx, guidePath)
	if err != nil {
		return nil, fmt.Errorf("wiki: page not found")
	}
	docLang := strings.TrimSpace(req.Lang)
	if docLang == "" {
		docLang = languageForPath(guidePath, scope)
	}
	partialAllowed := isPartialFrontMatter(raw)

	langFolder := languageFolder(scope, docLang)
	fileList := []string{}
	for _, pg := range pages {
		if _, ok := strings.CutPrefix(pg.Path, langFolder+"/"); ok {
			fileList = append(fileList, strings.TrimPrefix(pg.Path, langFolder+"/"))
		}
	}
	sort.Strings(fileList)

	m, _ := manifest.Parse([]byte(p.Body))
	entries, _ := m.Resolve(docLang, fileList)

	// page title lookup
	titleByPlace := map[string]string{}
	for _, pg := range pages {
		t := pg.Meta.Title
		if strings.TrimSpace(t) == "" {
			t = strings.TrimSuffix(path.Base(pg.Path), ".md")
		}
		titleByPlace[pg.Path] = t
	}

	outEntries := make([]pdfOutlineEntry, 0, len(entries))
	for _, e := range entries {
		if e.Section != "" {
			t := e.Section
			pth := e.Intro
			outEntries = append(outEntries, pdfOutlineEntry{Level: e.Level, Title: t, Path: pth})
			continue
		}
		t := e.Title
		if t == "" {
			t = titleByPlace[e.Place]
		}
		outEntries = append(outEntries, pdfOutlineEntry{Level: e.Level, Title: t, Path: e.Place})
	}

	title := p.Meta.Title
	if strings.TrimSpace(title) == "" {
		title = strings.TrimSuffix(path.Base(guidePath), ".md")
	}
	return json.Marshal(pdfOutlineReply{Title: title, PartialAllowed: partialAllowed, Entries: outEntries})
}

func (s *server) pdfReader(draft string) (interface {
	Read(context.Context, string) ([]byte, error)
}, error) {
	if draft == "" {
		return s.src, nil
	}
	st, err := s.draftSource(draft)
	if err != nil {
		return nil, err
	}
	return st, nil
}

func callerMayAccessPDF(ctx context.Context, groupID string) bool {
	id, ok := plugin.IdentityFromContext(ctx)
	if ok && (id.Kind == "plugin" || id.Kind == plugin.KindServer) {
		return true
	}
	if ok {
		for _, g := range id.GroupIDs {
			if g == groupID {
				return true
			}
		}
	}
	return false
}

func convertSigned(entries []sign.SignedEntry) []pdf.Signature {
	out := make([]pdf.Signature, 0, len(entries))
	for _, e := range entries {
		out = append(out, pdf.Signature{
			Name:    e.Name,
			Title:   e.Title,
			Meaning: e.Meaning,
			Date:    e.SignedAt,
		})
	}
	return out
}

func factFromPage(p *wikitree.Page, signed []pdf.Signature) []pdf.Fact {
	var facts []pdf.Fact
	if v := strings.TrimSpace(p.Meta.Version); v != "" {
		facts = append(facts, pdf.Fact{Label: "Version", Value: v})
	}
	if d := latestSigned(signed); d != "" {
		facts = append(facts, pdf.Fact{Label: "Approved", Value: d})
	}
	if o := strings.TrimSpace(p.Meta.Owner); o != "" {
		facts = append(facts, pdf.Fact{Label: "Owner", Value: o})
	}
	return facts
}

func latestSigned(sigs []pdf.Signature) string {
	var best string
	for _, sig := range sigs {
		if sig.Date == "" {
			continue
		}
		if best == "" || parseTime(sig.Date).After(parseTime(best)) {
			best = sig.Date
		}
	}
	return best
}

func parseTime(s string) time.Time {
	for _, layout := range []string{time.RFC3339, "2006-01-02", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, strings.TrimSpace(s)); err == nil {
			return t
		}
	}
	return time.Time{}
}

func parseYear(s string) int {
	t := parseTime(s)
	if t.IsZero() {
		return 0
	}
	return t.Year()
}

func yearFromSigned(signed []pdf.Signature) int {
	if d := latestSigned(signed); d != "" {
		return parseYear(d)
	}
	return 0
}

func yearFromCommit(ctx context.Context, reader interface {
	Read(context.Context, string) ([]byte, error)
}, pth, draft string) int {
	// reader may implement History
	type hist interface {
		History(context.Context, string, string, int) ([]backend.HistoryEntry, error)
	}
	if h, ok := reader.(hist); ok {
		entries, err := h.History(ctx, draft, pth, 1)
		if err == nil && len(entries) > 0 {
			return parseYear(entries[0].Date)
		}
	}
	return 0
}

func commitDate(ctx context.Context, reader interface {
	Read(context.Context, string) ([]byte, error)
}, pth, draft string) string {
	type hist interface {
		History(context.Context, string, string, int) ([]backend.HistoryEntry, error)
	}
	if h, ok := reader.(hist); ok {
		entries, err := h.History(ctx, draft, pth, 1)
		if err == nil && len(entries) > 0 {
			return entries[0].Date
		}
	}
	return ""
}

func languageForPath(pth string, scope sign.Scope) string {
	parts := strings.Split(strings.Trim(pth, "/"), "/")
	// if path is under contentDir, the segment after it is the language
	if scope.ContentDir != "" && scope.ContentDir != "." {
		cd := strings.Trim(scope.ContentDir, "/")
		for i := 0; i+1 < len(parts); i++ {
			if parts[i] == cd {
				return parts[i+1]
			}
		}
	}
	if scope.DefaultLanguage != "" {
		return scope.DefaultLanguage
	}
	return "en"
}

func languageFolder(scope sign.Scope, lang string) string {
	base := strings.Trim(scope.ContentDir, "/")
	if base == "" || base == "." {
		return lang
	}
	return base + "/" + lang
}

func isPartialFrontMatter(raw []byte) bool {
	parts, ok := frontmatter.Split(raw)
	if !ok {
		return false
	}
	inner := strings.TrimSuffix(parts.Block, "\n")
	lines := strings.Split(inner, "\n")
	if len(lines) < 2 {
		return false
	}
	text := strings.Join(lines[1:len(lines)-1], "\n")
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return false
	}
	v, ok := doc["partial"]
	if !ok {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

func frontMatterString(raw []byte, key string) string {
	parts, ok := frontmatter.Split(raw)
	if !ok {
		return ""
	}
	inner := strings.TrimSuffix(parts.Block, "\n")
	lines := strings.Split(inner, "\n")
	if len(lines) < 2 {
		return ""
	}
	text := strings.Join(lines[1:len(lines)-1], "\n")
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return ""
	}
	v, ok := doc[key]
	if !ok {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	default:
		return fmt.Sprintf("%v", val)
	}
}

func toPDFBrand(b brand.Brand, lang string) pdf.Brand {
	out := pdf.Brand{
		Name:         b.Name,
		LegalName:    b.LegalName,
		Website:      b.Website,
		Confidential: b.Confidential(lang),
		Cover:        b.Cover,
		Accent:       b.Accent,
	}
	if b.Logo != nil {
		var buf bytes.Buffer
		if err := png.Encode(&buf, b.Logo); err == nil {
			out.Logo = buf.Bytes()
		}
	}
	if b.Mark != nil {
		var buf bytes.Buffer
		if err := png.Encode(&buf, b.Mark); err == nil {
			out.Mark = buf.Bytes()
		}
	}
	return out
}

func collectImages(ctx context.Context, reader interface {
	Read(context.Context, string) ([]byte, error)
}, pages []pdf.Page) map[string][]byte {
	out := map[string][]byte{}
	seen := map[string]bool{}
	for _, pg := range pages {
		for _, ref := range imageRefs(pg.Markdown) {
			if seen[ref] {
				continue
			}
			seen[ref] = true
			resolved, err := images.ResolveRef(pg.Place, ref)
			if err != nil {
				continue
			}
			data, err := reader.Read(ctx, resolved)
			if err != nil {
				continue
			}
			out[ref] = data
		}
	}
	return out
}

func imageRefs(md string) []string {
	matches := imageRefRE.FindAllStringSubmatch(md, -1)
	out := make([]string, 0, len(matches))
	seen := map[string]bool{}
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		ref := strings.TrimSpace(m[1])
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	return out
}

func storageName(commit, draft string, pagePaths, excludes []string, lang, brandHash, buildVersion, buildSum string) string {
	h := sha256.New()
	write := func(s string) {
		io.WriteString(h, s)
		h.Write([]byte{0})
	}
	write(commit)
	write(draft)
	for _, p := range pagePaths {
		write(p)
	}
	for _, x := range excludes {
		write(x)
	}
	write(lang)
	write(brandHash)
	write(buildVersion)
	write(buildSum)
	return hex.EncodeToString(h.Sum(nil)) + ".pdf"
}

func contentHash(pages map[string]*wikitree.Page) string {
	h := sha256.New()
	paths := make([]string, 0, len(pages))
	for _, p := range pages {
		paths = append(paths, p.Path)
	}
	sort.Strings(paths)
	for _, pth := range paths {
		io.WriteString(h, pth)
		h.Write([]byte{0})
		// find page
		for _, pg := range pages {
			if pg.Path == pth {
				io.WriteString(h, pg.Version)
				break
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func findFolderNode(nodes []*wikitree.PageNode, slug string) *wikitree.PageNode {
	for _, n := range nodes {
		if folderDirNode(n) == slug {
			return n
		}
		if found := findFolderNode(n.Children, slug); found != nil {
			return found
		}
	}
	return nil
}

func folderDirNode(n *wikitree.PageNode) string {
	// mirror manifest.folderDir minimally: trim index slug
	s := n.Slug
	if d, ok := trimIndexSlugLocal(s); ok {
		return d
	}
	for _, c := range n.Children {
		if c.Slug != "" {
			if parent := path.Dir(c.Slug); parent != "." {
				return parent
			}
			return ""
		}
	}
	return ""
}

func trimIndexSlugLocal(slug string) (string, bool) {
	if slug == "index" || slug == "_index" {
		return "", true
	}
	switch {
	case strings.HasSuffix(slug, "/index"):
		return strings.TrimSuffix(slug, "/index"), true
	case strings.HasSuffix(slug, "/_index"):
		return strings.TrimSuffix(slug, "/_index"), true
	}
	return "", false
}

func buildInfo() (string, string) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "", ""
	}
	return info.Main.Version, info.Main.Sum
}
