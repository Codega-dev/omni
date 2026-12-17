package validate

import "strings"

// suggestAnchor finds the heading id a mistyped anchor most likely meant,
// in two tiers: the same id with its hyphens ignored, then the one id within
// edit distance 2. It answers ok only for a unique candidate that differs
// from anchor; a tie or no candidate answers false.
func suggestAnchor(anchor string, ids map[string]string) (string, bool) {
	if _, ok := ids[anchor]; ok {
		return "", false
	}
	stripped := strings.ReplaceAll(anchor, "-", "")
	var tier1 []string
	for id := range ids {
		if strings.ReplaceAll(id, "-", "") == stripped {
			tier1 = append(tier1, id)
		}
	}
	if len(tier1) == 1 {
		return tier1[0], true
	}
	const maxDist = 2
	best, bestDist, tie := "", maxDist+1, false
	for id := range ids {
		d := levenshtein(anchor, id)
		switch {
		case d < bestDist:
			best, bestDist, tie = id, d, false
		case d == bestDist:
			tie = true
		}
	}
	if bestDist <= maxDist && !tie {
		return best, true
	}
	return "", false
}

// levenshtein is the edit distance between a and b.
func levenshtein(a, b string) int {
	if a == "" {
		return len(b)
	}
	if b == "" {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
