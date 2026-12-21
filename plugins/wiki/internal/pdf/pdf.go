// Package pdf draws wiki pages as a branded PDF book.
//
// The package knows nothing of git, drafts or omni: a caller builds a
// Document from whatever source it has and asks Build to render it in
// this process, or Render to render it in a child process.
package pdf

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ricochet2200/glimmer/core"
	"github.com/ricochet2200/glimmer/editors"
	"github.com/ricochet2200/glimmer/print"
	"github.com/ricochet2200/glimmer/print/book"
	"github.com/ricochet2200/glimmer/render"
	"github.com/ricochet2200/glimmer/theme"
	"github.com/ricochet2200/glimmer/themes"
)

// Fact is one labelled line of the cover.
type Fact struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// Signature is one signature recorded on a page.
type Signature struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Meaning string `json:"meaning"`
	Date    string `json:"date"`
}

// Brand is whose document it is.
type Brand struct {
	Name         string     `json:"name"`
	LegalName    string     `json:"legal_name"`
	Website      string     `json:"website"`
	Confidential string     `json:"confidential"`
	Logo         []byte     `json:"logo"`
	Mark         []byte     `json:"mark"`
	Cover        color.RGBA `json:"cover"`
	Accent       color.RGBA `json:"accent"`
}

// Page is one page of the document.
type Page struct {
	Level    int         `json:"level"`
	Title    string      `json:"title"`
	Place    string      `json:"place"`
	Markdown string      `json:"markdown"`
	Signed   []Signature `json:"signed"`
	NewSheet bool        `json:"new_sheet"`
}

// Document is everything Build needs to draw.
type Document struct {
	Title       string            `json:"title"`
	Description string            `json:"description"`
	Language    string            `json:"language"`
	Brand       Brand             `json:"brand"`
	Year        any               `json:"year"`
	Facts       []Fact            `json:"facts"`
	Draft       bool              `json:"draft"`
	Stamp       string            `json:"stamp"`
	Numbered    bool              `json:"numbered"`
	Pages       []Page            `json:"pages"`
	Images      map[string][]byte `json:"images"`
}

// encodedImage wraps encoded picture bytes and decodes them only when
// pixels are asked for.
type encodedImage struct {
	data []byte

	mu        sync.Mutex
	decoded   bool
	img       image.Image
	decodeErr error
}

func newEncodedImage(data []byte) image.Image {
	if len(data) == 0 {
		return nil
	}
	return &encodedImage{data: data}
}

func (e *encodedImage) EncodedData() []byte { return e.data }

func (e *encodedImage) decode() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.decoded {
		return
	}
	e.decoded = true
	if len(e.data) == 0 {
		return
	}
	img, _, err := image.Decode(bytes.NewReader(e.data))
	if err != nil {
		e.decodeErr = err
		return
	}
	e.img = img
}

func (e *encodedImage) Bounds() image.Rectangle {
	e.decode()
	if e.img == nil {
		return image.Rectangle{}
	}
	return e.img.Bounds()
}

func (e *encodedImage) ColorModel() color.Model {
	e.decode()
	if e.img == nil {
		return color.RGBAModel
	}
	return e.img.ColorModel()
}

func (e *encodedImage) At(x, y int) color.Color {
	e.decode()
	if e.img == nil {
		return color.Transparent
	}
	return e.img.At(x, y)
}

// renderSem serialises child processes: only one at a time.
var renderSem = make(chan struct{}, 1)

// Build draws doc as a PDF in this process.
func Build(doc Document) ([]byte, error) {
	render.SetUIScale(themes.PrintScale)
	theme.SetTheme(themes.Paper(themes.LightTokens()))

	lang := wordsFor(doc.Language)

	brand := book.Brand{
		Name:         doc.Brand.Name,
		LegalName:    doc.Brand.LegalName,
		Website:      doc.Brand.Website,
		Confidential: doc.Brand.Confidential,
		Logo:         newEncodedImage(doc.Brand.Logo),
		Mark:         newEncodedImage(doc.Brand.Mark),
		Cover:        doc.Brand.Cover,
		Accent:       doc.Brand.Accent,
	}

	facts := make([]book.Fact, 0, len(doc.Facts)+1)
	for _, f := range doc.Facts {
		facts = append(facts, book.Fact{Label: f.Label, Value: f.Value})
	}
	if doc.Stamp != "" {
		facts = append(facts, book.Fact{Label: "", Value: doc.Stamp})
	}

	pagePlaces := map[string]string{}
	for _, pg := range doc.Pages {
		if pg.Place != "" {
			pagePlaces[pg.Place] = pg.Place
		}
		if pg.Title != "" {
			pagePlaces[pg.Title] = pg.Place
		}
	}

	flavor := editors.MarkdownFlavor{
		OnLoadImage: func(url string) image.Image {
			if b, ok := doc.Images[url]; ok {
				return newEncodedImage(b)
			}
			return nil
		},
	}

	var allPages []core.Widget
	var contents []book.Entry

	for _, pg := range doc.Pages {
		titleLevel := pg.Level
		if titleLevel < 1 {
			titleLevel = 1
		}
		if titleLevel > 6 {
			titleLevel = 6
		}

		d := flavor.Parse(pg.Markdown)

		// Drop a first heading that repeats the title.
		if len(d.Children()) > 0 {
			if p, ok := d.Children()[0].(*editors.ParagraphNode); ok {
				if hl, _ := p.Attr("headerLevel").(int); hl > 0 {
					if normalizeText(paragraphText(p)) == normalizeText(pg.Title) {
						d.RemoveChildAt(0)
					}
				}
			}
		}

		shiftHeadings(d, titleLevel)

		titlePara := editors.NewParagraphNode()
		titlePara.SetAttr("headerLevel", titleLevel)
		titlePara.AppendChild(editors.NewTextRunNode(pg.Title))
		d.InsertChildAt(0, titlePara)

		place := pg.Place
		opts := editors.PrintOptions{
			Name:         pg.Place,
			NewPage:      pg.NewSheet,
			OutlineLevel: 1,
			Callouts:     lang.Callouts,
			Link: func(href string) (string, string) {
				t := core.ClassifyLink(href)
				if t.Kind == core.LinkExternal {
					return href, ""
				}
				if t.Kind == core.LinkAnchor {
					frag := anchorFragment(href)
					if frag == "" {
						return "", ""
					}
					return "", place + "#" + slugifyHeading(frag)
				}
				base := href
				frag := ""
				if i := strings.Index(href, "#"); i >= 0 {
					base = href[:i]
					frag = href[i:]
				}
				if targetPlace, ok := pagePlaces[strings.TrimSpace(base)]; ok {
					if frag != "" {
						f := strings.TrimPrefix(frag, "#")
						if f != "" {
							return "", targetPlace + "#" + slugifyHeading(f)
						}
					}
					return "", targetPlace
				}
				return "", ""
			},
		}

		blocks := editors.PrintBlocks(d, flavor, opts)

		if len(pg.Signed) > 0 && !doc.Draft {
			sigMD := buildSignatureMarkdown(pg, lang, titleLevel+1)
			sigDoc := flavor.Parse(sigMD)
			sigBlocks := editors.PrintBlocks(sigDoc, flavor, editors.PrintOptions{
				Name:         "",
				NewPage:      false,
				OutlineLevel: 0,
				Callouts:     lang.Callouts,
				Link:         opts.Link,
			})
			blocks = append(blocks, sigBlocks...)
		}

		allPages = append(allPages, blocks...)

		for _, h := range editors.PrintOutline(d, pg.Place) {
			contents = append(contents, book.Entry{Level: h.Level, Title: h.Title, Place: h.Place})
		}
	}

	year := yearString(doc.Year)

	note := ""
	if doc.Draft {
		note = lang.Draft
	}

	bk := book.Book{
		Title:       doc.Title,
		Description: doc.Description,
		Brand:       brand,
		Facts:       facts,
		Year:        year,
		Note:        note,
		Contents:    contents,
		Numbered:    doc.Numbered,
		Pages:       allPages,
		Words: book.Words{
			Contents: lang.Contents,
			Page:     lang.Page,
			Legal:    lang.Legal,
		},
	}

	letter, k := print.Letter(), themes.PrintScale
	spec := print.PageSpec{
		PageW:  letter.PageW * k,
		PageH:  letter.PageH * k,
		DPI:    themes.PrintDPI,
		Margin: render.Box{Left: 64 * k, Right: 64 * k, Top: 40 * k, Bottom: 36 * k},
	}

	pdfDoc, err := bk.Render(spec)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := print.WriteVectorPDF(&buf, pdfDoc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Render runs Build in a child process.
func Render(ctx context.Context, doc Document) ([]byte, error) {
	select {
	case renderSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-renderSem }()

	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	data, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	if len(data) > 256*1024*1024 {
		return nil, fmt.Errorf("pdf: input exceeds 256 MiB")
	}

	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, exe, "render-pdf")
	cmd.Env = []string{}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		stdin.Write(data)
		stdin.Close()
	}()
	out, err := io.ReadAll(stdout)
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if waitErr != nil {
		return nil, fmt.Errorf("pdf: render failed: %v: %s", waitErr, stderr.String())
	}
	return out, nil
}

// --- helpers ---

func normalizeText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func paragraphText(p *editors.ParagraphNode) string {
	var b strings.Builder
	for _, c := range p.Children() {
		b.WriteString(c.Text())
	}
	return b.String()
}

func shiftHeadings(n editors.Node, by int) {
	if p, ok := n.(*editors.ParagraphNode); ok {
		if hl, ok := p.Attr("headerLevel").(int); ok && hl > 0 {
			nl := hl + by
			if nl > 6 {
				nl = 6
			}
			if nl < 1 {
				nl = 1
			}
			p.SetAttr("headerLevel", nl)
		}
	}
	for _, c := range n.Children() {
		shiftHeadings(c, by)
	}
}

func anchorFragment(s string) string {
	frag := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "#"))
	if frag == "" {
		return ""
	}
	// url unescape best effort
	return frag
}

func slugifyHeading(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r == ' ':
			b.WriteByte('-')
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			// keep unicode letters/digits
			if (r >= 'a' && r <= 'z') == false {
				// fall through handled below
			}
		}
	}
	// redo with unicode awareness
	var b2 strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r == ' ':
			b2.WriteByte('-')
		case isLetterOrDigit(r) || r == '-' || r == '_':
			b2.WriteRune(r)
		}
	}
	return b2.String()
}

func isLetterOrDigit(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
		(r >= 'A' && r <= 'Z')
}

func yearString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case int:
		return strconv.Itoa(t)
	case int8:
		return strconv.Itoa(int(t))
	case int16:
		return strconv.Itoa(int(t))
	case int32:
		return strconv.Itoa(int(t))
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.Itoa(int(t))
	case float32:
		return strconv.Itoa(int(t))
	case string:
		return t
	default:
		return fmt.Sprintf("%v", t)
	}
}

func buildSignatureMarkdown(pg Page, lang langWords, level int) string {
	if level < 1 {
		level = 1
	}
	if level > 6 {
		level = 6
	}
	cols := []string{lang.SigName, lang.SigTitle, lang.SigMeaning, lang.SigDate}
	var b strings.Builder
	b.WriteString("\n\n")
	b.WriteString(strings.Repeat("#", level))
	b.WriteString(" ")
	b.WriteString(lang.SignatureHeading)
	b.WriteString("\n\n")
	b.WriteString("| " + strings.Join(cols, " | ") + " |\n")
	sep := make([]string, len(cols))
	for i := range sep {
		sep[i] = "---"
	}
	b.WriteString("| " + strings.Join(sep, " | ") + " |\n")
	for _, s := range pg.Signed {
		cells := []string{escapeCell(s.Name), escapeCell(s.Title), escapeCell(s.Meaning), escapeCell(s.Date)}
		b.WriteString("| " + strings.Join(cells, " | ") + " |\n")
	}
	return b.String()
}

func escapeCell(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", "\\|")
	return s
}

// ensure imports used
