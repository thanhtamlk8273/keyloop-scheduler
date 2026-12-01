package schedule

import (
	"fmt"
	"time"
	_ "time/tzdata" // embed the IANA zone database so zone rules don't depend on the host OS (D5)
)

// Clock is a wall-clock time of day in minutes since local midnight, e.g. 08:30 = 510.
// Bookable hours are rules stored in dealership-local time (D5).
type Clock int

// NewClock builds a Clock from hours and minutes.
func NewClock(h, m int) Clock { return Clock(h*60 + m) }

func (c Clock) String() string { return fmt.Sprintf("%02d:%02d", int(c)/60, int(c)%60) }

// Segment is one block of bookable hours on a weekday, e.g. Monday 08:30-12:00 (D3).
type Segment struct {
	Weekday    time.Weekday
	Start, End Clock
}

// Date is a calendar date in some dealership's local time zone (no time, no zone).
type Date struct {
	Year  int
	Month time.Month
	Day   int
}

// DateOf returns the local calendar date of instant t in loc.
// The local date can differ from the UTC date (D5).
func DateOf(t time.Time, loc *time.Location) Date {
	y, m, d := t.In(loc).Date()
	return Date{y, m, d}
}

// ParseDate parses YYYY-MM-DD.
func ParseDate(s string) (Date, error) {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return Date{}, err
	}
	return Date{t.Year(), t.Month(), t.Day()}, nil
}

func (d Date) String() string { return fmt.Sprintf("%04d-%02d-%02d", d.Year, d.Month, d.Day) }

// AddDays returns the date n days later (n may be negative).
func (d Date) AddDays(n int) Date {
	t := time.Date(d.Year, d.Month, d.Day+n, 12, 0, 0, 0, time.UTC)
	return Date{t.Year(), t.Month(), t.Day()}
}

// Weekday of the calendar date (independent of time zone).
func (d Date) Weekday() time.Weekday {
	return time.Date(d.Year, d.Month, d.Day, 12, 0, 0, 0, time.UTC).Weekday()
}

// At converts a local wall-clock time on this date into an instant, applying the zone's
// rules for that specific date, so daylight saving is handled (D5).
func (d Date) At(c Clock, loc *time.Location) time.Time {
	return time.Date(d.Year, d.Month, d.Day, int(c)/60, int(c)%60, 0, 0, loc)
}

// Midnight returns the instant at which this local date begins.
func (d Date) Midnight(loc *time.Location) time.Time { return d.At(0, loc) }

// SegmentsOn returns the bookable segments of a local date as absolute intervals,
// sorted by start. A closed day returns none.
func SegmentsOn(d Date, loc *time.Location, segs []Segment) []Interval {
	var out []Interval
	wd := d.Weekday()
	for _, s := range segs {
		if s.Weekday == wd {
			out = append(out, Interval{d.At(s.Start, loc), d.At(s.End, loc)})
		}
	}
	return Normalize(out)
}

// SegmentsBetween returns the bookable segments of every local date from `from` to `to`
// inclusive, as absolute intervals.
func SegmentsBetween(from, to Date, loc *time.Location, segs []Segment) []Interval {
	var out []Interval
	for d := from; !d.after(to); d = d.AddDays(1) {
		out = append(out, SegmentsOn(d, loc, segs)...)
	}
	return out
}

func (d Date) after(o Date) bool {
	if d.Year != o.Year {
		return d.Year > o.Year
	}
	if d.Month != o.Month {
		return d.Month > o.Month
	}
	return d.Day > o.Day
}

// FitsSegment reports whether the appointment window lies entirely inside a single
// segment: no running over lunch or past closing (D3).
func FitsSegment(segments []Interval, appt Interval) bool {
	for _, s := range segments {
		if s.Covers(appt) {
			return true
		}
	}
	return false
}
