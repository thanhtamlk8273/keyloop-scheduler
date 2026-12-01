package booking

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"keyloop-scheduler/internal/schedule"
)

// Config holds the global policy knobs (D6, D8, D11). Per-dealership settings
// (buffer, lead time) live in the database.
type Config struct {
	BookingHorizon    time.Duration // latest bookable start, relative to now (D8)
	SuggestionHorizon time.Duration // how far ahead to look for suggestions (D6)
	SuggestionCount   int           // max suggestions in a NO_AVAILABILITY response (D6)
	MaxAttempts       int           // insert attempts before giving up with UNAVAILABLE (D11, D19)
}

// DefaultConfig returns the agreed defaults.
func DefaultConfig() Config {
	return Config{
		BookingHorizon:    90 * 24 * time.Hour,
		SuggestionHorizon: 7 * 24 * time.Hour,
		SuggestionCount:   3,
		MaxAttempts:       5,
	}
}

// Observer receives domain events for metrics (D15). Booking outcomes are counted by
// the HTTP layer, which sees every request including invalid ones.
type Observer interface {
	ConflictRetry(resource string)        // a race was lost on "technician" or "bay"
	Candidates(resource string, n int)    // free qualified resources found for a request
	Cancellation(dealershipID, by string) // an appointment was cancelled
}

type noopObserver struct{}

func (noopObserver) ConflictRetry(string)        {}
func (noopObserver) Candidates(string, int)      {}
func (noopObserver) Cancellation(string, string) {}

// Service is the booking application service.
type Service struct {
	store  Store
	scorer schedule.Scorer
	obs    Observer
	cfg    Config
	now    func() time.Time
	log    *slog.Logger
	tracer trace.Tracer
}

// Option configures a Service.
type Option func(*Service)

func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }
func WithScorer(sc schedule.Scorer) Option  { return func(s *Service) { s.scorer = sc } }
func WithObserver(o Observer) Option        { return func(s *Service) { s.obs = o } }
func WithConfig(c Config) Option            { return func(s *Service) { s.cfg = c } }
func WithLogger(l *slog.Logger) Option      { return func(s *Service) { s.log = l } }

// New builds a Service with the D11 windowed-rarity scorer and default config.
func New(store Store, opts ...Option) *Service {
	s := &Service{
		store:  store,
		scorer: schedule.WindowedRarity{},
		obs:    noopObserver{},
		cfg:    DefaultConfig(),
		now:    time.Now,
		log:    slog.Default(),
		tracer: otel.Tracer("keyloop-scheduler/booking"),
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Book books an appointment: idempotency → validate → load → decide → insert, retrying on
// race conflicts (D1, D7, D8, D11, D13, D19).
func (s *Service) Book(ctx context.Context, req BookRequest) (BookResult, error) {
	ctx, span := s.tracer.Start(ctx, "booking.Book", trace.WithAttributes(attribute.String("dealership_id", req.DealershipID)))
	defer span.End()

	hash := req.Hash()

	// Idempotency first: a retry must get its original booking back even if, say, the
	// lead time has passed since the first attempt (D7).
	existing, err := s.store.GetAppointmentByKey(ctx, req.IdempotencyKey)
	switch {
	case err == nil:
		return replay(existing, hash)
	case !errors.Is(err, ErrNotFound):
		return BookResult{}, err
	}

	d, svc, err := s.validate(ctx, req)
	if err != nil {
		return BookResult{}, err
	}

	job := schedule.Job{Duration: svc.Duration, Buffer: d.Buffer}
	appt, blocked := job.Windows(req.Start)

	now := s.now()
	if earliest := now.Add(d.Lead); req.Start.Before(earliest) {
		return BookResult{}, &Error{Code: CodeLeadTimeViolation, Message: "start is sooner than the dealership's minimum lead time",
			Details: map[string]any{"earliestStart": schedule.CeilMinute(earliest), "timezone": d.Timezone}}
	}
	if latest := now.Add(s.cfg.BookingHorizon); req.Start.After(latest) {
		return BookResult{}, &Error{Code: CodeBeyondHorizon, Message: "start is beyond the booking horizon",
			Details: map[string]any{"latestStart": latest.Truncate(time.Minute), "timezone": d.Timezone}}
	}

	_, loadSpan := s.tracer.Start(ctx, "booking.load_state")
	state, err := s.store.LoadState(ctx, d.ID, blocked.Start, blocked.End)
	loadSpan.End()
	if err != nil {
		return BookResult{}, err
	}

	segs := schedule.SegmentsOn(schedule.DateOf(req.Start, d.Location), d.Location, state.Segments)
	if !schedule.FitsSegment(segs, appt) {
		return BookResult{}, newErr(CodeOutsideBookableHours, "the appointment must fit entirely inside one block of the dealership's bookable hours")
	}

	return s.bind(ctx, req, hash, d, svc, state, appt, blocked)
}

// bind picks the best technician and bay and inserts, handling races (D11, D19):
//   - a conflict names the resource that lost the race: drop it, try the next candidate,
//     without reloading (stale data can only be too optimistic, and the DB catches that)
//   - when candidates run out, reload once (a cancellation may have freed something),
//     then answer NO_AVAILABILITY
//   - at most MaxAttempts inserts, then UNAVAILABLE (transient, unlike NO_AVAILABILITY)
func (s *Service) bind(ctx context.Context, req BookRequest, hash string, d Dealership, svc ServiceType,
	state State, appt, blocked schedule.Interval) (BookResult, error) {

	dropT, dropB := map[string]bool{}, map[string]bool{}
	reloaded := false
	attempts := 0

	for {
		tech, bay, nTech, nBay := s.pick(state, svc, blocked, dropT, dropB)
		if attempts == 0 && !reloaded {
			s.obs.Candidates("technician", nTech)
			s.obs.Candidates("bay", nBay)
		}

		if tech == "" || bay == "" {
			if !reloaded {
				busy, err := s.store.LoadBusy(ctx, d.ID, blocked.Start, blocked.End)
				if err != nil {
					return BookResult{}, err
				}
				state.Busy = busy
				clear(dropT)
				clear(dropB)
				reloaded = true
				continue
			}
			return BookResult{}, s.noAvailability(ctx, d, svc, req.Start)
		}

		if attempts == s.cfg.MaxAttempts {
			return BookResult{}, newErr(CodeUnavailable, "could not secure a slot after %d attempts due to concurrent bookings; please retry", attempts)
		}
		attempts++

		_, insSpan := s.tracer.Start(ctx, "booking.insert", trace.WithAttributes(attribute.Int("attempt", attempts)))
		id, err := s.store.InsertAppointment(ctx, NewAppointment{
			DealershipID: d.ID, CustomerID: req.CustomerID, VehicleID: req.VehicleID, ServiceTypeID: svc.ID,
			TechnicianID: tech, BayID: bay, Appointment: appt, Blocked: blocked,
			IdempotencyKey: req.IdempotencyKey, RequestHash: hash,
		})
		insSpan.End()

		switch {
		case err == nil:
			a, err := s.store.GetAppointment(ctx, id)
			if err != nil {
				return BookResult{}, err
			}
			return BookResult{Appointment: a, Attempts: attempts}, nil
		case errors.Is(err, ErrTechnicianConflict):
			dropT[tech] = true
			s.obs.ConflictRetry("technician")
			s.log.WarnContext(ctx, "booking race lost", "resource", "technician", "technician_id", tech, "attempt", attempts)
		case errors.Is(err, ErrBayConflict):
			dropB[bay] = true
			s.obs.ConflictRetry("bay")
			s.log.WarnContext(ctx, "booking race lost", "resource", "bay", "bay_id", bay, "attempt", attempts)
		case errors.Is(err, ErrTransientConflict):
			// The database aborted us to resolve contention; it doesn't say which resource.
			// Refresh busy time and pick again (this still counts as an attempt).
			s.obs.ConflictRetry("unknown")
			busy, lerr := s.store.LoadBusy(ctx, d.ID, blocked.Start, blocked.End)
			if lerr != nil {
				return BookResult{}, lerr
			}
			state.Busy = busy
		case errors.Is(err, ErrVehicleConflict):
			return BookResult{}, newErr(CodeVehicleAlreadyBooked, "this vehicle already has an appointment overlapping that time")
		case errors.Is(err, ErrDuplicateIdempotent):
			// A concurrent request with the same key won the insert: return its booking (D7).
			existing, err := s.store.GetAppointmentByKey(ctx, req.IdempotencyKey)
			if err != nil {
				return BookResult{}, err
			}
			return replay(existing, hash)
		default:
			return BookResult{}, err
		}
	}
}

// pick returns the best free qualified technician and the best free capable bay, each chosen
// independently (D11), plus how many qualified candidates of each were free.
func (s *Service) pick(state State, svc ServiceType, blocked schedule.Interval, dropT, dropB map[string]bool) (tech, bay string, nTech, nBay int) {
	techBusy, bayBusy := busyByResource(state.Busy)

	var poolT, qualT []schedule.Candidate
	for _, t := range state.Technicians {
		if dropT[t.ID] || !schedule.IsFree(techBusy[t.ID], blocked) {
			continue
		}
		c := schedule.Candidate{ID: t.ID, Tags: t.Skills}
		poolT = append(poolT, c)
		if slices.Contains(t.Skills, svc.RequiredSkill) {
			qualT = append(qualT, c)
		}
	}

	var poolB, qualB []schedule.Candidate
	for _, b := range state.Bays {
		if dropB[b.ID] || !schedule.IsFree(bayBusy[b.ID], blocked) {
			continue
		}
		c := schedule.Candidate{ID: b.ID, Tags: bayTags(b)}
		poolB = append(poolB, c)
		if bayCapable(b, svc) {
			qualB = append(qualB, c)
		}
	}

	if len(qualT) > 0 && len(qualB) > 0 {
		tech = s.scorer.Rank(qualT, poolT)[0].ID
		bay = s.scorer.Rank(qualB, poolB)[0].ID
	}
	return tech, bay, len(qualT), len(qualB)
}

func (s *Service) noAvailability(ctx context.Context, d Dealership, svc ServiceType, requested time.Time) error {
	ctx, span := s.tracer.Start(ctx, "booking.suggest")
	defer span.End()

	to := requested.Add(s.cfg.SuggestionHorizon)
	starts, err := s.availableStarts(ctx, d, svc, requested, to)
	if err != nil {
		return err
	}
	return &Error{
		Code:    CodeNoAvailability,
		Message: "no qualified technician and capable bay are free for that time",
		Details: map[string]any{
			"suggestions": schedule.Suggest(starts, requested, s.cfg.SuggestionCount),
			"timezone":    d.Timezone,
		},
	}
}

// Availability returns the open start ranges for a service on a dealership-local date (D19).
// It uses the same rules as booking, so every start it returns is bookable at the time of the call.
func (s *Service) Availability(ctx context.Context, dealershipID, serviceTypeID string, date schedule.Date) (AvailabilityResult, error) {
	ctx, span := s.tracer.Start(ctx, "booking.Availability")
	defer span.End()

	d, err := s.dealership(ctx, dealershipID)
	if err != nil {
		return AvailabilityResult{}, err
	}
	svc, err := s.offeredService(ctx, d.ID, serviceTypeID)
	if err != nil {
		return AvailabilityResult{}, err
	}
	from := date.Midnight(d.Location)
	to := date.AddDays(1).Midnight(d.Location)
	starts, err := s.availableStarts(ctx, d, svc, from, to)
	if err != nil {
		return AvailabilityResult{}, err
	}
	return AvailabilityResult{Dealership: d, Date: date, Ranges: starts}, nil
}

// availableStarts computes the bookable start times in [from, to) with one state load (D18, D19):
// (∪ qualified technicians' start ranges) ∩ (∪ capable bays' start ranges) ∩ policy window.
func (s *Service) availableStarts(ctx context.Context, d Dealership, svc ServiceType, from, to time.Time) (schedule.Set, error) {
	job := schedule.Job{Duration: svc.Duration, Buffer: d.Buffer}
	state, err := s.store.LoadState(ctx, d.ID, from, to.Add(job.Duration+job.Buffer))
	if err != nil {
		return nil, err
	}
	segs := schedule.SegmentsBetween(schedule.DateOf(from, d.Location), schedule.DateOf(to, d.Location), d.Location, state.Segments)

	techBusy, bayBusy := busyByResource(state.Busy)
	var techs, bays []schedule.Resource
	for _, t := range state.Technicians {
		if slices.Contains(t.Skills, svc.RequiredSkill) {
			techs = append(techs, schedule.Resource{ID: t.ID, Busy: techBusy[t.ID]})
		}
	}
	for _, b := range state.Bays {
		if bayCapable(b, svc) {
			bays = append(bays, schedule.Resource{ID: b.ID, Busy: bayBusy[b.ID]})
		}
	}

	starts := schedule.AvailableStarts(segs, techs, bays, job)
	starts = schedule.Intersect(starts, schedule.PolicyWindow(s.now(), d.Lead, s.cfg.BookingHorizon))
	return schedule.Intersect(starts, schedule.Set{{Start: from, End: to}}), nil
}

// Cancel cancels an appointment, recording who cancelled it (D15). Cancelling an already
// cancelled appointment returns it unchanged, so retries are safe.
func (s *Service) Cancel(ctx context.Context, id, by string, reason *string) (Appointment, error) {
	a, err := s.store.GetAppointment(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Appointment{}, notFound("appointment", id)
	}
	if err != nil {
		return Appointment{}, err
	}
	if a.Status == "CANCELLED" {
		return a, nil
	}
	now := s.now()
	if !a.Start.After(now) {
		return Appointment{}, newErr(CodeAppointmentInPast, "the appointment has already started")
	}
	changed, err := s.store.CancelAppointment(ctx, id, by, reason, now)
	if err != nil {
		return Appointment{}, err
	}
	if changed {
		s.obs.Cancellation(a.DealershipID, by)
	}
	return s.store.GetAppointment(ctx, id)
}

// GetAppointment fetches one appointment.
func (s *Service) GetAppointment(ctx context.Context, id string) (Appointment, error) {
	a, err := s.store.GetAppointment(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Appointment{}, notFound("appointment", id)
	}
	return a, err
}

// DayAppointments is the service advisor's view of one local day (D14).
func (s *Service) DayAppointments(ctx context.Context, dealershipID string, date schedule.Date, status *string) (Dealership, []Appointment, error) {
	d, err := s.dealership(ctx, dealershipID)
	if err != nil {
		return Dealership{}, nil, err
	}
	list, err := s.store.ListAppointments(ctx, d.ID, date.Midnight(d.Location), date.AddDays(1).Midnight(d.Location), status)
	return d, list, err
}

// ListDealerships returns reference data for clients.
func (s *Service) ListDealerships(ctx context.Context) ([]Dealership, error) {
	return s.store.ListDealerships(ctx)
}

// ListServiceTypes returns the services a dealership offers.
func (s *Service) ListServiceTypes(ctx context.Context, dealershipID string) ([]ServiceType, error) {
	if _, err := s.dealership(ctx, dealershipID); err != nil {
		return nil, err
	}
	return s.store.ListServiceTypes(ctx, dealershipID)
}

// ListVehicles returns a customer's vehicles.
func (s *Service) ListVehicles(ctx context.Context, customerID string) ([]Vehicle, error) {
	ok, err := s.store.CustomerExists(ctx, customerID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, notFound("customer", customerID)
	}
	return s.store.ListVehicles(ctx, customerID)
}

// validate runs the existence and relationship checks of D8, cheapest first.
func (s *Service) validate(ctx context.Context, req BookRequest) (Dealership, ServiceType, error) {
	ctx, span := s.tracer.Start(ctx, "booking.validate")
	defer span.End()

	if !req.Start.Equal(req.Start.Truncate(time.Minute)) {
		return Dealership{}, ServiceType{}, newErr(CodeInvalidRequest, "start must be a whole minute (seconds = 0)")
	}
	d, err := s.dealership(ctx, req.DealershipID)
	if err != nil {
		return Dealership{}, ServiceType{}, err
	}
	ok, err := s.store.CustomerExists(ctx, req.CustomerID)
	if err != nil {
		return Dealership{}, ServiceType{}, err
	}
	if !ok {
		return Dealership{}, ServiceType{}, notFound("customer", req.CustomerID)
	}
	v, err := s.store.GetVehicle(ctx, req.VehicleID)
	if errors.Is(err, ErrNotFound) {
		return Dealership{}, ServiceType{}, notFound("vehicle", req.VehicleID)
	}
	if err != nil {
		return Dealership{}, ServiceType{}, err
	}
	if v.CustomerID != req.CustomerID {
		return Dealership{}, ServiceType{}, newErr(CodeVehicleNotOwned, "the vehicle does not belong to this customer")
	}
	svc, err := s.offeredService(ctx, d.ID, req.ServiceTypeID)
	return d, svc, err
}

func (s *Service) dealership(ctx context.Context, id string) (Dealership, error) {
	d, err := s.store.GetDealership(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Dealership{}, notFound("dealership", id)
	}
	return d, err
}

func (s *Service) offeredService(ctx context.Context, dealershipID, serviceTypeID string) (ServiceType, error) {
	svc, err := s.store.GetServiceType(ctx, serviceTypeID)
	if errors.Is(err, ErrNotFound) {
		return ServiceType{}, notFound("service type", serviceTypeID)
	}
	if err != nil {
		return ServiceType{}, err
	}
	offered, err := s.store.IsServiceOffered(ctx, dealershipID, serviceTypeID)
	if err != nil {
		return ServiceType{}, err
	}
	if !offered {
		return ServiceType{}, newErr(CodeServiceNotOffered, "this dealership does not offer %s", svc.Code)
	}
	return svc, nil
}

func replay(existing Appointment, hash string) (BookResult, error) {
	if existing.RequestHash != hash {
		return BookResult{}, newErr(CodeIdempotencyKeyReused, "this Idempotency-Key was already used with a different request body")
	}
	return BookResult{Appointment: existing, Replayed: true}, nil
}

func busyByResource(busy []Busy) (tech, bay map[string][]schedule.Interval) {
	tech, bay = map[string][]schedule.Interval{}, map[string][]schedule.Interval{}
	for _, b := range busy {
		tech[b.TechnicianID] = append(tech[b.TechnicianID], b.Window)
		bay[b.BayID] = append(bay[b.BayID], b.Window)
	}
	return tech, bay
}

func bayTags(b Bay) []string {
	if b.Capability == nil {
		return nil
	}
	return []string{*b.Capability}
}

func bayCapable(b Bay, svc ServiceType) bool {
	return svc.RequiredBayCapability == nil || (b.Capability != nil && *b.Capability == *svc.RequiredBayCapability)
}
