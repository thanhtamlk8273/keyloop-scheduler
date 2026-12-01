// Package store is the Postgres implementation of booking.Store, using pgx and hand-written
// SQL (D9). Range columns are read as lower()/upper() pairs so no range types leak into Go.
package store

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"keyloop-scheduler/internal/booking"
	"keyloop-scheduler/internal/schedule"
)

// Store implements booking.Store.
type Store struct {
	pool *pgxpool.Pool
}

// New wraps a connection pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var _ booking.Store = (*Store)(nil)

// Postgres error codes and constraint names we translate into domain errors (D1, D7, D8).
const (
	pgExclusionViolation = "23P01"
	pgUniqueViolation    = "23505"
	pgDeadlockDetected   = "40P01"
	pgSerialization      = "40001"
)

var constraintErrors = map[string]error{
	"appointment_technician_excl":     booking.ErrTechnicianConflict,
	"appointment_bay_excl":            booking.ErrBayConflict,
	"appointment_vehicle_excl":        booking.ErrVehicleConflict,
	"appointment_idempotency_key_key": booking.ErrDuplicateIdempotent,
}

func translate(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	switch pgErr.Code {
	case pgExclusionViolation, pgUniqueViolation:
		if domainErr, ok := constraintErrors[pgErr.ConstraintName]; ok {
			return domainErr
		}
	case pgDeadlockDetected, pgSerialization:
		// Backstop: should not happen with ordered locks, but if it does it is a lost race,
		// not a failure. The service retries it like any other conflict.
		return booking.ErrTransientConflict
	}
	return err
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return booking.ErrNotFound
	}
	return err
}

// --- reference data ---------------------------------------------------------------------

const dealershipCols = `id::text, name, address, timezone, buffer_minutes, min_lead_minutes`

func scanDealership(row pgx.Row) (booking.Dealership, error) {
	var d booking.Dealership
	var buffer, lead int
	if err := row.Scan(&d.ID, &d.Name, &d.Address, &d.Timezone, &buffer, &lead); err != nil {
		return d, err
	}
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return d, fmt.Errorf("dealership %s has invalid timezone %q: %w", d.ID, d.Timezone, err)
	}
	d.Location = loc
	d.Buffer = time.Duration(buffer) * time.Minute
	d.Lead = time.Duration(lead) * time.Minute
	return d, nil
}

func (s *Store) GetDealership(ctx context.Context, id string) (booking.Dealership, error) {
	d, err := scanDealership(s.pool.QueryRow(ctx, `SELECT `+dealershipCols+` FROM dealership WHERE id = $1`, id))
	return d, notFound(err)
}

func (s *Store) ListDealerships(ctx context.Context) ([]booking.Dealership, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+dealershipCols+` FROM dealership ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []booking.Dealership
	for rows.Next() {
		d, err := scanDealership(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

const serviceTypeCols = `id::text, code, name, duration_minutes, required_skill::text, required_bay_capability::text`

func scanServiceType(row pgx.Row) (booking.ServiceType, error) {
	var st booking.ServiceType
	var mins int
	err := row.Scan(&st.ID, &st.Code, &st.Name, &mins, &st.RequiredSkill, &st.RequiredBayCapability)
	st.Duration = time.Duration(mins) * time.Minute
	return st, err
}

func (s *Store) GetServiceType(ctx context.Context, id string) (booking.ServiceType, error) {
	st, err := scanServiceType(s.pool.QueryRow(ctx, `SELECT `+serviceTypeCols+` FROM service_type WHERE id = $1`, id))
	return st, notFound(err)
}

func (s *Store) ListServiceTypes(ctx context.Context, dealershipID string) ([]booking.ServiceType, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+serviceTypeCols+`
		FROM service_type st JOIN dealership_service_type dst ON dst.service_type_id = st.id
		WHERE dst.dealership_id = $1 ORDER BY st.name`, dealershipID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []booking.ServiceType
	for rows.Next() {
		st, err := scanServiceType(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func (s *Store) IsServiceOffered(ctx context.Context, dealershipID, serviceTypeID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM dealership_service_type WHERE dealership_id = $1 AND service_type_id = $2)`,
		dealershipID, serviceTypeID).Scan(&ok)
	return ok, err
}

func (s *Store) CustomerExists(ctx context.Context, id string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM customer WHERE id = $1)`, id).Scan(&ok)
	return ok, err
}

const vehicleCols = `id::text, customer_id::text, vin, make, model`

func (s *Store) GetVehicle(ctx context.Context, id string) (booking.Vehicle, error) {
	var v booking.Vehicle
	err := s.pool.QueryRow(ctx, `SELECT `+vehicleCols+` FROM vehicle WHERE id = $1`, id).
		Scan(&v.ID, &v.CustomerID, &v.VIN, &v.Make, &v.Model)
	return v, notFound(err)
}

func (s *Store) ListVehicles(ctx context.Context, customerID string) ([]booking.Vehicle, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+vehicleCols+` FROM vehicle WHERE customer_id = $1 ORDER BY make, model`, customerID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (booking.Vehicle, error) {
		var v booking.Vehicle
		err := r.Scan(&v.ID, &v.CustomerID, &v.VIN, &v.Make, &v.Model)
		return v, err
	})
}

// --- scheduling state ---------------------------------------------------------------------

const busyQuery = `
	SELECT technician_id::text, bay_id::text, lower(blocked_window), upper(blocked_window)
	FROM appointment
	WHERE dealership_id = $1 AND status <> 'CANCELLED' AND blocked_window && tstzrange($2, $3, '[)')`

// LoadState sends all state queries in a single pgx batch: one network round trip (D18, D19).
func (s *Store) LoadState(ctx context.Context, dealershipID string, from, to time.Time) (booking.State, error) {
	var st booking.State
	batch := &pgx.Batch{}

	batch.Queue(`
		SELECT weekday, (EXTRACT(HOUR FROM start_local) * 60 + EXTRACT(MINUTE FROM start_local))::int,
		                (EXTRACT(HOUR FROM end_local)   * 60 + EXTRACT(MINUTE FROM end_local))::int
		FROM bookable_segment WHERE dealership_id = $1 ORDER BY weekday, start_local`, dealershipID).
		Query(func(rows pgx.Rows) error {
			for rows.Next() {
				var wd, start, end int
				if err := rows.Scan(&wd, &start, &end); err != nil {
					return err
				}
				st.Segments = append(st.Segments, schedule.Segment{Weekday: time.Weekday(wd), Start: schedule.Clock(start), End: schedule.Clock(end)})
			}
			return rows.Err()
		})

	batch.Queue(`SELECT id::text, name, skills::text[] FROM technician WHERE dealership_id = $1 ORDER BY id`, dealershipID).
		Query(func(rows pgx.Rows) error {
			for rows.Next() {
				var t booking.Technician
				if err := rows.Scan(&t.ID, &t.Name, &t.Skills); err != nil {
					return err
				}
				st.Technicians = append(st.Technicians, t)
			}
			return rows.Err()
		})

	batch.Queue(`SELECT id::text, name, capability::text FROM service_bay WHERE dealership_id = $1 ORDER BY id`, dealershipID).
		Query(func(rows pgx.Rows) error {
			for rows.Next() {
				var b booking.Bay
				if err := rows.Scan(&b.ID, &b.Name, &b.Capability); err != nil {
					return err
				}
				st.Bays = append(st.Bays, b)
			}
			return rows.Err()
		})

	batch.Queue(busyQuery, dealershipID, from, to).Query(func(rows pgx.Rows) error {
		var err error
		st.Busy, err = collectBusy(rows)
		return err
	})

	if err := s.pool.SendBatch(ctx, batch).Close(); err != nil {
		return booking.State{}, err
	}
	return st, nil
}

func (s *Store) LoadBusy(ctx context.Context, dealershipID string, from, to time.Time) ([]booking.Busy, error) {
	rows, err := s.pool.Query(ctx, busyQuery, dealershipID, from, to)
	if err != nil {
		return nil, err
	}
	return collectBusy(rows)
}

func collectBusy(rows pgx.Rows) ([]booking.Busy, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (booking.Busy, error) {
		var b booking.Busy
		err := r.Scan(&b.TechnicianID, &b.BayID, &b.Window.Start, &b.Window.End)
		return b, err
	})
}

// --- appointments -------------------------------------------------------------------------

// InsertAppointment inserts inside a short transaction that first takes advisory locks on the
// technician, bay and vehicle being booked, always in ascending lock-key order.
//
// Why: an exclusion constraint inserts its index entry first and checks for conflicts after,
// so two concurrent overlapping inserts can each wait on the other's uncommitted entry and
// deadlock (40P01). Postgres only breaks that after deadlock_timeout (1s), which cascades
// badly under contention (found by the race suite). Locking the contended resources in a
// fixed order makes conflicting inserts queue instead: the second one then sees the first's
// committed row and fails fast with 23P01. Locks are per resource, so unrelated bookings never
// wait on each other, and they are released at commit.
//
// The exclusion constraint is still the guarantee: these locks only order the work.
func (s *Store) InsertAppointment(ctx context.Context, a booking.NewAppointment) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, key := range lockKeys("technician:"+a.TechnicianID, "bay:"+a.BayID, "vehicle:"+a.VehicleID) {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, key); err != nil {
			return "", translate(err)
		}
	}

	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO appointment (dealership_id, customer_id, vehicle_id, service_type_id, technician_id, bay_id,
		                         appointment_window, blocked_window, idempotency_key, request_hash)
		VALUES ($1, $2, $3, $4, $5, $6, tstzrange($7, $8, '[)'), tstzrange($7, $9, '[)'), $10, $11)
		RETURNING id::text`,
		a.DealershipID, a.CustomerID, a.VehicleID, a.ServiceTypeID, a.TechnicianID, a.BayID,
		a.Appointment.Start, a.Appointment.End, a.Blocked.End, a.IdempotencyKey, a.RequestHash,
	).Scan(&id)
	if err != nil {
		return "", translate(err)
	}
	return id, translate(tx.Commit(ctx))
}

// lockKeys hashes resource names to advisory-lock keys and sorts them. Every transaction
// acquires locks in the same global order, so lock waits can never form a cycle.
func lockKeys(names ...string) []int64 {
	keys := make([]int64, 0, len(names))
	for _, n := range names {
		h := fnv.New64a()
		_, _ = h.Write([]byte(n))
		keys = append(keys, int64(h.Sum64()))
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

const appointmentSelect = `
	SELECT a.id::text, a.status::text, a.dealership_id::text, d.timezone, a.customer_id::text,
	       v.id::text, v.customer_id::text, v.vin, v.make, v.model,
	       st.id::text, st.code, st.name, st.duration_minutes, st.required_skill::text, st.required_bay_capability::text,
	       t.id::text, t.name, b.id::text, b.name,
	       lower(a.appointment_window), upper(a.appointment_window),
	       a.cancelled_by::text, a.cancelled_at, a.cancel_reason, a.created_at, a.request_hash
	FROM appointment a
	JOIN dealership d    ON d.id = a.dealership_id
	JOIN vehicle v       ON v.id = a.vehicle_id
	JOIN service_type st ON st.id = a.service_type_id
	JOIN technician t    ON t.id = a.technician_id
	JOIN service_bay b   ON b.id = a.bay_id`

func scanAppointment(row pgx.Row) (booking.Appointment, error) {
	var a booking.Appointment
	var mins int
	err := row.Scan(&a.ID, &a.Status, &a.DealershipID, &a.Timezone, &a.CustomerID,
		&a.Vehicle.ID, &a.Vehicle.CustomerID, &a.Vehicle.VIN, &a.Vehicle.Make, &a.Vehicle.Model,
		&a.ServiceType.ID, &a.ServiceType.Code, &a.ServiceType.Name, &mins, &a.ServiceType.RequiredSkill, &a.ServiceType.RequiredBayCapability,
		&a.Technician.ID, &a.Technician.Name, &a.Bay.ID, &a.Bay.Name,
		&a.Start, &a.End, &a.CancelledBy, &a.CancelledAt, &a.CancelReason, &a.CreatedAt, &a.RequestHash)
	a.ServiceType.Duration = time.Duration(mins) * time.Minute
	return a, err
}

func (s *Store) GetAppointment(ctx context.Context, id string) (booking.Appointment, error) {
	a, err := scanAppointment(s.pool.QueryRow(ctx, appointmentSelect+` WHERE a.id = $1`, id))
	return a, notFound(err)
}

func (s *Store) GetAppointmentByKey(ctx context.Context, key string) (booking.Appointment, error) {
	a, err := scanAppointment(s.pool.QueryRow(ctx, appointmentSelect+` WHERE a.idempotency_key = $1`, key))
	return a, notFound(err)
}

func (s *Store) CancelAppointment(ctx context.Context, id, by string, reason *string, at time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE appointment SET status = 'CANCELLED', cancelled_by = $2, cancelled_at = $3, cancel_reason = $4
		WHERE id = $1 AND status = 'CONFIRMED'`, id, by, at, reason)
	return tag.RowsAffected() == 1, err
}

func (s *Store) ListAppointments(ctx context.Context, dealershipID string, from, to time.Time, status *string) ([]booking.Appointment, error) {
	rows, err := s.pool.Query(ctx, appointmentSelect+`
		WHERE a.dealership_id = $1
		  AND lower(a.appointment_window) >= $2 AND lower(a.appointment_window) < $3
		  AND ($4::appointment_status IS NULL OR a.status = $4::appointment_status)
		ORDER BY lower(a.appointment_window), t.name`, dealershipID, from, to, status)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (booking.Appointment, error) { return scanAppointment(r) })
}
