// Package integration tests the booking service and HTTP API against a real Postgres
// started with testcontainers. The guarantees under test (exclusion constraints, race
// behaviour) only exist in the database, so mocks would prove nothing (D9, D16).
package integration

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"keyloop-scheduler/internal/booking"
	"keyloop-scheduler/internal/store"
	"keyloop-scheduler/migrations"
)

var pool *pgxpool.Pool

// Fixed clock for all tests: far from the seed data (which is relative to the real date),
// so tests never collide with seeded appointments.
var testNow = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

// monday is 2030-01-07, a Monday. Fixture dealerships use Europe/London, which is UTC in winter.
func monday(hhmm string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", "2030-01-07 "+hhmm)
	if err != nil {
		panic(err)
	}
	return t
}

// Seeded service types (migrations/00002_seed.sql).
const (
	svcOil       = "5e000000-0000-0000-0000-000000000001" // 45 min, GENERAL
	svcBrakes    = "5e000000-0000-0000-0000-000000000002" // 90 min, BRAKES
	svcAlignment = "5e000000-0000-0000-0000-000000000003" // 60 min, ALIGNMENT + ALIGNMENT_RIG bay
	svcEV        = "5e000000-0000-0000-0000-000000000004" // 120 min, EV_HV + EV_SAFE bay
)

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("skipping integration tests in -short mode")
		os.Exit(0)
	}
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx, "postgres:17",
		tcpostgres.WithDatabase("scheduler"),
		tcpostgres.WithUsername("scheduler"),
		tcpostgres.WithPassword("scheduler"),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, "start postgres container (is Docker running?):", err)
		return 1
	}
	defer func() { _ = testcontainers.TerminateContainer(ctr) }()

	url, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := migrations.Up(ctx, url); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// The pool must be at least as large as the number of concurrent goroutines in the race
	// tests. A small pool would queue requests and serialise them, and the race tests would
	// pass without testing anything (D16).
	cfg.MaxConns = 80
	pool, err = pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer pool.Close()
	return m.Run()
}

// newService returns a booking service on the shared pool with the fixed test clock.
func newService(opts ...booking.Option) *booking.Service {
	return newServiceWithStore(store.New(pool), opts...)
}

func newServiceWithStore(st booking.Store, opts ...booking.Option) *booking.Service {
	return booking.New(st, append([]booking.Option{booking.WithClock(func() time.Time { return testNow })}, opts...)...)
}

// --- fixtures -------------------------------------------------------------------------------

// fixture is a fresh dealership created for one test, so tests are isolated from each
// other and from the seed data.
type fixture struct {
	dealer   string
	techs    []string // IDs in the order given
	bays     []string
	customer string
	vehicles []string
}

// newFixture creates a Europe/London dealership open Mon-Sat 08:30-12:00 and 13:00-17:00,
// with a 10-minute buffer, 60-minute lead time, all four services, and the given
// technicians (skill lists) and bays ("" = general bay, else a capability).
func newFixture(t *testing.T, techSkills [][]string, bayCaps []string, nVehicles int) fixture {
	t.Helper()
	ctx := context.Background()
	f := fixture{dealer: uuid.NewString(), customer: uuid.NewString()}

	exec(t, `INSERT INTO dealership (id, name, address, timezone) VALUES ($1, $2, 'Test Street', 'Europe/London')`, f.dealer, "Fixture "+t.Name())
	exec(t, `INSERT INTO bookable_segment (dealership_id, weekday, start_local, end_local)
	         SELECT $1, wd, s, e FROM generate_series(1, 6) wd,
	         (VALUES (time '08:30', time '12:00'), (time '13:00', time '17:00')) AS seg(s, e)`, f.dealer)
	exec(t, `INSERT INTO dealership_service_type SELECT $1, id FROM service_type`, f.dealer)
	for i, skills := range techSkills {
		id := uuid.NewString()
		exec(t, `INSERT INTO technician (id, dealership_id, name, skills) VALUES ($1, $2, $3, $4::text[]::skill[])`, id, f.dealer, fmt.Sprintf("Tech %d", i+1), skills)
		f.techs = append(f.techs, id)
	}
	for i, c := range bayCaps {
		id := uuid.NewString()
		var capability any
		if c != "" {
			capability = c
		}
		exec(t, `INSERT INTO service_bay (id, dealership_id, name, capability) VALUES ($1, $2, $3, $4::bay_capability)`, id, f.dealer, fmt.Sprintf("Bay %d", i+1), capability)
		f.bays = append(f.bays, id)
	}
	exec(t, `INSERT INTO customer (id, name, email) VALUES ($1, 'Fixture Customer', $2)`, f.customer, f.customer+"@example.com")
	for i := 0; i < nVehicles; i++ {
		id := uuid.NewString()
		vin := ("FIX" + uuid.NewString()[:8] + fmt.Sprintf("%06d", i))[:17]
		exec(t, `INSERT INTO vehicle (id, customer_id, vin, make, model) VALUES ($1, $2, $3, 'Test', 'Car')`, id, f.customer, vin)
		f.vehicles = append(f.vehicles, id)
	}
	_ = ctx
	return f
}

func exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("fixture SQL failed: %v\n%s", err, sql)
	}
}

// req builds a booking request for vehicle i of the fixture.
func (f fixture) req(vehicle int, svc string, start time.Time) booking.BookRequest {
	return booking.BookRequest{
		IdempotencyKey: uuid.NewString(),
		CustomerID:     f.customer,
		VehicleID:      f.vehicles[vehicle],
		DealershipID:   f.dealer,
		ServiceTypeID:  svc,
		Start:          start,
	}
}

// --- helpers ------------------------------------------------------------------------------

// code returns "OK" for nil, the domain error code, or "ERR: ..." for unexpected errors.
func code(err error) string {
	if err == nil {
		return "OK"
	}
	var e *booking.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return "ERR: " + err.Error()
}

// race runs f(0..n-1) in n goroutines released at the same instant by a barrier, so they
// collide instead of trickling in one at a time (D16).
func race(n int, f func(i int)) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			f(i)
		}()
	}
	close(start)
	wg.Wait()
}

// assertInvariant checks the database state, not the responses: no two non-cancelled
// appointments overlap for the same technician, bay (blocked windows) or vehicle
// (appointment windows). It runs after every race test (D16).
func assertInvariant(t *testing.T) {
	t.Helper()
	var violations int
	err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM appointment a JOIN appointment b ON a.id < b.id
		WHERE a.status <> 'CANCELLED' AND b.status <> 'CANCELLED' AND (
		      (a.technician_id = b.technician_id AND a.blocked_window && b.blocked_window)
		   OR (a.bay_id        = b.bay_id        AND a.blocked_window && b.blocked_window)
		   OR (a.vehicle_id    = b.vehicle_id    AND a.appointment_window && b.appointment_window))`).Scan(&violations)
	if err != nil {
		t.Fatal(err)
	}
	if violations != 0 {
		t.Fatalf("INVARIANT VIOLATED: %d overlapping appointment pairs in the database", violations)
	}
}

func countConfirmed(t *testing.T, dealer string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM appointment WHERE dealership_id = $1 AND status = 'CONFIRMED'`, dealer).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func tally(codes []string) map[string]int {
	m := map[string]int{}
	for _, c := range codes {
		m[c]++
	}
	return m
}

func newStoreForTest() booking.Store { return store.New(pool) }
