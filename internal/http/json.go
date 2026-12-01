package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"keyloop-scheduler/internal/booking"
	"keyloop-scheduler/internal/schedule"
)

// statusFor maps domain error codes to HTTP status codes (D14).
var statusFor = map[string]int{
	booking.CodeInvalidRequest:         http.StatusBadRequest,
	booking.CodeIdempotencyKeyRequired: http.StatusBadRequest,
	booking.CodeNotFound:               http.StatusNotFound,
	booking.CodeNoAvailability:         http.StatusConflict,
	booking.CodeVehicleAlreadyBooked:   http.StatusConflict,
	booking.CodeIdempotencyKeyReused:   http.StatusUnprocessableEntity,
	booking.CodeOutsideBookableHours:   http.StatusUnprocessableEntity,
	booking.CodeLeadTimeViolation:      http.StatusUnprocessableEntity,
	booking.CodeBeyondHorizon:          http.StatusUnprocessableEntity,
	booking.CodeVehicleNotOwned:        http.StatusUnprocessableEntity,
	booking.CodeServiceNotOffered:      http.StatusUnprocessableEntity,
	booking.CodeAppointmentInPast:      http.StatusUnprocessableEntity,
	booking.CodeUnavailable:            http.StatusServiceUnavailable,
}

type errorBody struct {
	Error   string         `json:"error"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string, details map[string]any) {
	writeJSON(w, status, errorBody{Error: code, Message: msg, Details: details})
}

// writeDomainError renders any error from the service: domain errors with their code, a
// timeout or DB outage as 503, anything else as 500 without leaking internals.
// It returns the code it used, for metrics and logs.
func writeDomainError(w http.ResponseWriter, err error) string {
	var e *booking.Error
	switch {
	case errors.As(err, &e):
		writeError(w, statusFor[e.Code], e.Code, e.Message, renderDetails(e.Details, e.Location))
		return e.Code
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		writeError(w, http.StatusServiceUnavailable, booking.CodeUnavailable, "the request timed out; please retry", nil)
		return booking.CodeUnavailable
	default:
		writeError(w, http.StatusInternalServerError, "INTERNAL", "internal error", nil)
		return "INTERNAL"
	}
}

// renderDetails formats instants in details as UTC + dealership-local pairs (D5).
func renderDetails(d map[string]any, loc *time.Location) map[string]any {
	if d == nil {
		return nil
	}
	out := map[string]any{}
	if loc != nil {
		out["timezone"] = loc.String() // same response field as before
	}
	for k, v := range d {
		switch x := v.(type) {
		case time.Time:
			out[k] = instant(x, loc)
		case []time.Time:
			list := make([]instantJSON, len(x))
			for i, t := range x {
				list[i] = instant(t, loc)
			}
			out[k] = list
		default:
			out[k] = v
		}
	}
	return out
}

// --- response shapes ----------------------------------------------------------------------

type instantJSON struct {
	UTC   time.Time `json:"utc"`
	Local string    `json:"local"`
}

func instant(t time.Time, loc *time.Location) instantJSON {
	if loc == nil {
		loc = time.UTC
	}
	return instantJSON{UTC: t.UTC(), Local: t.In(loc).Format(time.RFC3339)}
}

type windowJSON struct {
	Start      time.Time `json:"start"`
	End        time.Time `json:"end"`
	StartLocal string    `json:"startLocal"`
	EndLocal   string    `json:"endLocal"`
	Timezone   string    `json:"timezone"`
}

type refJSON struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type vehicleJSON struct {
	ID    string `json:"id"`
	VIN   string `json:"vin"`
	Make  string `json:"make"`
	Model string `json:"model"`
}

type serviceTypeJSON struct {
	ID                    string  `json:"id"`
	Code                  string  `json:"code"`
	Name                  string  `json:"name"`
	DurationMinutes       int     `json:"durationMinutes"`
	RequiredSkill         string  `json:"requiredSkill"`
	RequiredBayCapability *string `json:"requiredBayCapability"`
}

type cancellationJSON struct {
	CancelledBy string    `json:"cancelledBy"`
	CancelledAt time.Time `json:"cancelledAt"`
	Reason      *string   `json:"reason"`
}

type appointmentJSON struct {
	ID           string            `json:"id"`
	Status       string            `json:"status"`
	DealershipID string            `json:"dealershipId"`
	CustomerID   string            `json:"customerId"`
	Vehicle      vehicleJSON       `json:"vehicle"`
	ServiceType  serviceTypeJSON   `json:"serviceType"`
	Technician   refJSON           `json:"technician"`
	Bay          refJSON           `json:"bay"`
	Window       windowJSON        `json:"window"`
	Cancellation *cancellationJSON `json:"cancellation"`
	CreatedAt    time.Time         `json:"createdAt"`
}

func toServiceType(st booking.ServiceType) serviceTypeJSON {
	return serviceTypeJSON{ID: st.ID, Code: st.Code, Name: st.Name, DurationMinutes: int(st.Duration.Minutes()),
		RequiredSkill: st.RequiredSkill, RequiredBayCapability: st.RequiredBayCapability}
}

func toAppointment(a booking.Appointment) appointmentJSON {
	loc, err := time.LoadLocation(a.Timezone)
	if err != nil {
		loc = time.UTC
	}
	out := appointmentJSON{
		ID: a.ID, Status: a.Status, DealershipID: a.DealershipID, CustomerID: a.CustomerID,
		Vehicle:     vehicleJSON{ID: a.Vehicle.ID, VIN: a.Vehicle.VIN, Make: a.Vehicle.Make, Model: a.Vehicle.Model},
		ServiceType: toServiceType(a.ServiceType),
		Technician:  refJSON(a.Technician),
		Bay:         refJSON(a.Bay),
		Window: windowJSON{Start: a.Start.UTC(), End: a.End.UTC(),
			StartLocal: a.Start.In(loc).Format(time.RFC3339), EndLocal: a.End.In(loc).Format(time.RFC3339), Timezone: a.Timezone},
		CreatedAt: a.CreatedAt.UTC(),
	}
	if a.Status == "CANCELLED" && a.CancelledBy != nil && a.CancelledAt != nil {
		out.Cancellation = &cancellationJSON{CancelledBy: *a.CancelledBy, CancelledAt: a.CancelledAt.UTC(), Reason: a.CancelReason}
	}
	return out
}

type startRangeJSON struct {
	EarliestStart      time.Time `json:"earliestStart"`
	LatestStart        time.Time `json:"latestStart"`
	EarliestStartLocal string    `json:"earliestStartLocal"`
	LatestStartLocal   string    `json:"latestStartLocal"`
}

// toRanges converts the half-open minute-precision set into inclusive earliest/latest
// starts (D19): latest = End - 1 minute.
func toRanges(set schedule.Set, loc *time.Location) []startRangeJSON {
	out := make([]startRangeJSON, 0, len(set))
	for _, r := range set {
		latest := r.End.Add(-time.Minute)
		out = append(out, startRangeJSON{
			EarliestStart: r.Start.UTC(), LatestStart: latest.UTC(),
			EarliestStartLocal: r.Start.In(loc).Format(time.RFC3339), LatestStartLocal: latest.In(loc).Format(time.RFC3339),
		})
	}
	return out
}
