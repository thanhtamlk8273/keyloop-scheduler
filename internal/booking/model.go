// Package booking is the application service: it validates requests, loads the
// dealership's state, applies the pure rules from package schedule, and binds the result
// in the database, retrying on race conflicts (D1, D11, D19).
package booking

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"keyloop-scheduler/internal/schedule"
)

// Dealership with its scheduling settings.
type Dealership struct {
	ID       string
	Name     string
	Address  string
	Timezone string
	Location *time.Location
	Buffer   time.Duration // rest break between jobs (D2)
	Lead     time.Duration // minimum lead time (D8)
}

// ServiceType is a kind of job and what it requires.
type ServiceType struct {
	ID                    string
	Code                  string
	Name                  string
	Duration              time.Duration
	RequiredSkill         string
	RequiredBayCapability *string // nil = any bay
}

// Vehicle owned by a customer.
type Vehicle struct {
	ID         string
	CustomerID string
	VIN        string
	Make       string
	Model      string
}

// Technician with skills (D12).
type Technician struct {
	ID     string
	Name   string
	Skills []string
}

// Bay with at most one capability (D11).
type Bay struct {
	ID         string
	Name       string
	Capability *string
}

// Busy is the blocked window of one non-cancelled appointment.
type Busy struct {
	TechnicianID string
	BayID        string
	Window       schedule.Interval
}

// State is everything the rules need for one dealership over a time range, loaded in
// one round trip (D18, D19).
type State struct {
	Segments    []schedule.Segment
	Technicians []Technician
	Bays        []Bay
	Busy        []Busy
}

// Ref is a named reference.
type Ref struct {
	ID   string
	Name string
}

// Appointment as read back from the database.
type Appointment struct {
	ID           string
	Status       string // CONFIRMED | CANCELLED
	DealershipID string
	Timezone     string
	CustomerID   string
	Vehicle      Vehicle
	ServiceType  ServiceType
	Technician   Ref
	Bay          Ref
	Start, End   time.Time // appointment window; the buffer is internal and not exposed (D14)
	CancelledBy  *string
	CancelledAt  *time.Time
	CancelReason *string
	CreatedAt    time.Time
	RequestHash  string
}

// NewAppointment is what gets inserted.
type NewAppointment struct {
	DealershipID, CustomerID, VehicleID, ServiceTypeID string
	TechnicianID, BayID                                string
	Appointment, Blocked                               schedule.Interval
	IdempotencyKey, RequestHash                        string
}

// Errors returned by Store implementations.
var (
	ErrNotFound            = errors.New("not found")
	ErrTechnicianConflict  = errors.New("technician already booked in that window")
	ErrBayConflict         = errors.New("bay already booked in that window")
	ErrVehicleConflict     = errors.New("vehicle already booked in that window")
	ErrDuplicateIdempotent = errors.New("idempotency key already used")
	ErrTransientConflict   = errors.New("transient concurrency conflict, safe to retry")
)

// Store is the persistence port. The Postgres implementation lives in package store.
type Store interface {
	GetDealership(ctx context.Context, id string) (Dealership, error)
	GetServiceType(ctx context.Context, id string) (ServiceType, error)
	IsServiceOffered(ctx context.Context, dealershipID, serviceTypeID string) (bool, error)
	CustomerExists(ctx context.Context, id string) (bool, error)
	GetVehicle(ctx context.Context, id string) (Vehicle, error)

	// LoadState returns segments, technicians, bays, and the busy windows overlapping [from, to).
	LoadState(ctx context.Context, dealershipID string, from, to time.Time) (State, error)
	// LoadBusy reloads only the busy windows overlapping [from, to).
	LoadBusy(ctx context.Context, dealershipID string, from, to time.Time) ([]Busy, error)

	// InsertAppointment returns the new ID, or one of the conflict errors above.
	InsertAppointment(ctx context.Context, a NewAppointment) (string, error)
	GetAppointment(ctx context.Context, id string) (Appointment, error)
	GetAppointmentByKey(ctx context.Context, key string) (Appointment, error)
	// CancelAppointment cancels a CONFIRMED appointment; it reports false if it was not CONFIRMED.
	CancelAppointment(ctx context.Context, id, by string, reason *string, at time.Time) (bool, error)
	ListAppointments(ctx context.Context, dealershipID string, from, to time.Time, status *string) ([]Appointment, error)

	ListDealerships(ctx context.Context) ([]Dealership, error)
	ListServiceTypes(ctx context.Context, dealershipID string) ([]ServiceType, error)
	ListVehicles(ctx context.Context, customerID string) ([]Vehicle, error)
}

// BookRequest is a booking request after HTTP decoding.
type BookRequest struct {
	IdempotencyKey string
	CustomerID     string
	VehicleID      string
	DealershipID   string
	ServiceTypeID  string
	Start          time.Time
}

// Hash fingerprints the request body, used to detect "same key, different body" (D7).
func (r BookRequest) Hash() string {
	s := fmt.Sprintf("%s|%s|%s|%s|%s", r.CustomerID, r.VehicleID, r.DealershipID, r.ServiceTypeID, r.Start.UTC().Format(time.RFC3339))
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// BookResult is a successful booking.
type BookResult struct {
	Appointment Appointment
	Replayed    bool // true when an earlier request with the same key is returned (D7)
	Attempts    int  // insert attempts, more than 1 means race retries happened
}

// AvailabilityResult lists the open start ranges for one dealership-local date (D19).
type AvailabilityResult struct {
	Dealership Dealership
	Date       schedule.Date
	Ranges     schedule.Set // half-open at minute precision: latest start = End - 1m
}
