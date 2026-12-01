package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"keyloop-scheduler/internal/booking"
	"keyloop-scheduler/internal/schedule"
)

type bookRequestJSON struct {
	CustomerID    uuid.UUID `json:"customerId"` // decoding rejects non-UUIDs
	VehicleID     uuid.UUID `json:"vehicleId"`
	DealershipID  uuid.UUID `json:"dealershipId"`
	ServiceTypeID uuid.UUID `json:"serviceTypeId"`
	Start         time.Time `json:"start"` // decoding requires RFC 3339 with an offset
}

// createAppointment: POST /api/v1/appointments (D13, D14).
func (s *Server) createAppointment(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 255 {
		s.metrics.BookingOutcome("unknown", "rejected", booking.CodeIdempotencyKeyRequired)
		writeError(w, http.StatusBadRequest, booking.CodeIdempotencyKeyRequired,
			"the Idempotency-Key header is required (1-255 characters); generate one per booking attempt and reuse it on retry", nil)
		return
	}

	var body bookRequestJSON
	if err := decode(r, &body); err != nil {
		s.metrics.BookingOutcome("unknown", "rejected", booking.CodeInvalidRequest)
		writeError(w, http.StatusBadRequest, booking.CodeInvalidRequest, err.Error(), nil)
		return
	}
	req, err := body.toDomain(key)
	if err != nil {
		s.metrics.BookingOutcome("unknown", "rejected", booking.CodeInvalidRequest)
		writeError(w, http.StatusBadRequest, booking.CodeInvalidRequest, err.Error(), nil)
		return
	}

	res, err := s.svc.Book(r.Context(), req)
	if err != nil {
		code := writeDomainError(w, err)
		result := "rejected"
		if code == booking.CodeUnavailable || code == "INTERNAL" {
			result = "failed"
		}
		s.metrics.BookingOutcome(dealershipLabel(req.DealershipID, err), result, code)
		level := s.log.InfoContext
		if result == "failed" {
			level = s.log.ErrorContext
		}
		level(r.Context(), "booking outcome", "dealership_id", req.DealershipID, "service_type_id", req.ServiceTypeID,
			"result", result, "reason", code, "error", err.Error())
		return
	}

	reason, status := "created", http.StatusCreated
	if res.Replayed {
		reason, status = "replayed", http.StatusOK
	}
	s.metrics.BookingOutcome(req.DealershipID, "success", reason)
	s.log.InfoContext(r.Context(), "booking outcome", "dealership_id", req.DealershipID, "service_type_id", req.ServiceTypeID,
		"result", "success", "reason", reason, "attempts", res.Attempts,
		"appointment_id", res.Appointment.ID, "technician_id", res.Appointment.Technician.ID, "bay_id", res.Appointment.Bay.ID)
	w.Header().Set("Location", "/api/v1/appointments/"+res.Appointment.ID)
	writeJSON(w, status, toAppointment(res.Appointment))
}

// dealershipLabel keeps the metric label set bounded: a dealership ID is only used as a
// label once the service has confirmed the dealership exists (D15).
func dealershipLabel(id string, err error) string {
	var e *booking.Error
	if errors.As(err, &e) && (e.Code == booking.CodeNotFound && e.Details["resource"] == "dealership" || e.Code == booking.CodeInvalidRequest) {
		return "unknown"
	}
	return id
}

// toDomain only checks presence: encoding/json already parsed the UUIDs and the timestamp,
// and a missing field decodes to its zero value.
func (b bookRequestJSON) toDomain(key string) (booking.BookRequest, error) {
	if b.CustomerID == uuid.Nil || b.VehicleID == uuid.Nil || b.DealershipID == uuid.Nil ||
		b.ServiceTypeID == uuid.Nil || b.Start.IsZero() {
		return booking.BookRequest{}, errors.New("customerId, vehicleId, dealershipId, serviceTypeId and start are required")
	}
	return booking.BookRequest{IdempotencyKey: key, CustomerID: b.CustomerID.String(), VehicleID: b.VehicleID.String(),
		DealershipID: b.DealershipID.String(), ServiceTypeID: b.ServiceTypeID.String(), Start: b.Start}, nil
}

// getAppointment: GET /api/v1/appointments/{id}.
func (s *Server) getAppointment(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	a, err := s.svc.GetAppointment(r.Context(), id)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toAppointment(a))
}

type cancelRequestJSON struct {
	CancelledBy string  `json:"cancelledBy"`
	Reason      *string `json:"reason"`
}

// cancelAppointment: POST /api/v1/appointments/{id}/cancel (D14, D15).
func (s *Server) cancelAppointment(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var body cancelRequestJSON
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, booking.CodeInvalidRequest, err.Error(), nil)
		return
	}
	if body.CancelledBy != "CUSTOMER" && body.CancelledBy != "DEALERSHIP" {
		writeError(w, http.StatusBadRequest, booking.CodeInvalidRequest, `cancelledBy must be "CUSTOMER" or "DEALERSHIP"`, nil)
		return
	}
	a, err := s.svc.Cancel(r.Context(), id, body.CancelledBy, body.Reason)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	s.log.InfoContext(r.Context(), "appointment cancelled", "appointment_id", a.ID, "dealership_id", a.DealershipID, "cancelled_by", body.CancelledBy)
	writeJSON(w, http.StatusOK, toAppointment(a))
}

// availability: GET /api/v1/dealerships/{id}/availability?serviceTypeId=&date= (D14, D19).
func (s *Server) availability(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	svcID := r.URL.Query().Get("serviceTypeId")
	if _, err := uuid.Parse(svcID); err != nil {
		writeError(w, http.StatusBadRequest, booking.CodeInvalidRequest, "serviceTypeId query parameter must be a UUID", nil)
		return
	}
	date, ok := queryDate(w, r)
	if !ok {
		return
	}
	res, err := s.svc.Availability(r.Context(), id, svcID, date)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"dealershipId":  res.Dealership.ID,
		"serviceTypeId": svcID,
		"date":          date.String(),
		"timezone":      res.Dealership.Timezone,
		"ranges":        toRanges(res.Ranges, res.Dealership.Location),
	})
}

// dayAppointments: GET /api/v1/dealerships/{id}/appointments?date=[&status=] (D14).
func (s *Server) dayAppointments(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	date, ok := queryDate(w, r)
	if !ok {
		return
	}
	var status *string
	if st := r.URL.Query().Get("status"); st != "" {
		if st != "CONFIRMED" && st != "CANCELLED" {
			writeError(w, http.StatusBadRequest, booking.CodeInvalidRequest, "status must be CONFIRMED or CANCELLED", nil)
			return
		}
		status = &st
	}
	d, list, err := s.svc.DayAppointments(r.Context(), id, date, status)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	out := make([]appointmentJSON, 0, len(list))
	for _, a := range list {
		out = append(out, toAppointment(a))
	}
	writeJSON(w, http.StatusOK, map[string]any{"dealershipId": d.ID, "date": date.String(), "timezone": d.Timezone, "appointments": out})
}

// listDealerships: GET /api/v1/dealerships.
func (s *Server) listDealerships(w http.ResponseWriter, r *http.Request) {
	list, err := s.svc.ListDealerships(r.Context())
	if err != nil {
		writeDomainError(w, err)
		return
	}
	type dealershipJSON struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Address  string `json:"address"`
		Timezone string `json:"timezone"`
	}
	out := make([]dealershipJSON, 0, len(list))
	for _, d := range list {
		out = append(out, dealershipJSON{d.ID, d.Name, d.Address, d.Timezone})
	}
	writeJSON(w, http.StatusOK, out)
}

// listServiceTypes: GET /api/v1/dealerships/{id}/service-types.
func (s *Server) listServiceTypes(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	list, err := s.svc.ListServiceTypes(r.Context(), id)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	out := make([]serviceTypeJSON, 0, len(list))
	for _, st := range list {
		out = append(out, toServiceType(st))
	}
	writeJSON(w, http.StatusOK, out)
}

// listVehicles: GET /api/v1/customers/{id}/vehicles.
func (s *Server) listVehicles(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r)
	if !ok {
		return
	}
	list, err := s.svc.ListVehicles(r.Context(), id)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	out := make([]vehicleJSON, 0, len(list))
	for _, v := range list {
		out = append(out, vehicleJSON{v.ID, v.VIN, v.Make, v.Model})
	}
	writeJSON(w, http.StatusOK, out)
}

// --- request helpers ----------------------------------------------------------------------

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("invalid JSON body: " + err.Error())
	}
	return nil
}

func pathUUID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		writeError(w, http.StatusBadRequest, booking.CodeInvalidRequest, "path id must be a UUID", nil)
		return "", false
	}
	return id, true
}

func queryDate(w http.ResponseWriter, r *http.Request) (schedule.Date, bool) {
	d, err := schedule.ParseDate(r.URL.Query().Get("date"))
	if err != nil {
		writeError(w, http.StatusBadRequest, booking.CodeInvalidRequest, "date query parameter must be YYYY-MM-DD (dealership-local)", nil)
		return schedule.Date{}, false
	}
	return d, true
}
