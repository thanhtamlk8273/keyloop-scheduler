// Package observability holds metrics, tracing and logging setup (D15).
package observability

import (
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Metrics is the Prometheus instrumentation. Labels are restricted to bounded sets
// (route, status, dealership, result, reason, resource); customer and appointment IDs
// never become labels (D15).
type Metrics struct {
	Registry *prometheus.Registry

	httpRequests    *prometheus.CounterVec
	httpDuration    *prometheus.HistogramVec
	bookingRequests *prometheus.CounterVec
	cancellations   *prometheus.CounterVec
	conflictRetries *prometheus.CounterVec
	candidates      *prometheus.HistogramVec
}

// NewMetrics creates and registers all metrics on a private registry.
func NewMetrics() *Metrics {
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "http_requests_total", Help: "HTTP requests by route, method and status code.",
		}, []string{"route", "method", "status"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "http_request_duration_seconds", Help: "HTTP request latency by route.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
		}, []string{"route", "method"}),
		bookingRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "booking_requests_total",
			Help: "Booking requests by dealership and result: success (booked), rejected (the system worked, the answer was no) or failed (the system broke).",
		}, []string{"dealership", "result", "reason"}),
		cancellations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "booking_cancellations_total", Help: "Cancellations by dealership and who cancelled.",
		}, []string{"dealership", "cancelled_by"}),
		conflictRetries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "booking_conflict_retries_total", Help: "Booking races lost and retried, by contended resource (technician, bay, unknown).",
		}, []string{"resource"}),
		candidates: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "booking_candidates", Help: "Free qualified resources found per booking request. Low values mean a shop near capacity.",
			Buckets: []float64{0, 1, 2, 3, 5, 8, 13},
		}, []string{"resource"}),
	}
	m.Registry.MustRegister(m.httpRequests, m.httpDuration, m.bookingRequests, m.cancellations, m.conflictRetries, m.candidates,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}

// bookingReasons is the bounded set of (result, reason) pairs a booking can end with.
var bookingReasons = [][2]string{
	{"success", "created"}, {"success", "replayed"},
	{"rejected", "NO_AVAILABILITY"}, {"rejected", "VEHICLE_ALREADY_BOOKED"}, {"rejected", "OUTSIDE_BOOKABLE_HOURS"},
	{"rejected", "LEAD_TIME_VIOLATION"}, {"rejected", "BEYOND_HORIZON"}, {"rejected", "VEHICLE_NOT_OWNED"},
	{"rejected", "SERVICE_NOT_OFFERED"}, {"rejected", "IDEMPOTENCY_KEY_REUSED"}, {"rejected", "NOT_FOUND"},
	{"failed", "UNAVAILABLE"}, {"failed", "INTERNAL"},
}

// InitDealerships pre-creates every booking and cancellation series at zero for the known
// dealerships. Without this a counter series is born on its first increment already
// holding its value, so increase()/rate() can't see that first event, and a fresh system
// shows a 0 or NaN no-availability rate. Found while verifying the dashboard.
func (m *Metrics) InitDealerships(ids []string) {
	for _, id := range ids {
		for _, rr := range bookingReasons {
			m.bookingRequests.WithLabelValues(id, rr[0], rr[1])
		}
		m.cancellations.WithLabelValues(id, "CUSTOMER")
		m.cancellations.WithLabelValues(id, "DEALERSHIP")
	}
	for _, rr := range [][2]string{{"rejected", "INVALID_REQUEST"}, {"rejected", "IDEMPOTENCY_KEY_REQUIRED"}, {"rejected", "NOT_FOUND"}} {
		m.bookingRequests.WithLabelValues("unknown", rr[0], rr[1])
	}
	for _, r := range []string{"technician", "bay", "unknown"} {
		m.conflictRetries.WithLabelValues(r)
	}
}

// ObserveHTTP records one HTTP request.
func (m *Metrics) ObserveHTTP(route, method string, status int, d time.Duration) {
	m.httpRequests.WithLabelValues(route, method, strconv.Itoa(status)).Inc()
	m.httpDuration.WithLabelValues(route, method).Observe(d.Seconds())
}

// BookingOutcome records the result of one booking request (D15).
func (m *Metrics) BookingOutcome(dealership, result, reason string) {
	m.bookingRequests.WithLabelValues(dealership, result, reason).Inc()
}

// ConflictRetry implements booking.Observer.
func (m *Metrics) ConflictRetry(resource string) { m.conflictRetries.WithLabelValues(resource).Inc() }

// Candidates implements booking.Observer.
func (m *Metrics) Candidates(resource string, n int) {
	m.candidates.WithLabelValues(resource).Observe(float64(n))
}

// Cancellation implements booking.Observer.
func (m *Metrics) Cancellation(dealership, by string) {
	m.cancellations.WithLabelValues(dealership, by).Inc()
}

// RegisterPool publishes the app's own Postgres connection-pool statistics (in use, idle, max,
// waits for a free connection) on /metrics. It reads pool.Stat() in memory and never queries the
// database. Used to tell "pool starved" apart from "database slow".
func (m *Metrics) RegisterPool(pool *pgxpool.Pool) {
	gauge := func(name, help string, f func(*pgxpool.Stat) float64) prometheus.Collector {
		return prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help}, func() float64 { return f(pool.Stat()) })
	}
	m.Registry.MustRegister(
		gauge("db_pool_acquired_conns", "Connections currently in use.", func(s *pgxpool.Stat) float64 { return float64(s.AcquiredConns()) }),
		gauge("db_pool_idle_conns", "Idle connections.", func(s *pgxpool.Stat) float64 { return float64(s.IdleConns()) }),
		gauge("db_pool_max_conns", "Maximum pool size.", func(s *pgxpool.Stat) float64 { return float64(s.MaxConns()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "db_pool_empty_acquire_total", Help: "Acquires that had to wait for a connection."},
			func() float64 { return float64(pool.Stat().EmptyAcquireCount()) }),
	)
}
