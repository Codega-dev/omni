// Package pdf draws wiki pages as a branded PDF book.
//
// The package knows nothing of git, drafts or omni: a caller builds a
// Document from whatever source it has and asks Render to draw it in a child
// process, or Build to draw it in this one.
//
// **invariant:** the package never reads the clock, a file or the network on
// behalf of a document. The year, the dates and every picture come from the
// Document, so equal Documents give equal bytes.
package pdf

import (
	"bytes"
	"image/color"
	"strconv"
	"strings"
	"sync"

	"github.com/ricochet2200/glimmer/canvas"
	"github.com/ricochet2200/glimmer/core"
	"github.com/ricochet2200/glimmer/editors"
	"github.com/ricochet2200/glimmer/print"
	"github.com/ricochet2200/glimmer/print/book"
	"github.com/ricochet2200/glimmer/render"
	"github.com/ricochet2200/glimmer/theme"
	"github.com/ricochet2200/glimmer/themes"
)

// contentsDepth is the deepest heading level listed in the contents of a document of one
// page. One of several lists its sections and pages, all of them, and no headings in
// pages: a reader looks for a page, and a long list hides it.
const contentsDepth = 2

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

// Brand is whose document it is. Every field is optional.
type Brand struct {
	Name         string `json:"name"`
	LegalName    string `json:"legal_name"`
	Website      string `json:"website"`
	Confidential string `json:"confidential"`
	// Logo and Mark are picture files (PNG, JPEG or GIF).
	Logo   []byte     `json:"logo"`
	Mark   []byte     `json:"mark"`
	Cover  color.RGBA `json:"cover"`
	Accent color.RGBA `json:"accent"`
}

// Page is one page of the document.
type Page struct {
	// Level is the depth of the page's title heading, 1 to 6.
	Level int    `json:"level"`
	Title string `json:"title"`
	// Place is the page's path as links address it, such as
	// "guides/boarding.md". Relative links on the page resolve from it.
	Place string `json:"place"`
	// Markdown is the page's text with its front matter already removed.
	Markdown string      `json:"markdown"`
	Signed   []Signature `json:"signed"`
	// NewSheet starts the page on a fresh sheet.
	NewSheet bool `json:"new_sheet"`
}

// Document is everything Build needs to draw.
type Document struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	// Language picks the words the document adds: en, de, fr, es, it or pt.
	// Any other value uses English.
	Language string `json:"language"`
	Brand    Brand  `json:"brand"`
	// Year is the year of the legal line.
	Year  int    `json:"year"`
	Facts []Fact `json:"facts"`
	// Draft leaves the signature tables out and marks every sheet as a draft.
	Draft bool `json:"draft"`
	// Stamp, when set, is printed with the facts on the cover.
	Stamp string `json:"stamp"`
	// Numbered numbers the top-level sections.
	Numbered bool   `json:"numbered"`
	Pages    []Page `json:"pages"`
	// Deck, when set, is the SlideScript text of a deck of slides, which is all
	// that is drawn: a 16:9 sheet for each slide, in place of the cover and Pages.
	Deck string `json:"deck,omitempty"`
	// Images holds every picture the pages or slides show, by the address
	// written in the markdown.
	Images map[string][]byte `json:"images"`
}

// buildMu guards the theme and the UI scale, which are global in a process.
var buildMu sync.Mutex

// Build draws doc as a PDF in this process: on Letter sheets, or a deck on 16:9
// ones.
//
// It sets glimmer's global theme and UI scale and leaves them set, so a
// process that draws a screen calls Render instead.
//
// **Ensures:** equal Documents give equal bytes. A picture that is missing or
// cannot be read prints its alternative text.
func Build(doc Document) ([]byte, error) {
	buildMu.Lock()
	defer buildMu.Unlock()

	// Paper is built at the current UI scale, so the scale is set first.
	render.SetUIScale(themes.PrintScale)
	theme.SetTheme(themes.Paper(themes.LightTokens()))

	lang := wordsFor(doc.Language)
	pictures := newPictures(doc.Images)
	if doc.Deck != "" {
		return buildDeck(doc, pictures)
	}
	flavor := editors.MarkdownFlavor{OnLoadImage: pictures.load}

	// Every page is prepared before any is drawn: a link may lead to a heading
	// of a later page.
	pages := make([]preparedPage, len(doc.Pages))
	links := newLinkIndex(doc.Pages)
	var contents []book.Entry
	for i, pg := range doc.Pages {
		p := preparePage(flavor, pictures, pg, i)
		pages[i] = p
		for j, h := range editors.PrintOutline(p.root, p.name) {
			links.addHeading(h.Place)
			if len(doc.Pages) == 1 && h.Level <= contentsDepth || len(doc.Pages) > 1 && j == 0 {
				contents = append(contents, book.Entry{Level: h.Level, Title: h.Title, Place: h.Place})
			}
		}
	}

	var blocks []core.Widget
	for _, p := range pages {
		opts := editors.PrintOptions{
			Name:         p.name,
			NewPage:      p.page.NewSheet,
			OutlineLevel: 1,
			Callouts:     lang.Callouts,
			Link:         links.resolver(p.name),
		}
		blocks = append(blocks, editors.PrintBlocks(p.root, flavor, opts)...)

		if len(p.page.Signed) > 0 && !doc.Draft {
			signed := flavor.Parse(signatureMarkdown(p.page.Signed, lang, clampLevel(p.level+1)))
			blocks = append(blocks, editors.PrintBlocks(signed, flavor, editors.PrintOptions{
				Name:     p.name + "#/signed",
				Callouts: lang.Callouts,
			})...)
		}
	}

	facts := make([]book.Fact, 0, len(doc.Facts)+1)
	for _, f := range doc.Facts {
		facts = append(facts, book.Fact{Label: f.Label, Value: f.Value})
	}
	if doc.Stamp != "" {
		facts = append(facts, book.Fact{Value: doc.Stamp})
	}

	bk := book.Book{
		Title:       doc.Title,
		Description: doc.Description,
		Brand: book.Brand{
			Name:         doc.Brand.Name,
			LegalName:    doc.Brand.LegalName,
			Website:      doc.Brand.Website,
			Confidential: doc.Brand.Confidential,
			Logo:         readPicture(doc.Brand.Logo),
			Mark:         readPicture(doc.Brand.Mark),
			Cover:        doc.Brand.Cover,
			Accent:       doc.Brand.Accent,
		},
		Facts:    facts,
		Contents: contents,
		Numbered: doc.Numbered,
		Pages:    blocks,
		Words:    book.Words{Contents: lang.Contents, Page: lang.Page, Legal: lang.Legal},
		Info:     canvas.PDFInfo{Title: doc.Title, Subject: doc.Description},
	}
	if doc.Year > 0 {
		bk.Year = strconv.Itoa(doc.Year)
	}
	if doc.Draft {
		bk.Note = lang.Draft
	}

	letter, k := print.Letter(), themes.PrintScale
	sheets, err := bk.Render(print.PageSpec{
		PageW:  letter.PageW * k,
		PageH:  letter.PageH * k,
		DPI:    themes.PrintDPI,
		Margin: render.Box{Left: 64 * k, Right: 64 * k, Top: 40 * k, Bottom: 36 * k},
	})
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := print.WriteVectorPDF(&buf, sheets); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// signatureMarkdown is the section that ends a signed page.
func signatureMarkdown(signed []Signature, lang langWords, level int) string {
	var b strings.Builder
	row := func(cells ...string) {
		b.WriteString("|")
		for _, c := range cells {
			b.WriteString(" " + escapeCell(c) + " |")
		}
		b.WriteString("\n")
	}
	b.WriteString(strings.Repeat("#", level) + " " + lang.SignatureHeading + "\n\n")
	row(lang.SigName, lang.SigTitle, lang.SigMeaning, lang.SigDate)
	b.WriteString("| --- | --- | --- | --- |\n")
	for _, s := range signed {
		row(s.Name, s.Title, s.Meaning, s.Date)
	}
	return b.String()
}

// cellEscapes keeps a signer's text from being read as markdown.
var cellEscapes = strings.NewReplacer(
	"\r", " ", "\n", " ",
	`\`, `\\`, "`", "\\`", "*", `\*`, "_", `\_`, "~", `\~`,
	"[", `\[`, "]", `\]`, "<", `\<`, ">", `\>`, "!", `\!`,
	"|", `\|`, "&", `\&`,
)

func escapeCell(s string) string { return cellEscapes.Replace(s) }
