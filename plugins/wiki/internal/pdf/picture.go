package pdf

import (
	"bytes"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"strings"
	"sync"

	"github.com/ricochet2200/glimmer/theme"
)

// maxPixels bounds a picture, as glimmer's PDF writer does: a file of a few
// bytes can ask for more memory than the child has.
const maxPixels = 1 << 27

// picture is an encoded picture file given to glimmer as it is
// (canvas.EncodedImage). Only its header is read until pixels are asked for.
type picture struct {
	data   []byte
	config image.Config

	once   sync.Once
	pixels image.Image
}

// readPicture is the picture in data, nil when data is not a readable picture:
// an unknown format, an impossible size or a file cut short.
func readPicture(data []byte) image.Image {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 || config.Width > maxPixels/config.Height {
		return nil
	}
	end := map[string]string{"png": "IEND", "jpeg": "\xff\xd9", "gif": ";"}[format]
	if !bytes.Contains(data, []byte(end)) {
		return nil
	}
	return &picture{data: data, config: config}
}

// EncodedData implements canvas.EncodedImage.
func (p *picture) EncodedData() []byte { return p.data }

// Bounds implements image.Image from the file's header.
func (p *picture) Bounds() image.Rectangle { return image.Rect(0, 0, p.config.Width, p.config.Height) }

// ColorModel implements image.Image from the file's header.
func (p *picture) ColorModel() color.Model { return p.config.ColorModel }

// At implements image.Image, decoding the file on first use.
func (p *picture) At(x, y int) color.Color {
	p.once.Do(func() { p.pixels, _, _ = image.Decode(bytes.NewReader(p.data)) })
	if p.pixels == nil {
		return color.Transparent
	}
	return p.pixels.At(x, y)
}

// pictures serves a document's pictures by the address written in the
// markdown. It is the only source of pictures: no address is ever opened.
type pictures struct{ byAddress map[string]image.Image }

func newPictures(files map[string][]byte) *pictures {
	ps := &pictures{byAddress: map[string]image.Image{}}
	for address, data := range files {
		if img := readPicture(data); img != nil {
			ps.byAddress[address] = img
		}
	}
	return ps
}

// load is editors.MarkdownFlavor.OnLoadImage.
func (ps *pictures) load(address string) image.Image { return ps.byAddress[address] }

// shows reports whether something is drawn for address: a picture of the
// document, or a glyph of the theme's icon set.
func (ps *pictures) shows(address string) bool {
	if _, ok := ps.byAddress[address]; ok {
		return true
	}
	glyph, ok := strings.CutPrefix(address, "icon:")
	glyph, _, _ = strings.Cut(glyph, "?")
	return ok && theme.Active().KnownIcon(glyph)
}
