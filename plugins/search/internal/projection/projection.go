// Package projection places embedded chunks in three dimensions so that chunks
// close in meaning are close to one another: the map of a corpus.
//
// It holds the mathematics only. Which chunks a map has, who may see them and
// where the coordinates are kept is the caller's.
package projection

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/Codega-dev/umap"
)

// Point is a place on a map.
type Point [3]float32

// neighbors is how many others a chunk is connected to. Few, and packed tightly:
// a map is read for its clumps, passages on one matter, not for its overall shape.
const neighbors = 5

// MinPoints is the fewest chunks a map can have. Below it there is no
// neighbourhood to preserve.
const MinPoints = 5

// ErrTooFew is what Fit returns for fewer than MinPoints vectors.
var ErrTooFew = fmt.Errorf("a map needs at least %d passages", MinPoints)

// Fit places the vectors. progress, if not nil, is told the share done, from 0
// to 1, never going back.
//
// **Ensures:** equal vectors in equal order give equal points on one build.
// **On error:** ErrTooFew, ctx.Err(), or a vector that cannot be used.
func Fit(ctx context.Context, vectors [][]float32, progress func(float64)) ([]Point, error) {
	if len(vectors) < MinPoints {
		return nil, ErrTooFew
	}
	x := make([][]float64, len(vectors))
	for i, v := range vectors {
		x[i] = make([]float64, len(v))
		for j, f := range v {
			x[i][j] = float64(f)
		}
	}
	o := umap.DefaultOptions()
	o.Components = len(Point{})
	o.Neighbors = min(neighbors, len(vectors)-1)
	o.MinDist = 0.01
	if progress != nil {
		// The share of the time each stage takes at some ten thousand
		// passages. The search for neighbours grows with the square of their
		// number, so for few of them the first part passes in a moment.
		starts := map[umap.Stage][2]float64{umap.StageNeighbors: {0, 0.6}, umap.StageInit: {0.6, 0.05}, umap.StageLayout: {0.65, 0.35}}
		last := 0.0
		o.Progress = func(p umap.Progress) {
			s := starts[p.Stage]
			if p.Total > 0 {
				last = max(last, s[0]+s[1]*float64(p.Done)/float64(p.Total))
			}
			progress(last)
		}
	}
	m, err := umap.Fit(ctx, x, nil, o)
	if err != nil {
		return nil, err
	}
	out := make([]Point, len(vectors))
	for i, c := range m.Embedding() {
		for a := range out[i] {
			out[i][a] = float32(c[a])
		}
	}
	return out, nil
}

// Neighbor is a chunk near a text in meaning: its place on the map and its
// cosine distance to the text.
type Neighbor struct {
	At       Point
	Distance float64
}

// minRadius is the least reach round a placed text: the size of a clump.
const minRadius = 0.4

// ErrNoNeighbors is what Place returns when the map has nothing to go by.
var ErrNoNeighbors = errors.New("the map is empty")

// Place finds where on the map a text belongs from the chunks nearest to it in
// meaning, nearest first: their middle, each weighing less the farther it is
// beyond the nearest. radius reaches at least half of them, so a circle drawn
// there is never empty.
//
// This is where UMAP starts a new point too. It then settles the point among
// its neighbours, which needs the fitted model with every vector in memory;
// a map read back after a restart has only its coordinates, and this needs no
// more.
func Place(near []Neighbor) (at Point, radius float64, err error) {
	if len(near) == 0 {
		return at, 0, ErrNoNeighbors
	}
	mean := 0.0
	for _, n := range near {
		mean += (n.Distance - near[0].Distance) / float64(len(near))
	}
	var sum [3]float64
	total := 0.0
	for _, n := range near {
		w := 1.0
		if mean > 0 {
			w = math.Exp(-(n.Distance - near[0].Distance) / mean)
		}
		total += w
		for a := range sum {
			sum[a] += w * float64(n.At[a])
		}
	}
	for a := range at {
		at[a] = float32(sum[a] / total)
	}
	reach := make([]float64, len(near))
	for i, n := range near {
		d := 0.0
		for a := range at {
			d += math.Pow(float64(n.At[a]-at[a]), 2)
		}
		reach[i] = math.Sqrt(d)
	}
	slices.Sort(reach)
	// A little more than the middle one, so that rounding leaves it inside.
	return at, max(minRadius, reach[len(reach)/2]*1.001), nil
}
