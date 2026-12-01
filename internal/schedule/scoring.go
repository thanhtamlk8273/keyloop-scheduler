package schedule

import (
	"math"
	"sort"
)

// Candidate is a resource with the tags it carries: a technician's skills, or a bay's
// capability (a general bay has no tags).
type Candidate struct {
	ID   string
	Tags []string
}

// Scorer orders qualified candidates, best first. It is an interface so that a different
// heuristic (remaining-capacity rarity, load balancing, ...) can replace the default without
// touching the booking flow (D11).
type Scorer interface {
	// Rank orders `qualified` (those able to do this job). `pool` is every resource of the
	// same kind that is free during the window, qualified or not.
	Rank(qualified, pool []Candidate) []Candidate
}

// WindowedRarity is the D11 heuristic: a tag's weight is 1 / (number of resources in the
// free pool that hold it), and a candidate's cost is the sum of its tags' weights.
// Lowest cost first, so specialists who are scarce *right now* are kept for the jobs that
// need them. Ties are broken by ID for determinism.
//
// The pool is "free in this window" rather than "all staff", because a booking only consumes
// a resource's capacity during its own window.
type WindowedRarity struct{}

// Rank implements Scorer.
func (WindowedRarity) Rank(qualified, pool []Candidate) []Candidate {
	holders := map[string]int{}
	for _, c := range pool {
		for _, t := range c.Tags {
			holders[t]++
		}
	}
	cost := make(map[string]float64, len(qualified))
	for _, c := range qualified {
		for _, t := range c.Tags {
			n := holders[t]
			if n == 0 {
				n = 1 // candidate not in pool; defensive, should not happen
			}
			cost[c.ID] += 1 / float64(n)
		}
	}
	out := append([]Candidate(nil), qualified...)
	sort.SliceStable(out, func(i, j int) bool {
		ci, cj := cost[out[i].ID], cost[out[j].ID]
		if math.Abs(ci-cj) > 1e-9 {
			return ci < cj
		}
		return out[i].ID < out[j].ID
	})
	return out
}
