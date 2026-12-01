package booking

import (
	"fmt"
	"time"
)

// Error codes returned to clients (D14). The HTTP layer maps each code to a status.
const (
	CodeInvalidRequest         = "INVALID_REQUEST"
	CodeIdempotencyKeyRequired = "IDEMPOTENCY_KEY_REQUIRED"
	CodeNotFound               = "NOT_FOUND"
	CodeNoAvailability         = "NO_AVAILABILITY"
	CodeVehicleAlreadyBooked   = "VEHICLE_ALREADY_BOOKED"
	CodeIdempotencyKeyReused   = "IDEMPOTENCY_KEY_REUSED"
	CodeOutsideBookableHours   = "OUTSIDE_BOOKABLE_HOURS"
	CodeLeadTimeViolation      = "LEAD_TIME_VIOLATION"
	CodeBeyondHorizon          = "BEYOND_HORIZON"
	CodeVehicleNotOwned        = "VEHICLE_NOT_OWNED"
	CodeServiceNotOffered      = "SERVICE_NOT_OFFERED"
	CodeAppointmentInPast      = "APPOINTMENT_IN_PAST"
	CodeUnavailable            = "UNAVAILABLE"
)

// Error is a domain error with a stable code, a human message and optional details.
// Location is set when Details hold times, so they can be shown in dealership-local time (D5).
type Error struct {
	Code     string
	Message  string
	Details  map[string]any
	Location *time.Location
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func newErr(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func notFound(what, id string) *Error {
	return &Error{Code: CodeNotFound, Message: what + " not found", Details: map[string]any{"resource": what, "id": id}}
}
