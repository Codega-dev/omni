package gitrepo

// kept remembers for each draft what git said about the commits it was at. A commit never
// changes, so an answer holds for as long as the draft is at the same ones; a later answer
// takes its place. The zero value is ready.
type kept[V any] struct {
	of    map[string]answer[V] // by draft
	order []string             // the drafts, the oldest first
}

type answer[V any] struct {
	at string // the commits it is about
	is V
}

// maxKept is how many drafts are remembered, those that are gone included.
const maxKept = 1000

// get is the answer for draft at these commits, from ask where it is not known.
//
// **On error:** ask's, and nothing is kept.
func (c *kept[V]) get(draft, at string, ask func() (V, error)) (V, error) {
	a, known := c.of[draft]
	if known && a.at == at {
		return a.is, nil
	}
	is, err := ask()
	if err != nil {
		return is, err
	}
	if !known {
		if c.of == nil {
			c.of = map[string]answer[V]{}
		}
		if len(c.order) == maxKept {
			delete(c.of, c.order[0])
			c.order = c.order[1:]
		}
		c.order = append(c.order, draft)
	}
	c.of[draft] = answer[V]{at, is}
	return is, nil
}
