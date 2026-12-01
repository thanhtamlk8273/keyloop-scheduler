package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"keyloop-scheduler/internal/booking"
	"keyloop-scheduler/internal/schedule"
)

var ctx = context.Background()

func TestBook_HappyPathAndIdempotency(t *testing.T) {
	f := newFixture(t, [][]string{{"GENERAL"}}, []string{""}, 1)
	svc := newService()

	req := f.req(0, svcOil, monday("10:00"))
	res, err := svc.Book(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	a := res.Appointment
	if res.Replayed || a.Status != "CONFIRMED" || !a.Start.Equal(monday("10:00")) || !a.End.Equal(monday("10:45")) {
		t.Fatalf("unexpected appointment: %+v", res)
	}
	if a.Technician.ID != f.techs[0] || a.Bay.ID != f.bays[0] {
		t.Fatalf("wrong resources: %+v", a)
	}

	// Same key, same body: the original booking comes back, nothing new is created (D7).
	again, err := svc.Book(ctx, req)
	if err != nil || !again.Replayed || again.Appointment.ID != a.ID {
		t.Fatalf("replay: %+v, %v", again, err)
	}
	// Same key, different body: rejected (D7).
	changed := req
	changed.Start = monday("14:00")
	if _, err := svc.Book(ctx, changed); code(err) != booking.CodeIdempotencyKeyReused {
		t.Fatalf("got %s, want IDEMPOTENCY_KEY_REUSED", code(err))
	}
	if n := countConfirmed(t, f.dealer); n != 1 {
		t.Fatalf("%d appointments, want 1", n)
	}
}

func TestBook_Validation(t *testing.T) {
	f := newFixture(t, [][]string{{"GENERAL"}}, []string{""}, 1)
	exec(t, `DELETE FROM dealership_service_type WHERE dealership_id = $1 AND service_type_id = $2`, f.dealer, svcBrakes)
	svc := newService()
	const seedVehicleOfOtherCustomer = "ca000000-0000-0000-0000-000000000003"
	const missing = "00000000-0000-0000-0000-000000000000"

	cases := []struct {
		name string
		mod  func(r *booking.BookRequest)
		want string
	}{
		{"unknown dealership", func(r *booking.BookRequest) { r.DealershipID = missing }, booking.CodeNotFound},
		{"unknown vehicle", func(r *booking.BookRequest) { r.VehicleID = missing }, booking.CodeNotFound},
		{"unknown service", func(r *booking.BookRequest) { r.ServiceTypeID = missing }, booking.CodeNotFound},
		{"vehicle of someone else", func(r *booking.BookRequest) { r.VehicleID = seedVehicleOfOtherCustomer }, booking.CodeVehicleNotOwned},
		{"service not offered here", func(r *booking.BookRequest) { r.ServiceTypeID = svcBrakes }, booking.CodeServiceNotOffered},
		{"runs into lunch", func(r *booking.BookRequest) { r.Start = monday("11:30") }, booking.CodeOutsideBookableHours},
		{"runs past wind-down", func(r *booking.BookRequest) { r.Start = monday("16:30") }, booking.CodeOutsideBookableHours},
		{"Sunday (closed)", func(r *booking.BookRequest) { r.Start = monday("10:00").AddDate(0, 0, -1) }, booking.CodeOutsideBookableHours},
		{"inside lead time", func(r *booking.BookRequest) { r.Start = testNow.Add(30 * time.Minute) }, booking.CodeLeadTimeViolation},
		{"beyond 90-day horizon", func(r *booking.BookRequest) { r.Start = testNow.AddDate(0, 0, 100) }, booking.CodeBeyondHorizon},
		{"not a whole minute", func(r *booking.BookRequest) { r.Start = monday("10:00").Add(30 * time.Second) }, booking.CodeInvalidRequest},
	}
	for _, c := range cases {
		r := f.req(0, svcOil, monday("10:00"))
		c.mod(&r)
		if _, err := svc.Book(ctx, r); code(err) != c.want {
			t.Errorf("%s: got %s, want %s", c.name, code(err), c.want)
		}
	}
	if n := countConfirmed(t, f.dealer); n != 0 {
		t.Fatalf("invalid requests created %d appointments", n)
	}
}

func TestBook_KeepsScarceSpecialistFree(t *testing.T) {
	// A {GENERAL}; B, C {GENERAL, BRAKES}; D {GENERAL, EV_HV}. Bays: 4 general + 1 EV.
	f := newFixture(t, [][]string{{"GENERAL"}, {"GENERAL", "BRAKES"}, {"GENERAL", "BRAKES"}, {"GENERAL", "EV_HV"}},
		[]string{"", "", "", "", "EV_SAFE"}, 5)
	svc := newService()
	techName := map[string]string{f.techs[0]: "A", f.techs[1]: "B", f.techs[2]: "C", f.techs[3]: "D"}

	var got []string
	for i := 0; i < 2; i++ { // two oil changes at the same time
		res, err := svc.Book(ctx, f.req(i, svcOil, monday("10:00")))
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, techName[res.Appointment.Technician.ID])
	}
	// A first (only common skills). Then among B, C, D in the free pool, BRAKES has 2 holders
	// and EV has 1, so B or C goes before D. D (the only EV tech) stays free.
	// (A third oil change would be a genuine tie: with one of B/C taken, the other is the
	// last BRAKES tech just as D is the last EV tech. That's the heuristic working as designed.)
	if got[0] != "A" || got[1] == "D" {
		t.Fatalf("oil changes went to %v; D (only EV tech) should be kept free", got)
	}
	res, err := svc.Book(ctx, f.req(3, svcEV, monday("10:00")))
	if err != nil || techName[res.Appointment.Technician.ID] != "D" {
		t.Fatalf("EV job: %v %v", code(err), res.Appointment.Technician)
	}
	// The EV job must also get the EV bay, and oil changes must not have taken it.
	if res.Appointment.Bay.ID != f.bays[4] {
		t.Fatalf("EV job got bay %s, want the EV bay", res.Appointment.Bay.Name)
	}
}

func TestBook_NoAvailabilityWithSuggestions(t *testing.T) {
	f := newFixture(t, [][]string{{"GENERAL"}}, []string{""}, 2)
	svc := newService()
	if _, err := svc.Book(ctx, f.req(0, svcOil, monday("10:00"))); err != nil {
		t.Fatal(err)
	}
	_, err := svc.Book(ctx, f.req(1, svcOil, monday("10:00")))
	var e *booking.Error
	if !errors.As(err, &e) || e.Code != booking.CodeNoAvailability {
		t.Fatalf("got %v, want NO_AVAILABILITY", err)
	}
	sugg := e.Details["suggestions"].([]time.Time)
	// The only tech is busy 10:00-10:45 plus the 10-minute break, so the next start is 10:55.
	if len(sugg) == 0 || !sugg[0].Equal(monday("10:55")) {
		t.Fatalf("suggestions = %v, want first = 10:55", sugg)
	}
	if len(sugg) > 3 {
		t.Fatalf("at most 3 suggestions, got %d", len(sugg))
	}
	// A suggestion is a hint: booking it explicitly succeeds.
	if _, err := svc.Book(ctx, f.req(1, svcOil, sugg[0])); err != nil {
		t.Fatalf("booking the suggestion failed: %v", err)
	}
}

func TestCancel(t *testing.T) {
	f := newFixture(t, [][]string{{"GENERAL"}}, []string{""}, 2)
	svc := newService()
	res, _ := svc.Book(ctx, f.req(0, svcOil, monday("10:00")))
	reason := "customer called to reschedule"

	a, err := svc.Cancel(ctx, res.Appointment.ID, "CUSTOMER", &reason)
	if err != nil || a.Status != "CANCELLED" || *a.CancelledBy != "CUSTOMER" || *a.CancelReason != reason || a.CancelledAt == nil {
		t.Fatalf("cancel: %+v %v", a, err)
	}
	// Cancelling frees the slot: the constraints ignore CANCELLED rows (D1).
	if _, err := svc.Book(ctx, f.req(1, svcOil, monday("10:00"))); err != nil {
		t.Fatalf("rebooking a cancelled slot: %v", err)
	}
	// Cancelling again is a no-op that returns the same record.
	again, err := svc.Cancel(ctx, res.Appointment.ID, "DEALERSHIP", nil)
	if err != nil || *again.CancelledBy != "CUSTOMER" {
		t.Fatalf("second cancel changed the record: %+v %v", again, err)
	}
	// An appointment that has started can't be cancelled; a later one still can.
	morning, err := svc.Book(ctx, f.req(0, svcOil, monday("09:00")))
	if err != nil {
		t.Fatal(err)
	}
	afternoon, err := svc.Book(ctx, f.req(0, svcOil, monday("13:00")))
	if err != nil {
		t.Fatal(err)
	}
	late := newService(booking.WithClock(func() time.Time { return monday("10:30") }))
	if _, err := late.Cancel(ctx, morning.Appointment.ID, "CUSTOMER", nil); code(err) != booking.CodeAppointmentInPast {
		t.Fatalf("got %s, want APPOINTMENT_IN_PAST", code(err))
	}
	if _, err := late.Cancel(ctx, afternoon.Appointment.ID, "CUSTOMER", nil); err != nil {
		t.Fatalf("future appointment should cancel: %v", err)
	}
}

// Availability and booking must agree: every start the availability endpoint returns can be
// booked, and starts it leaves out (inside bookable hours) are rejected (D16, D19).
func TestAvailability_AgreesWithBooking(t *testing.T) {
	f := newFixture(t, [][]string{{"GENERAL"}, {"GENERAL", "BRAKES"}}, []string{"", ""}, 40)
	svc := newService()
	// Some existing bookings to carve up the day.
	for i, hhmm := range []string{"09:00", "09:30", "13:00", "14:20"} {
		if _, err := svc.Book(ctx, f.req(i, svcBrakes, monday(hhmm))); err != nil && code(err) != booking.CodeNoAvailability {
			t.Fatal(err)
		}
	}
	avail, err := svc.Availability(ctx, f.dealer, svcOil, schedule.Date{Year: 2030, Month: 1, Day: 7})
	if err != nil {
		t.Fatal(err)
	}
	if len(avail.Ranges) == 0 {
		t.Fatal("expected some availability")
	}

	v := 10
	for probe := monday("08:30"); probe.Before(monday("17:00")); probe = probe.Add(5 * time.Minute) {
		res, err := svc.Book(ctx, f.req(v, svcOil, probe))
		v++
		open := avail.Ranges.Contains(probe)
		switch {
		case open && err != nil:
			t.Fatalf("%s is in availability but booking failed: %s", probe.Format("15:04"), code(err))
		case !open && err == nil:
			t.Fatalf("%s is not in availability but booking succeeded", probe.Format("15:04"))
		case err == nil:
			// Undo, so the next probe sees the same state the availability was computed from.
			if _, err := svc.Cancel(ctx, res.Appointment.ID, "CUSTOMER", nil); err != nil {
				t.Fatal(err)
			}
		}
		if v == len(f.vehicles) {
			v = 10
		}
	}
}

func TestTimezone_LotusBay(t *testing.T) {
	// Seeded dealership in Asia/Ho_Chi_Minh (UTC+7), open 08:00-12:00 and 13:30-17:30 local.
	const lotus = "d0000000-0000-0000-0000-000000000004"
	const olivia, golf = "cc000000-0000-0000-0000-000000000001", "ca000000-0000-0000-0000-000000000001"
	svc := newService()
	hcm, _ := time.LoadLocation("Asia/Ho_Chi_Minh")

	r := booking.BookRequest{IdempotencyKey: "tz-1", CustomerID: olivia, VehicleID: golf, DealershipID: lotus, ServiceTypeID: svcOil,
		Start: time.Date(2030, 1, 7, 8, 0, 0, 0, hcm)} // 08:00 local = 01:00 UTC
	res, err := svc.Book(ctx, r)
	if err != nil {
		t.Fatalf("08:00 local should be bookable: %v", err)
	}
	if got := res.Appointment.Start.UTC().Format("15:04"); got != "01:00" {
		t.Fatalf("stored start = %s UTC, want 01:00", got)
	}
	r.IdempotencyKey, r.Start = "tz-2", time.Date(2030, 1, 7, 7, 30, 0, 0, hcm)
	if _, err := svc.Book(ctx, r); code(err) != booking.CodeOutsideBookableHours {
		t.Fatalf("07:30 local is before opening: got %s", code(err))
	}
}
