package projection

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"testing"
)

// clusters makes n unit vectors round each of k invented centres.
func clusters(k, n int) [][]float32 {
	r := rand.New(rand.NewPCG(1, 2))
	var out [][]float32
	for c := 0; c < k; c++ {
		centre := make([]float64, 32)
		for i := range centre {
			centre[i] = r.NormFloat64()
		}
		for i := 0; i < n; i++ {
			v := make([]float32, len(centre))
			for j := range v {
				v[j] = float32(centre[j] + 0.15*r.NormFloat64())
			}
			out = append(out, v)
		}
	}
	return out
}

func dist(a, b Point) float64 {
	d := 0.0
	for i := range a {
		d += math.Pow(float64(a[i]-b[i]), 2)
	}
	return math.Sqrt(d)
}

// TestFitKeepsNeighborsTogether: a chunk's nearest one on the map is of its own
// cluster, the map is the same every time, and progress only goes forward.
func TestFitKeepsNeighborsTogether(t *testing.T) {
	x := clusters(4, 25)
	last, calls := -1.0, 0
	got, err := Fit(context.Background(), x, func(f float64) {
		if f < last || f > 1 {
			t.Errorf("progress went from %v to %v", last, f)
		}
		last = f
		calls++
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls == 0 || last < 0.99 {
		t.Errorf("progress ended at %v after %d reports", last, calls)
	}
	wrong := 0
	for i := range got {
		near, best := -1, math.Inf(1)
		for j := range got {
			if d := dist(got[i], got[j]); j != i && d < best {
				near, best = j, d
			}
		}
		if near/25 != i/25 {
			wrong++
		}
	}
	if wrong > 5 {
		t.Errorf("%d of 100 points lie next to a point of another cluster", wrong)
	}
	again, err := Fit(context.Background(), x, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		if got[i] != again[i] {
			t.Fatalf("point %d is at %v and then at %v", i, got[i], again[i])
		}
	}
}

func TestFitRefuses(t *testing.T) {
	if _, err := Fit(context.Background(), clusters(1, MinPoints-1), nil); !errors.Is(err, ErrTooFew) {
		t.Errorf("too few: %v", err)
	}
	if got, err := Fit(context.Background(), clusters(1, MinPoints), nil); err != nil || len(got) != MinPoints {
		t.Errorf("the fewest allowed: %d points, %v", len(got), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Fit(ctx, clusters(2, 50), nil); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
}

func TestPlace(t *testing.T) {
	near := []Neighbor{
		{At: Point{1, 0, 0}, Distance: 0.1}, {At: Point{1.2, 0, 0}, Distance: 0.12},
		{At: Point{0.8, 0, 0}, Distance: 0.12}, {At: Point{9, 9, 9}, Distance: 0.6},
	}
	at, r, err := Place(near)
	if err != nil {
		t.Fatal(err)
	}
	if d := dist(at, Point{1, 0, 0}); d > 1.5 {
		t.Errorf("placed at %v, %v from the nearest ones", at, d)
	}
	in := 0
	for _, n := range near {
		if dist(at, n.At) <= r {
			in++
		}
	}
	if in < 2 {
		t.Errorf("a reach of %v holds %d of 4 neighbours", r, in)
	}
	at, r, _ = Place([]Neighbor{{At: Point{1, 2, 3}, Distance: 0.3}, {At: Point{1, 2, 3}, Distance: 0.3}})
	if at != (Point{1, 2, 3}) || r != minRadius {
		t.Errorf("two at one place: %v reach %v", at, r)
	}
	if _, _, err := Place(nil); !errors.Is(err, ErrNoNeighbors) {
		t.Errorf("no neighbours: %v", err)
	}
}
