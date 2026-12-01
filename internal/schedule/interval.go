// Package schedule holds the pure scheduling rules: time intervals, bookable segments,
// time zones, free-time computation and candidate scoring. It has no database and no I/O,
// so every rule here is unit-tested directly (D18, D19).
package schedule

import (
	"sort"
	"time"
)

// Interval is a half-open time range [Start, End) (D2).
// Two bookings that merely touch (one ends at 12:00, the next starts at 12:00) do not overlap.
type Interval struct {
	Start, End time.Time
}

// Empty reports whether the interval contains no instant.
func (i Interval) Empty() bool { return !i.Start.Before(i.End) }

// Overlaps is the standard interval-intersection test: A.start < B.end AND B.start < A.end (D2).
func (i Interval) Overlaps(o Interval) bool {
	return i.Start.Before(o.End) && o.Start.Before(i.End)
}

// Covers reports whether o lies entirely inside i.
func (i Interval) Covers(o Interval) bool {
	return !o.Start.Before(i.Start) && !o.End.After(i.End)
}

// Contains reports whether instant t lies in [Start, End).
func (i Interval) Contains(t time.Time) bool {
	return !t.Before(i.Start) && t.Before(i.End)
}

// Set is a normalised list of intervals: sorted by start, non-empty, and with no two
// intervals overlapping or touching. Build one with Normalize.
type Set []Interval

// Normalize sorts the intervals and merges any that overlap or touch.
func Normalize(xs []Interval) Set {
	in := make([]Interval, 0, len(xs))
	for _, x := range xs {
		if !x.Empty() {
			in = append(in, x)
		}
	}
	sort.Slice(in, func(a, b int) bool { return in[a].Start.Before(in[b].Start) })

	var out Set
	for _, x := range in {
		if n := len(out); n > 0 && !x.Start.After(out[n-1].End) {
			if x.End.After(out[n-1].End) {
				out[n-1].End = x.End
			}
			continue
		}
		out = append(out, x)
	}
	return out
}

// Union merges any number of sets.
func Union(sets ...Set) Set {
	var all []Interval
	for _, s := range sets {
		all = append(all, s...)
	}
	return Normalize(all)
}

// Intersect returns the instants present in both a and b.
func Intersect(a, b Set) Set {
	var out Set
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		start := maxTime(a[i].Start, b[j].Start)
		end := minTime(a[i].End, b[j].End)
		if start.Before(end) {
			out = append(out, Interval{start, end})
		}
		if a[i].End.Before(b[j].End) {
			i++
		} else {
			j++
		}
	}
	return out
}

// Subtract returns the instants in a that are not in b.
func Subtract(a, b Set) Set {
	var out Set
	for _, x := range a {
		cur := x.Start
		for _, y := range b {
			if !y.Overlaps(Interval{cur, x.End}) {
				continue
			}
			if y.Start.After(cur) {
				out = append(out, Interval{cur, y.Start})
			}
			cur = maxTime(cur, y.End)
		}
		if cur.Before(x.End) {
			out = append(out, Interval{cur, x.End})
		}
	}
	return out
}

// Contains reports whether instant t is in the set.
func (s Set) Contains(t time.Time) bool {
	for _, x := range s {
		if x.Contains(t) {
			return true
		}
	}
	return false
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
