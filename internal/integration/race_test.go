package integration

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"keyloop-scheduler/internal/booking"
)

// Race suite (D16). Each test releases its goroutines through a barrier, checks the
// responses, and then checks the database itself with assertInvariant.
// Run repeatedly with: make test-race  (go test -race -count=20 -run Race ...)

// countingObserver records conflict retries per resource. "unknown" means the database
// aborted a transaction to break contention (40P01): the deadlock backstop.
type countingObserver struct{ tech, bay, unknown atomic.Int64 }

func (o *countingObserver) ConflictRetry(r string) {
	switch r {
	case "technician":
		o.tech.Add(1)
	case "bay":
		o.bay.Add(1)
	default:
		o.unknown.Add(1)
	}
}
func (o *countingObserver) Candidates(string, int)      {}
func (o *countingObserver) Cancellation(string, string) {}

// bookConcurrently fires n booking requests built by mk(i) at the same instant.
func bookConcurrently(svc *booking.Service, n int, mk func(i int) booking.BookRequest) (codes []string, ids []string) {
	codes, ids = make([]string, n), make([]string, n)
	race(n, func(i int) {
		res, err := svc.Book(context.Background(), mk(i))
		codes[i] = code(err)
		if err == nil {
			ids[i] = res.Appointment.ID
		}
	})
	return codes, ids
}

func TestRace_R1_LastSlotOneTechOneBay(t *testing.T) {
	// The only EV tech and the only EV bay: exactly one of 50 simultaneous EV bookings wins.
	f := newFixture(t, [][]string{{"GENERAL"}, {"GENERAL", "EV_HV"}}, []string{"", "EV_SAFE"}, 50)
	codes, _ := bookConcurrently(newService(), 50, func(i int) booking.BookRequest { return f.req(i, svcEV, monday("10:00")) })

	got := tally(codes)
	if got["OK"] != 1 || got[booking.CodeNoAvailability] != 49 {
		t.Fatalf("want 1 OK + 49 NO_AVAILABILITY, got %v", got)
	}
	if n := countConfirmed(t, f.dealer); n != 1 {
		t.Fatalf("%d rows in DB, want 1", n)
	}
	assertInvariant(t)
}

func TestRace_R2_ThreeTechsThreeBays(t *testing.T) {
	f := newFixture(t, [][]string{{"GENERAL"}, {"GENERAL"}, {"GENERAL"}}, []string{"", "", ""}, 50)
	codes, _ := bookConcurrently(newService(), 50, func(i int) booking.BookRequest { return f.req(i, svcOil, monday("10:00")) })

	got := tally(codes)
	// A loser may give up with UNAVAILABLE if it loses more than MaxAttempts races in a row;
	// that's the designed transient outcome. Everything else must be NO_AVAILABILITY.
	if got["OK"] != 3 || got["OK"]+got[booking.CodeNoAvailability]+got[booking.CodeUnavailable] != 50 {
		t.Fatalf("want exactly 3 OK, rest NO_AVAILABILITY/UNAVAILABLE, got %v", got)
	}
	var distinctTechs, distinctBays int
	_ = pool.QueryRow(ctx, `SELECT count(DISTINCT technician_id), count(DISTINCT bay_id) FROM appointment WHERE dealership_id = $1 AND status = 'CONFIRMED'`, f.dealer).
		Scan(&distinctTechs, &distinctBays)
	if distinctTechs != 3 || distinctBays != 3 {
		t.Fatalf("winners must use 3 different techs and bays, got %d techs, %d bays", distinctTechs, distinctBays)
	}
	assertInvariant(t)
}

func TestRace_R3_PartiallyOverlappingStarts(t *testing.T) {
	// One tech, one bay; oil = 45 min + 10 min buffer. Starts every 15 minutes overlap their neighbours.
	f := newFixture(t, [][]string{{"GENERAL"}}, []string{""}, 40)
	starts := []string{"08:30", "08:45", "09:00", "09:15", "09:30", "09:45", "10:00", "10:15", "10:30", "10:45"}
	codes, _ := bookConcurrently(newService(), 40, func(i int) booking.BookRequest {
		return f.req(i, svcOil, monday(starts[i%len(starts)]))
	})
	if tally(codes)["OK"] == 0 {
		t.Fatalf("expected some bookings to succeed: %v", tally(codes))
	}
	for _, c := range codes {
		if c != "OK" && c != booking.CodeNoAvailability {
			t.Fatalf("unexpected outcome %s", c)
		}
	}
	assertInvariant(t)
}

func TestRace_R4_BufferBoundary(t *testing.T) {
	// Existing 10:00-10:45 oil change, blocked until 10:55. Concurrent requests for 10:50
	// (inside the break) and 10:55 (exactly at the end of the break) with the only tech.
	f := newFixture(t, [][]string{{"GENERAL"}}, []string{"", ""}, 41)
	svc := newService()
	if _, err := svc.Book(ctx, f.req(40, svcOil, monday("10:00"))); err != nil {
		t.Fatal(err)
	}
	codes, _ := bookConcurrently(svc, 40, func(i int) booking.BookRequest {
		if i%2 == 0 {
			return f.req(i, svcOil, monday("10:50"))
		}
		return f.req(i, svcOil, monday("10:55"))
	})
	for i, c := range codes {
		if i%2 == 0 && c == "OK" {
			t.Fatal("a 10:50 booking succeeded inside the 10-minute break")
		}
	}
	if tally(codes)["OK"] != 1 {
		t.Fatalf("exactly one 10:55 booking should win, got %v", tally(codes))
	}
	assertInvariant(t)
}

func TestRace_R5_ContendedBayOnly(t *testing.T) {
	// Plenty of technicians, a single bay: exactly one wins; the retry path must drop the
	// lost resource rather than give up.
	f := newFixture(t, [][]string{{"GENERAL"}, {"GENERAL"}, {"GENERAL"}, {"GENERAL"}, {"GENERAL"}}, []string{""}, 50)
	obs := &countingObserver{}
	codes, _ := bookConcurrently(newService(booking.WithObserver(obs)), 50, func(i int) booking.BookRequest {
		return f.req(i, svcOil, monday("10:00"))
	})
	got := tally(codes)
	if got["OK"] != 1 || got["OK"]+got[booking.CodeNoAvailability]+got[booking.CodeUnavailable] != 50 {
		t.Fatalf("want exactly 1 OK, got %v", got)
	}
	if obs.bay.Load()+obs.tech.Load() == 0 {
		t.Fatal("expected conflict retries under contention; were the goroutines really concurrent?")
	}
	t.Logf("outcomes %v; conflict retries: technician=%d bay=%d deadlock-backstop=%d", got, obs.tech.Load(), obs.bay.Load(), obs.unknown.Load())
	if obs.unknown.Load() != 0 {
		t.Errorf("ordered advisory locks should prevent deadlocks entirely; backstop fired %d times", obs.unknown.Load())
	}
	assertInvariant(t)
}

func TestRace_R6_SameIdempotencyKey(t *testing.T) {
	f := newFixture(t, [][]string{{"GENERAL"}, {"GENERAL"}}, []string{"", ""}, 1)
	key := uuid.NewString()
	codes, ids := bookConcurrently(newService(), 20, func(int) booking.BookRequest {
		r := f.req(0, svcOil, monday("10:00"))
		r.IdempotencyKey = key
		return r
	})
	for i := range codes {
		if codes[i] != "OK" || ids[i] != ids[0] {
			t.Fatalf("all 20 must return the same appointment: codes=%v ids=%v", tally(codes), ids)
		}
	}
	if n := countConfirmed(t, f.dealer); n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}
	assertInvariant(t)
}

func TestRace_R7_SameVehicleOverlappingTimes(t *testing.T) {
	f := newFixture(t, [][]string{{"GENERAL"}, {"GENERAL"}, {"GENERAL"}, {"GENERAL"}}, []string{"", "", "", ""}, 1)
	// 45-minute jobs starting within 30 minutes of each other: every pair overlaps.
	// (An earlier version used 09:30 and 10:15, which only touch, so two bookings were
	// legitimately allowed. The repeated -count=20 run caught that test bug.)
	starts := []string{"10:00", "10:10", "10:20", "10:30"}
	codes, _ := bookConcurrently(newService(), 20, func(i int) booking.BookRequest {
		return f.req(0, svcOil, monday(starts[i%len(starts)]))
	})
	got := tally(codes)
	if got["OK"] != 1 || got["OK"]+got[booking.CodeVehicleAlreadyBooked] != 20 {
		t.Fatalf("one car can't be in two bays at once: got %v", got)
	}
	assertInvariant(t)
}

func TestRace_R8_CancelVersusBook(t *testing.T) {
	f := newFixture(t, [][]string{{"GENERAL"}}, []string{""}, 21)
	svc := newService()
	first, err := svc.Book(ctx, f.req(20, svcOil, monday("10:00")))
	if err != nil {
		t.Fatal(err)
	}
	codes := make([]string, 21)
	race(21, func(i int) {
		if i == 20 {
			_, err := svc.Cancel(ctx, first.Appointment.ID, "DEALERSHIP", nil)
			codes[i] = code(err)
			return
		}
		_, err := svc.Book(ctx, f.req(i, svcOil, monday("10:00")))
		codes[i] = code(err)
	})
	if codes[20] != "OK" {
		t.Fatalf("cancel failed: %s", codes[20])
	}
	// Whatever the interleaving, at most one confirmed appointment holds the slot.
	if n := countConfirmed(t, f.dealer); n > 1 {
		t.Fatalf("%d confirmed appointments in one slot", n)
	}
	t.Logf("outcomes %v", tally(codes[:20]))
	assertInvariant(t)
}

// alwaysConflict simulates a pathological race: every insert loses.
type alwaysConflict struct {
	booking.Store
	inserts atomic.Int32
}

func (s *alwaysConflict) InsertAppointment(context.Context, booking.NewAppointment) (string, error) {
	s.inserts.Add(1)
	return "", booking.ErrTechnicianConflict
}

func TestRace_R9_RetriesExhausted(t *testing.T) {
	var techs [][]string
	for i := 0; i < 10; i++ {
		techs = append(techs, []string{"GENERAL"})
	}
	f := newFixture(t, techs, []string{""}, 1)
	st := &alwaysConflict{Store: newStoreForTest()}
	_, err := newServiceWithStore(st).Book(ctx, f.req(0, svcOil, monday("10:00")))
	if code(err) != booking.CodeUnavailable {
		t.Fatalf("got %s, want UNAVAILABLE (transient) after max attempts", code(err))
	}
	if n := st.inserts.Load(); n != int32(booking.DefaultConfig().MaxAttempts) {
		t.Fatalf("%d insert attempts, want %d", n, booking.DefaultConfig().MaxAttempts)
	}
	if n := countConfirmed(t, f.dealer); n != 0 {
		t.Fatalf("partial rows left behind: %d", n)
	}
}

func TestRace_R10_DatabaseRejectsOverlapWithoutTheApp(t *testing.T) {
	// Bypass the service entirely: the guarantee lives in Postgres (D1).
	f := newFixture(t, [][]string{{"GENERAL"}}, []string{"", ""}, 2)
	ins := func(vehicle int, bay string, key string) error {
		_, err := pool.Exec(ctx, `
			INSERT INTO appointment (dealership_id, customer_id, vehicle_id, service_type_id, technician_id, bay_id,
			                         appointment_window, blocked_window, idempotency_key, request_hash)
			VALUES ($1, $2, $3, $4, $5, $6, tstzrange($7, $8), tstzrange($7, $9), $10, 'raw')`,
			f.dealer, f.customer, f.vehicles[vehicle], svcOil, f.techs[0], bay,
			monday("10:00"), monday("10:45"), monday("10:55"), key)
		return err
	}
	errs := make([]error, 10)
	race(10, func(i int) { errs[i] = ins(i%2, f.bays[i%2], uuid.NewString()) })
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("raw concurrent inserts: %d succeeded, want exactly 1", ok)
	}
	assertInvariant(t)
}

func TestRace_R11_RandomisedStress(t *testing.T) {
	f := newFixture(t,
		[][]string{{"GENERAL"}, {"GENERAL", "BRAKES"}, {"GENERAL", "ALIGNMENT"}, {"GENERAL", "EV_HV"}, {"GENERAL", "BRAKES", "ALIGNMENT"}},
		[]string{"", "", "ALIGNMENT_RIG", "EV_SAFE"}, 30)
	svc := newService()
	services := []string{svcOil, svcBrakes, svcAlignment, svcEV}
	allowed := map[string]bool{"OK": true, booking.CodeNoAvailability: true, booking.CodeOutsideBookableHours: true,
		booking.CodeVehicleAlreadyBooked: true, booking.CodeUnavailable: true}

	var mu sync.Mutex
	var created []string
	outcomes := map[string]int{}
	const workers, opsPerWorker = 16, 25

	race(workers, func(w int) {
		rng := rand.New(rand.NewPCG(uint64(w), 42))
		for op := 0; op < opsPerWorker; op++ {
			var c string
			mu.Lock()
			cancel := len(created) > 0 && rng.IntN(5) == 0
			var victim string
			if cancel {
				victim = created[rng.IntN(len(created))]
			}
			mu.Unlock()

			if cancel {
				_, err := svc.Cancel(ctx, victim, []string{"CUSTOMER", "DEALERSHIP"}[rng.IntN(2)], nil)
				c = "cancel:" + code(err)
			} else {
				start := monday("08:30").Add(time.Duration(rng.IntN(100)) * 5 * time.Minute)
				res, err := svc.Book(ctx, f.req(rng.IntN(len(f.vehicles)), services[rng.IntN(len(services))], start))
				c = code(err)
				if !allowed[c] {
					t.Errorf("unexpected booking outcome: %s", c)
				}
				if err == nil {
					mu.Lock()
					created = append(created, res.Appointment.ID)
					mu.Unlock()
				}
			}
			mu.Lock()
			outcomes[c]++
			mu.Unlock()
		}
	})
	if outcomes["cancel:OK"] == 0 || outcomes["OK"] == 0 {
		t.Fatalf("stress run did too little to be meaningful: %v", outcomes)
	}
	for k := range outcomes {
		if k != "cancel:OK" && len(k) > 7 && k[:7] == "cancel:" {
			t.Errorf("unexpected cancel outcome %s", k)
		}
	}
	t.Logf("outcomes: %v", fmt.Sprint(outcomes))
	assertInvariant(t)
}
