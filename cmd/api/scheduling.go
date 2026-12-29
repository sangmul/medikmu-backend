package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	appointmentsstore "github.com/sangmul/medikmu-backend/internal/appointments/store"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	scheduledomain "github.com/sangmul/medikmu-backend/internal/schedule/domain"
	scheduleservice "github.com/sangmul/medikmu-backend/internal/schedule/service"
	"github.com/sangmul/medikmu-backend/internal/schedule/slots"
	schedulestore "github.com/sangmul/medikmu-backend/internal/schedule/store"
)

// scheduling holds the two modules that depend on each other: the schedule (hours, leave, slots) needs the existing
// appointments to cut slots and count affected visits, and appointments need the schedule's leave and hours to
// validate a booking. Neither imports the other; the adapters below implement each side's port.
type scheduling struct {
	schedule     *scheduleservice.Service
	appointments *appointmentsservice.Service
	// bookingDir and bookingFamily connect the patient app's bookings (#27) to the doctor directory and the family module;
	// main sets them (a stack built without them answers 503 on /bookings).
	bookingDir    *bookingDirectory
	bookingFamily *bookingFamily
}

// newScheduling builds both services on pool and connects them. scheduleOpts and appointmentOpts let tests inject a
// clock.
func newScheduling(pool *pgxpool.Pool, rec audit.Recorder, scheduleOpts []scheduleservice.Option, appointmentOpts []appointmentsservice.Option) scheduling {
	src := &scheduleAppointments{}
	sched := scheduleservice.New(schedulestore.New(pool), rec, append([]scheduleservice.Option{scheduleservice.WithAppointments(src)}, scheduleOpts...)...)
	dir, fam := &bookingDirectory{}, &bookingFamily{}
	appts := appointmentsservice.New(appointmentsstore.New(pool), rec,
		append([]appointmentsservice.Option{appointmentsservice.WithSchedule(appointmentSchedule{sched}),
			appointmentsservice.WithDirectory(dir), appointmentsservice.WithFamily(fam)}, appointmentOpts...)...)
	src.svc = appts
	return scheduling{schedule: sched, appointments: appts, bookingDir: dir, bookingFamily: fam}
}

// scheduleAppointments adapts the appointments service to the schedule module's Appointments port (busy intervals for
// slots, booked visits for affected_appointments).
type scheduleAppointments struct{ svc *appointmentsservice.Service }

var _ scheduledomain.Appointments = (*scheduleAppointments)(nil)

func (a *scheduleAppointments) Busy(ctx context.Context, facilityID, doctorID string, from, to time.Time) ([]slots.Interval, error) {
	ivs, err := a.svc.Busy(ctx, facilityID, doctorID, from, to)
	if err != nil {
		return nil, err
	}
	out := make([]slots.Interval, 0, len(ivs))
	for _, iv := range ivs {
		out = append(out, slots.Interval{Start: iv.Start, End: iv.End})
	}
	return out, nil
}

func (a *scheduleAppointments) Booked(ctx context.Context, facilityID, doctorID string, from, to time.Time) ([]scheduledomain.Visit, error) {
	vs, err := a.svc.Booked(ctx, facilityID, doctorID, from, to)
	if err != nil {
		return nil, err
	}
	out := make([]scheduledomain.Visit, 0, len(vs))
	for _, v := range vs {
		out = append(out, scheduledomain.Visit{ID: v.ID, StartsAt: v.StartsAt, Minutes: v.Minutes, PatientName: v.PatientName, Reason: v.Reason, Status: v.Status})
	}
	return out, nil
}

// appointmentSchedule adapts the schedule service to the appointments module's Schedule port.
type appointmentSchedule struct{ svc *scheduleservice.Service }

var _ appointmentsdomain.Schedule = appointmentSchedule{}

func (s appointmentSchedule) LeaveOn(ctx context.Context, facilityID, doctorID, date string) (*appointmentsdomain.Leave, error) {
	l, err := s.svc.LeaveOn(ctx, facilityID, doctorID, date)
	if err != nil || l == nil {
		return nil, err
	}
	return &appointmentsdomain.Leave{Until: l.To, Type: l.Type}, nil
}

func (s appointmentSchedule) HoursAt(ctx context.Context, facilityID, doctorID string, start time.Time, minutes int) (bool, string, error) {
	return s.svc.HoursAt(ctx, facilityID, doctorID, start, minutes)
}

// patientVisits adapts the appointments service to the patients module's Visits port (next appointment and last visit
// of every patient on a list page, in one query).
type patientVisits struct{ svc *appointmentsservice.Service }

var _ patientsdomain.Visits = patientVisits{}

func (p patientVisits) Visits(ctx context.Context, facilityID string, patientIDs []string) (map[string]patientsdomain.VisitSummary, error) {
	vs, err := p.svc.PatientVisits(ctx, facilityID, patientIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]patientsdomain.VisitSummary, len(vs))
	for id, v := range vs {
		out[id] = patientsdomain.VisitSummary{NextAppointmentAt: v.NextAppointmentAt, LastVisitDate: v.LastVisitDate}
	}
	return out, nil
}

// purgeIdempotency removes idempotency keys past their 24 hour retention once an hour until ctx ends.
func purgeIdempotency(ctx context.Context, store idempotency.Store) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := store.Purge(ctx, time.Now()); err != nil {
				slog.Error("idempotency purge failed", "error", err)
			} else if n > 0 {
				slog.Info("idempotency purge removed expired keys", "count", n)
			}
		}
	}
}

// expireAppointmentRequests runs the request expiry job: pending requests whose preferred time has passed, or that are
// older than seven days, become expired (and the parent is told through the service's notifier, when connected).
func expireAppointmentRequests(ctx context.Context, svc *appointmentsservice.Service) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := svc.ExpireRequests(ctx); err != nil {
				slog.Error("appointment request expiry failed", "error", err)
			} else if n > 0 {
				slog.Info("expired appointment requests", "count", n)
			}
		}
	}
}
