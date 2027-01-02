package main

import (
	"context"
	"math"
	"math/rand/v2"
	"testing"

	"example.com/omni-plugin-search/internal/embed"
)

func TestOverlapping(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	random := func() []float32 {
		v := make([]float32, embed.Dims)
		for i := range v {
			v[i] = float32(r.NormFloat64())
		}
		return v
	}
	// like is a vector that is alike v by cosine, near enough.
	like := func(v []float32, alike float64) []float32 {
		noise, out := random(), make([]float32, len(v))
		for i := range v {
			out[i] = float32(alike)*v[i] + float32(math.Sqrt(1-alike*alike))*noise[i]
		}
		return out
	}
	opening, parking := random(), random()
	all := []passage{
		{DocID: "a", Path: "a", text: "Open from 9 to 17.", vector: opening},
		{DocID: "a", Path: "a", text: "Open from 9 to 17, as said.", vector: like(opening, 0.99)}, // of the same document
		{DocID: "b", Path: "b", text: "We open from 9 to 18.", vector: like(opening, 0.97)},
		{DocID: "c", Path: "c", text: "Park behind the house.", vector: parking},
		{DocID: "d", Path: "d", text: "Cars go behind the house.", vector: like(parking, 0.95)},
		{DocID: "e", Path: "e", text: "Something else.", vector: like(parking, 0.7)},
		{DocID: "f", Path: "f", text: "No vector to speak of.", vector: make([]float32, embed.Dims)},
	}
	groups, err := overlapping(context.Background(), all, 0.92)
	if err != nil || len(groups) != 2 {
		t.Fatalf("%d groups, %v", len(groups), err)
	}
	if g := groups[0]; len(g.Passages) != 3 || !g.FiguresDiffer || g.Similarity < 0.95 || g.Passages[2].Excerpt != "We open from 9 to 18." {
		t.Errorf("opening hours = %+v", g)
	}
	if g := groups[1]; len(g.Passages) != 2 || g.FiguresDiffer || g.Passages[1].DocID != "d" {
		t.Errorf("parking = %+v", g)
	}
	if one, err := overlapping(context.Background(), all[:2], 0.92); err != nil || len(one) != 0 {
		t.Errorf("one document alone = %+v, %v", one, err)
	}
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if _, err := overlapping(cancelled, all, 0.92); err == nil {
		t.Error("goes on after the caller has gone")
	}
}
