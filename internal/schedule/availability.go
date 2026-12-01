package schedule

import "time"

// Job is the time a service occupies: the work itself plus the dealership's rest buffer.
type Job struct {
	Duration time.Duration // what the customer sees
	Buffer   time.Duration // break after the job, for the technician and the bay (D2)
}

// Windows returns the appointment window [t, t+duration) and the blocked window
// [t, t+duration+buffer) for a job starting at t (D2).
func (j Job) Windows(t time.Time) (appt, blocked Interval) {
	return Interval{t, t.Add(j.Duration)}, Interval{t, t.Add(j.Duration + j.Buffer)}
}

// CanStart is the direct rule for a single resource (D3, D2): the appointment window fits
// one segment and the blocked window is clear of every busy interval.
func CanStart(segments, busy []Interval, job Job, t time.Time) bool {
	appt, blocked := job.Windows(t)
	if !FitsSegment(segments, appt) {
		return false
	}
	return IsFree(busy, blocked)
}

// IsFree reports whether window overlaps none of the busy intervals.
func IsFree(busy []Interval, window Interval) bool {
	for _, b := range busy {
		if b.Overlaps(window) {
			return false
		}
	}
	return true
}

// StartRanges returns every start time at which the job fits for one resource (D19):
//
//	free = (segment extended by the buffer) − busy
//	for each free gap g: valid starts are [g.start, g.end − duration − buffer]
//
// The buffer may run past the end of a segment (D3), which is why each segment is
// extended by the buffer before the busy time is subtracted; the job itself still has
// to end inside the segment.
//
// All times are minute-aligned (D19), so a closed range of valid starts [lo, hi] is
// stored as the half-open interval [lo, hi+1m). Set operations stay exact at minute
// precision, and StartRanges(...).Contains(t) == CanStart(..., t) for every minute t.
func StartRanges(segments, busy []Interval, job Job) Set {
	busySet := Normalize(busy)
	var out []Interval
	for _, seg := range segments {
		window := Set{{seg.Start, seg.End.Add(job.Buffer)}}
		for _, gap := range Subtract(window, busySet) {
			lo := gap.Start
			hi := gap.End.Add(-job.Duration - job.Buffer)
			if !hi.Before(lo) {
				out = append(out, Interval{lo, hi.Add(time.Minute)})
			}
		}
	}
	return Normalize(out)
}

// Resource is anything that can be booked: a technician or a bay, with its busy time.
type Resource struct {
	ID   string
	Busy []Interval // blocked windows of its non-cancelled appointments
}

// AvailableStarts computes the start times at which some resource from `techs` AND some
// resource from `bays` can both take the job (D19):
//
//	availability = (∪ StartRanges over techs) ∩ (∪ StartRanges over bays)
//
// Callers pass only qualified technicians and capable bays. Technician and bay are
// independent: each is matched to the service, not to each other (D11).
func AvailableStarts(segments []Interval, techs, bays []Resource, job Job) Set {
	return Intersect(unionStarts(segments, techs, job), unionStarts(segments, bays, job))
}

func unionStarts(segments []Interval, rs []Resource, job Job) Set {
	sets := make([]Set, 0, len(rs))
	for _, r := range rs {
		sets = append(sets, StartRanges(segments, r.Busy, job))
	}
	return Union(sets...)
}

// Suggest returns up to max alternative start times after `after`: the earliest start of
// each following available range (D6, D19). Suggestions are hints, not holds.
func Suggest(available Set, after time.Time, max int) []time.Time {
	var out []time.Time
	for _, r := range available {
		if len(out) == max {
			break
		}
		if r.Start.After(after) {
			out = append(out, r.Start)
		}
	}
	return out
}

// CeilMinute rounds t up to the next whole minute (unchanged if already whole).
func CeilMinute(t time.Time) time.Time {
	f := t.Truncate(time.Minute)
	if f.Equal(t) {
		return t
	}
	return f.Add(time.Minute)
}

// PolicyWindow is the set of start times allowed by the lead-time and horizon rules (D8):
// from now+lead (rounded up to a whole minute) to now+horizon inclusive.
func PolicyWindow(now time.Time, lead, horizon time.Duration) Set {
	lo := CeilMinute(now.Add(lead))
	hi := now.Add(horizon).Truncate(time.Minute)
	return Normalize([]Interval{{lo, hi.Add(time.Minute)}})
}
