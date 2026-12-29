package pdf

import (
	"bytes"
	"errors"
	"strconv"

	"github.com/ricochet2200/glimmer/canvas"
	"github.com/ricochet2200/glimmer/editors"
	"github.com/ricochet2200/glimmer/print"
	"github.com/ricochet2200/glimmer/render"
	"github.com/ricochet2200/glimmer/slides"
	"github.com/ricochet2200/glimmer/slidescript"
)

// The sheet of a slide: three pixels to a unit of the slide's canvas, which is
// what slides lays text out in, at the 13.33 × 7.5 inches a 16:9 slide has.
const (
	deckW   = 3 * slides.CanvasW
	deckH   = 3 * slides.CanvasH
	deckDPI = 3 * 96
)

// errNoSlides is a deck with nothing to print.
var errNoSlides = errors.New("the deck has no slides")

// buildDeck draws doc.Deck: a sheet for each slide with every callout shown,
// and nothing else on it. The slides' names are the file's bookmarks, and a link
// to #slide-2 goes there.
//
// **Requires:** the theme and the UI scale are set, by Build.
// **Ensures:** text is text, and a web link opens; a link to a page of the wiki
// is text, for a file does not know where the wiki is.
func buildDeck(doc Document, pics *pictures) ([]byte, error) {
	deck, err := slidescript.Parse(doc.Deck)
	if err != nil {
		return nil, err
	}
	if len(deck.Slides) == 0 {
		return nil, errNoSlides
	}
	flavor := editors.MarkdownFlavor{OnLoadImage: pics.load}
	out := canvas.NewPDFDocument(deckW, deckH, deckDPI)
	out.SetInfo(canvas.PDFInfo{Title: doc.Title, Subject: doc.Description})
	for i, s := range deck.Slides {
		sheet := out.AddPage()
		sheet.Bookmark(1, s.Name(i), sheet.Bounds().Min)
		sheet.Dest("#slide-"+strconv.Itoa(i+1), sheet.Bounds().Min)
		slides.Layout(s, flavor).Paint(sheet, render.Rect{W: deckW, H: deckH}, slides.PaintOptions{Step: slides.AllSteps})
		out.FinishPages()
	}
	var buf bytes.Buffer
	if err := print.WriteVectorPDF(&buf, out); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
