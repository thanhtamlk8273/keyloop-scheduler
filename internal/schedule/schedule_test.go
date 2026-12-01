package schedule

import (
	"math/rand/v2"
	"reflect"
	"testing"
	"time"
)

// at builds a UTC instant on 2030-01-07 (a Monday) from "HH:MM".
func at(hhmm string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", "2030-01-07 "+hhmm)
	if err != nil {
		panic(err)
	}
	return t
}

func iv(from, to string) Interval { return Interval{at(from), at(to)} }

// --- D2: overlap rule -------------------------------------------------------------------

func TestOverlap_AllEightPositions(t *testing.T) {
	a := iv("10:00", "12:00")
	cases := []struct {
		name string
		b    Interval
		want bool
	}{
		{"1 before, touching start", iv("09:00", "10:00"), false},
		{"2 overlaps start", iv("09:30", "10:30"), true},
		{"3 inside", iv("10:30", "11:30"), true},
		{"4 same window", iv("10:00", "12:00"), true},
		{"5 covers A entirely", iv("09:00", "13:00"), true}, // the case a naive endpoint check misses
		{"6 overlaps end", iv("11:30", "12:30"), true},
		{"7 after, touching end", iv("12:00", "13:00"), false},
		{"8 far away", iv("13:00", "14:00"), false},
	}
	for _, c := range cases {
		if got := a.Overlaps(c.b); got != c.want {
			t.Errorf("%s: Overlaps = %v, want %v", c.name, got, c.want)
		}
		if got := c.b.Overlaps(a); got != c.want {
			t.Errorf("%s (reversed): Overlaps = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestBuffer_Boundary(t *testing.T) {
	job := Job{Duration: 2 * time.Hour, Buffer: 10 * time.Minute}
	_, blockedA := job.Windows(at("10:00")) // blocked until 12:10
	seg := []Interval{iv("08:00", "18:00")}

	if CanStart(seg, []Interval{blockedA}, Job{Duration: time.Hour, Buffer: 10 * time.Minute}, at("12:05")) {
		t.Error("12:05 must be rejected: inside the 10-minute break after a 12:00 finish")
	}
	if !CanStart(seg, []Interval{blockedA}, Job{Duration: time.Hour, Buffer: 10 * time.Minute}, at("12:10")) {
		t.Error("12:10 must be accepted: padded windows touch but do not overlap")
	}
	// The buffer protects the *next* job from the *previous* one in both directions:
	// a job before A must finish 10 minutes before A starts.
	if CanStart(seg, []Interval{blockedA}, Job{Duration: 55 * time.Minute, Buffer: 10 * time.Minute}, at("09:00")) {
		t.Error("09:00-09:55 + 10 min buffer runs into A at 10:00 and must be rejected")
	}
	if !CanStart(seg, []Interval{blockedA}, Job{Duration: 50 * time.Minute, Buffer: 10 * time.Minute}, at("09:00")) {
		t.Error("09:00-09:50 + 10 min buffer ends exactly at 10:00 and must be accepted")
	}
}

// --- interval set algebra --------------------------------------------------------------

func TestNormalize_MergesOverlappingAndTouching(t *testing.T) {
	got := Normalize([]Interval{iv("11:00", "12:00"), iv("09:00", "10:00"), iv("10:00", "10:30"), iv("11:30", "13:00"), iv("14:00", "14:00")})
	want := Set{iv("09:00", "10:30"), iv("11:00", "13:00")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestSubtractUnionIntersect(t *testing.T) {
	segs := Set{iv("08:30", "12:00"), iv("13:00", "17:00")}
	busy := Normalize([]Interval{iv("09:00", "10:10"), iv("11:50", "13:30")})

	if got, want := Subtract(segs, busy), (Set{iv("08:30", "09:00"), iv("10:10", "11:50"), iv("13:30", "17:00")}); !reflect.DeepEqual(got, want) {
		t.Errorf("Subtract = %v, want %v", got, want)
	}
	a := Set{iv("08:30", "08:45"), iv("10:10", "11:00")}
	b := Set{iv("08:30", "12:00")}
	if got, want := Intersect(a, b), a; !reflect.DeepEqual(got, want) {
		t.Errorf("Intersect = %v, want %v", got, want)
	}
	if got, want := Union(a, Set{iv("08:45", "09:00")}), (Set{iv("08:30", "09:00"), iv("10:10", "11:00")}); !reflect.DeepEqual(got, want) {
		t.Errorf("Union = %v, want %v", got, want)
	}
	if got := Intersect(Set{iv("08:00", "09:00")}, Set{iv("09:00", "10:00")}); len(got) != 0 {
		t.Errorf("touching sets must not intersect, got %v", got)
	}
}

// --- D3: bookable segments -------------------------------------------------------------

var portMarenHours = []Segment{
	{time.Monday, NewClock(8, 30), NewClock(12, 0)},
	{time.Monday, NewClock(13, 0), NewClock(17, 0)},
}

func TestFitsSegment(t *testing.T) {
	london, _ := time.LoadLocation("Europe/London")
	segs := SegmentsOn(Date{2030, 1, 7}, london, portMarenHours) // winter: London = UTC
	cases := []struct {
		name string
		appt Interval
		want bool
	}{
		{"inside morning", iv("09:00", "10:00"), true},
		{"ends exactly at lunch", iv("11:00", "12:00"), true},
		{"runs into lunch", iv("11:30", "12:30"), false},
		{"spans lunch entirely", iv("11:00", "14:00"), false},
		{"starts before opening", iv("08:00", "09:00"), false},
		{"ends exactly at wind-down", iv("16:00", "17:00"), true},
		{"runs past wind-down", iv("16:30", "17:30"), false},
	}
	for _, c := range cases {
		if got := FitsSegment(segs, c.appt); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	if got := SegmentsOn(Date{2030, 1, 6}, london, portMarenHours); len(got) != 0 {
		t.Errorf("Sunday has no segments, got %v", got)
	}
}

func TestBufferMayRunPastSegmentEnd(t *testing.T) {
	segs := []Interval{iv("13:00", "17:00")}
	job := Job{Duration: time.Hour, Buffer: 10 * time.Minute}
	if !CanStart(segs, nil, job, at("16:00")) {
		t.Error("a job ending exactly at 17:00 is allowed even though its buffer runs to 17:10 (D3)")
	}
	r := StartRanges(segs, nil, job)
	if !r.Contains(at("16:00")) || r.Contains(at("16:01")) {
		t.Errorf("latest start must be 16:00, got %v", r)
	}
}

// --- D5: time zones --------------------------------------------------------------------

func TestTimeZones_DSTAndLocalWeekday(t *testing.T) {
	london, _ := time.LoadLocation("Europe/London")

	// Winter: 08:30 London = 08:30 UTC. Summer (BST): 08:30 London = 07:30 UTC.
	winter := SegmentsOn(Date{2030, 1, 7}, london, portMarenHours)
	summer := SegmentsOn(Date{2030, 7, 1}, london, portMarenHours) // also a Monday
	if got := winter[0].Start.UTC().Format("15:04"); got != "08:30" {
		t.Errorf("winter opening = %s UTC, want 08:30", got)
	}
	if got := summer[0].Start.UTC().Format("15:04"); got != "07:30" {
		t.Errorf("summer opening = %s UTC, want 07:30 (named zone, not fixed offset)", got)
	}

	// Auckland is UTC+13 in January: Monday 08:30 local is still Sunday 19:30 UTC.
	// The weekday must come from the local date, or Monday's hours would be missed.
	auckland, _ := time.LoadLocation("Pacific/Auckland")
	req := time.Date(2030, 1, 6, 19, 30, 0, 0, time.UTC) // Sunday in UTC
	local := DateOf(req, auckland)
	if local.Weekday() != time.Monday {
		t.Fatalf("local weekday = %v, want Monday", local.Weekday())
	}
	segs := SegmentsOn(local, auckland, portMarenHours)
	if !FitsSegment(segs, Interval{req, req.Add(time.Hour)}) {
		t.Error("Sunday-UTC request at Monday 08:30 Auckland must fit Monday's hours")
	}
	if got := SegmentsOn(DateOf(req, time.UTC), auckland, portMarenHours); len(got) != 0 {
		t.Error("using the UTC date would look up Sunday (closed): this is the bug the rule prevents")
	}
}

// --- D19: free intervals agree with the direct rule ---------------------------------

func TestStartRanges_Example(t *testing.T) {
	segs := []Interval{iv("08:30", "12:00"), iv("13:00", "17:00")}
	busy := []Interval{iv("09:00", "10:10")} // a 1h job at 09:00 with its 10-minute buffer
	job := Job{Duration: 45 * time.Minute, Buffer: 10 * time.Minute}

	got := StartRanges(segs, busy, job)
	want := Set{
		{at("10:10"), at("11:15").Add(time.Minute)}, // latest 11:15: job ends 12:00, buffer may run into lunch
		{at("13:00"), at("16:15").Add(time.Minute)}, // latest 16:15: job ends 17:00
	}
	// 08:30 does not fit: 08:30-09:15 + buffer to 09:25 collides with 09:00.
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}

// Property test: for random busy calendars, the interval algebra (used by availability)
// and the direct rule (used by booking) must agree at every minute of the day. This is
// the pure-level guard behind "availability agrees with booking" (D16, D19).
func TestStartRanges_AgreesWithCanStart(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	segs := []Interval{iv("08:30", "12:00"), iv("13:00", "17:00")}
	dayStart, dayEnd := at("07:00"), at("19:00")

	for trial := 0; trial < 300; trial++ {
		var busy []Interval
		for n := rng.IntN(6); n > 0; n-- {
			s := dayStart.Add(time.Duration(rng.IntN(12*60)) * time.Minute)
			busy = append(busy, Interval{s, s.Add(time.Duration(5+rng.IntN(150)) * time.Minute)})
		}
		job := Job{Duration: time.Duration(15+rng.IntN(180)) * time.Minute, Buffer: time.Duration(rng.IntN(20)) * time.Minute}
		ranges := StartRanges(segs, busy, job)
		for t0 := dayStart; t0.Before(dayEnd); t0 = t0.Add(time.Minute) {
			if want, got := CanStart(segs, busy, job, t0), ranges.Contains(t0); want != got {
				t.Fatalf("trial %d, start %s: CanStart=%v but StartRanges.Contains=%v\nbusy=%v job=%+v ranges=%v",
					trial, t0.Format("15:04"), want, got, busy, job, ranges)
			}
		}
	}
}

func TestAvailableStarts_NeedsTechAndBayTogether(t *testing.T) {
	segs := []Interval{iv("08:30", "12:00")}
	job := Job{Duration: time.Hour, Buffer: 0}
	techs := []Resource{{ID: "t1", Busy: []Interval{iv("08:30", "10:00")}}}
	bays := []Resource{{ID: "b1", Busy: []Interval{iv("10:00", "11:00")}}}
	// Tech free from 10:00, bay free 08:30-10:00 and from 11:00, so both free from 11:00 only.
	got := AvailableStarts(segs, techs, bays, job)
	want := Set{{at("11:00"), at("11:00").Add(time.Minute)}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestSuggestAndPolicyWindow(t *testing.T) {
	avail := Set{iv("09:00", "09:30"), iv("11:00", "11:10"), iv("13:00", "14:00"), iv("15:00", "15:05")}
	got := Suggest(avail, at("10:00"), 3)
	want := []time.Time{at("11:00"), at("13:00"), at("15:00")}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Suggest = %v, want %v", got, want)
	}

	now := at("08:00").Add(30 * time.Second)
	pw := PolicyWindow(now, time.Hour, 24*time.Hour)
	if pw.Contains(at("09:00")) || !pw.Contains(at("09:01")) {
		t.Errorf("lead time: earliest start must round up to 09:01, got %v", pw)
	}
}

// --- D11: windowed rarity ---------------------------------------------------------------

func TestWindowedRarity_KeepsScarceSpecialistFree(t *testing.T) {
	a := Candidate{ID: "A", Tags: []string{"GENERAL"}}
	b := Candidate{ID: "B", Tags: []string{"GENERAL", "BRAKES"}}
	d := Candidate{ID: "D", Tags: []string{"GENERAL", "EV_HV"}}
	e := Candidate{ID: "E", Tags: []string{"GENERAL", "EV_HV"}}
	s := WindowedRarity{}

	// Oil change, everyone free: A (fewest/most common skills) first.
	if got := ids(s.Rank([]Candidate{d, b, a}, []Candidate{a, b, d})); !reflect.DeepEqual(got, []string{"A", "B", "D"}) {
		t.Errorf("got %v", got)
	}
	// A is busy. B and D both have 2 skills. EV is held by only D in the free pool (E busy),
	// so D is scarcer than B right now and B goes first.
	if got := ids(s.Rank([]Candidate{d, b}, []Candidate{b, d})); !reflect.DeepEqual(got, []string{"B", "D"}) {
		t.Errorf("got %v, want B before D", got)
	}
	// With E also free, EV is less scarce (2 holders) but BRAKES has 1 holder, so D and E
	// cost less than B now. The pool changes the answer, which is the point of D11.
	if got := ids(s.Rank([]Candidate{b, d, e}, []Candidate{b, d, e})); !reflect.DeepEqual(got, []string{"D", "E", "B"}) {
		t.Errorf("got %v, want D, E (tie by ID), then B", got)
	}
}

func TestWindowedRarity_GeneralBayFirst(t *testing.T) {
	general := Candidate{ID: "bay-2", Tags: nil}
	align := Candidate{ID: "bay-1", Tags: []string{"ALIGNMENT_RIG"}}
	got := ids(WindowedRarity{}.Rank([]Candidate{align, general}, []Candidate{align, general}))
	if !reflect.DeepEqual(got, []string{"bay-2", "bay-1"}) {
		t.Errorf("general bay must be preferred for a job needing no equipment, got %v", got)
	}
}

func ids(cs []Candidate) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.ID
	}
	return out
}
