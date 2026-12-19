// Package service implements the appointments use cases. Authorization (role + facility) and auditing happen here,
// never only in the HTTP layer.
//
// Two entry points create appointments and are meant to be shared:
//   - Create is the staff use case (role checks, a doctor books for themself) and calls
//   - Book, which carries every booking rule (past, leave, working hours, room, booking code, audit) and takes the
//     facility and actor explicitly and does no role check. The patient app (#15, #27) calls Book with the facility of
//     the doctor it books at and a RequestedPatient snapshot, after doing its own authorization.
//
// The no-overlap rule is enforced by the database (exclusion constraint); the service maps its violation to
// *domain.SlotTakenError.
package service

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // facility time zones must resolve on hosts without a tz database
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const dateLayout = "2006-01-02"

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Service holds the appointments use cases.
type Service struct {
	store  domain.Store
	audit  audit.Recorder
	sched  domain.Schedule    // nil: no leave, always within working hours
	extras domain.VisitExtras // nil: no vitals and lab counts on the queue
	// notifier is nil: the parent is not pushed about resolved requests.
	notifier domain.RequestNotifier
	// dir and family serve the patient app's bookings (#27); without them the booking endpoints answer 503.
	dir    domain.Directory
	family domain.Family
	now    func() time.Time
	// events is nil: no realtime updates.
	events domain.BookingEvents
}

// Option customises a Service.
type Option func(*Service)

// WithSchedule supplies the doctor's leave and working hours.
func WithSchedule(s domain.Schedule) Option { return func(sv *Service) { sv.sched = s } }

// WithDirectory connects the doctor directory (resolving the public doctor id, the slot grid, reasons and fees).
func WithDirectory(d domain.Directory) Option { return func(s *Service) { s.dir = d } }

// WithFamily connects the family module (the family member must belong to the booking account).
func WithFamily(f domain.Family) Option { return func(s *Service) { s.family = f } }

// WithBookingEvents tells the booking account's app when a booking changes (#37).
func WithBookingEvents(e domain.BookingEvents) Option { return func(s *Service) { s.events = e } }

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds a Service.
func New(store domain.Store, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

// --- booking ---

// BookInput is a booking request, independent of who makes it.
type BookInput struct {
	FacilityID string
	ActorID    string // the user who books: staff member or patient-app account
	ActorRole  string // for the audit row only

	DoctorID string
	// Exactly one of PatientID (a registered patient of the facility) and Requested (a snapshot copied from the patient
	// app) is given, except for kind open (neither).
	PatientID      string
	Requested      *domain.RequestedPatient
	FamilyMemberID string

	StartsAt          time.Time
	Minutes           int
	Kind              string // default inperson
	VisitType         string // default inperson
	Reason            string
	Note              string
	ReminderRequested bool
	Source            string // default staff

	// The patient app's booking fields (#27).
	ReasonCode string
	ReasonNote string
	FeeAmount  *int64
}

// Result is a created or changed appointment and the warnings that did not stop it.
type Result struct {
	Appointment domain.Appointment
	Warnings    []string
}

// Book creates an appointment. It performs no role check: the caller has authorized the actor. Errors:
// *domain.ValidationError, domain.ErrDoctorNotFound, domain.ErrPatientNotFound, *domain.DoctorOnLeaveError,
// *domain.SlotTakenError.
func (s *Service) Book(ctx context.Context, in BookInput) (Result, error) {
	a, warnings, loc, err := s.prepareBook(ctx, in)
	if err != nil {
		return Result{}, err
	}
	created, err := s.insert(ctx, a, in.ActorID)
	if err != nil {
		return Result{}, err
	}
	return s.bookedResult(ctx, in, created, warnings, loc)
}

// bookedResult audits a created appointment and shapes the result.
func (s *Service) bookedResult(ctx context.Context, in BookInput, created domain.Appointment, warnings []string, loc *time.Location) (Result, error) {
	meta := map[string]any{"doctor_id": created.Doctor.ID, "kind": created.Kind, "source": created.Source,
		"starts_at": created.StartsAt.UTC().Format(time.RFC3339)}
	if created.Patient != nil {
		meta["patient_id"] = created.Patient.ID
	}
	if err := s.record(ctx, in.FacilityID, in.ActorID, in.ActorRole, "appointment.create", created, meta); err != nil {
		return Result{}, err
	}
	created.Date, created.Time = localDate(created.StartsAt, loc)
	return Result{Appointment: created, Warnings: warnings}, nil
}

// prepareBook applies defaults, validates the input and every booking rule except the overlap, which the database
// decides (leave, working hours, room, doctor membership), and returns the appointment to insert, the warnings and the
// facility time zone. It writes nothing: Book inserts the result, approving a request inserts it inside the request's
// own transaction.
func (s *Service) prepareBook(ctx context.Context, in BookInput) (domain.Appointment, []string, *time.Location, error) {
	if in.FacilityID == "" {
		return domain.Appointment{}, nil, nil, domain.ErrForbidden
	}
	if in.Kind == "" {
		in.Kind = domain.KindInPerson
	}
	if in.VisitType == "" {
		in.VisitType = domain.VisitInPerson
	}
	if in.Source == "" {
		in.Source = domain.SourceStaff
	}
	in.Reason, in.Note = strings.TrimSpace(in.Reason), strings.TrimSpace(in.Note)
	now := s.now()
	fields := validateBook(in, now)
	if len(fields) > 0 {
		return domain.Appointment{}, nil, nil, &domain.ValidationError{Fields: fields}
	}
	loc, err := s.location(ctx, in.FacilityID)
	if err != nil {
		return domain.Appointment{}, nil, nil, err
	}
	doc, err := s.store.Doctor(ctx, in.FacilityID, in.DoctorID)
	if err != nil {
		return domain.Appointment{}, nil, nil, err
	}
	warnings, room, err := s.checkTime(ctx, in.FacilityID, doc.ID, in.StartsAt, in.Minutes, loc)
	if err != nil {
		return domain.Appointment{}, nil, nil, err
	}

	a := domain.Appointment{
		FacilityID: in.FacilityID, Doctor: doc, FamilyMemberID: in.FamilyMemberID,
		StartsAt: in.StartsAt.UTC(), Minutes: in.Minutes, Kind: in.Kind, VisitType: in.VisitType,
		Reason: in.Reason, Note: in.Note, Room: room, Source: in.Source, ReminderRequested: in.ReminderRequested,
		ReasonCode: in.ReasonCode, ReasonNote: strings.TrimSpace(in.ReasonNote), FeeAmount: in.FeeAmount,
		CreatedBy: in.ActorID, CreatedAt: now, UpdatedAt: now,
	}
	if in.Source != domain.SourceStaff {
		a.BookedByUserID = in.ActorID
	}
	if in.PatientID != "" {
		a.Patient = &domain.PatientRef{ID: in.PatientID}
	}
	if in.Requested != nil {
		r := *in.Requested
		a.RequestedPatient = &r
	}
	return a, warnings, loc, nil
}

// insert stores the appointment, allocating a booking code for real visits. The code is AP- plus four random digits,
// unique per facility; after repeated clashes (a busy facility) a fifth digit is added.
func (s *Service) insert(ctx context.Context, a domain.Appointment, actorID string) (domain.Appointment, error) {
	var created domain.Appointment
	err := withBookingCode(a.Kind, func(code string) error {
		a.BookingCode = code
		var err error
		created, err = s.store.Create(ctx, a, actorID)
		return err
	})
	return created, err
}

// withBookingCode calls try with a fresh booking code until it does not fail with domain.ErrCodeTaken (open blocks have
// no code: try runs once with ""). The caller's write must be all or nothing so a retry starts clean.
func withBookingCode(kind string, try func(code string) error) error {
	if kind == domain.KindOpen {
		return try("")
	}
	for attempt := 0; attempt < 30; attempt++ {
		digits := 4
		if attempt >= 20 {
			digits = 5
		}
		code, err := randomCode(digits)
		if err != nil {
			return err
		}
		if err := try(code); err == nil || !errors.Is(err, domain.ErrCodeTaken) {
			return err
		}
	}
	return fmt.Errorf("allocate booking code: exhausted attempts")
}

func randomCode(digits int) (string, error) {
	limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(digits)), nil)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return "", fmt.Errorf("random booking code: %w", err)
	}
	return fmt.Sprintf("AP-%0*d", digits, n.Int64()), nil
}

func validateBook(in BookInput, now time.Time) map[string]string {
	f := map[string]string{}
	if in.DoctorID == "" {
		f["doctor_id"] = "required"
	}
	if !domain.ValidKind(in.Kind) {
		f["kind"] = "must be one of inperson, new, open"
	}
	if !domain.ValidVisitType(in.VisitType) {
		f["visit_type"] = "must be one of inperson, video"
	}
	switch in.Source {
	case domain.SourceStaff, domain.SourceBooking, domain.SourceRequest:
	default:
		f["source"] = "must be one of staff, booking, request"
	}
	switch {
	case in.Kind == domain.KindOpen:
		if in.PatientID != "" || in.Requested != nil {
			f["patient_id"] = "must be empty for an open block"
		}
	case in.PatientID != "" && in.Requested != nil:
		f["patient_id"] = "give either a patient or a requested patient, not both"
	case in.PatientID != "":
	case in.Requested != nil:
		validateRequested(*in.Requested, f)
	default:
		f["patient_id"] = "required"
	}
	if in.Source == domain.SourceStaff && in.Requested != nil {
		f["requested_patient"] = "not allowed for a staff booking"
	}
	switch {
	case in.StartsAt.IsZero():
		f["starts_at"] = "required"
	case in.StartsAt.Before(now.Truncate(time.Minute)):
		f["starts_at"] = "must not be in the past"
	}
	if in.Minutes < domain.MinMinutes || in.Minutes > domain.MaxMinutes {
		f["minutes"] = fmt.Sprintf("must be between %d and %d", domain.MinMinutes, domain.MaxMinutes)
	}
	validateTexts(in.Reason, in.Note, f)
	return f
}

func validateRequested(r domain.RequestedPatient, f map[string]string) {
	if strings.TrimSpace(r.FullName) == "" {
		f["requested_patient.full_name"] = "required"
	}
	if r.Sex != "F" && r.Sex != "M" {
		f["requested_patient.sex"] = "must be F or M"
	}
	if _, err := time.Parse(dateLayout, r.BirthDate); err != nil {
		f["requested_patient.birth_date"] = "must be YYYY-MM-DD"
	}
	if r.FamilyMemberID != "" && !uuidRe.MatchString(r.FamilyMemberID) {
		f["requested_patient.family_member_id"] = "must be a valid id"
	}
}

func validateTexts(reason, note string, f map[string]string) {
	if utf8.RuneCountInString(reason) > domain.MaxReasonRunes {
		f["reason"] = fmt.Sprintf("must be at most %d characters", domain.MaxReasonRunes)
	}
	if utf8.RuneCountInString(note) > domain.MaxNoteRunes {
		f["note"] = fmt.Sprintf("must be at most %d characters", domain.MaxNoteRunes)
	}
}

// checkTime applies the leave rule (blocks) and the working-hours rule (warns) for a visit of the doctor.
func (s *Service) checkTime(ctx context.Context, facilityID, doctorID string, start time.Time, minutes int, loc *time.Location) (warnings []string, room string, err error) {
	warnings = []string{}
	if s.sched == nil {
		return warnings, "", nil
	}
	end := start.Add(time.Duration(minutes) * time.Minute)
	first := start.In(loc).Format(dateLayout)
	last := end.Add(-time.Nanosecond).In(loc).Format(dateLayout)
	for _, day := range uniqueDays(first, last) {
		l, err := s.sched.LeaveOn(ctx, facilityID, doctorID, day)
		if err != nil {
			return nil, "", fmt.Errorf("check leave: %w", err)
		}
		if l != nil {
			return nil, "", &domain.DoctorOnLeaveError{Until: l.Until, Type: l.Type}
		}
	}
	within, room, err := s.sched.HoursAt(ctx, facilityID, doctorID, start, minutes)
	if err != nil {
		return nil, "", fmt.Errorf("check working hours: %w", err)
	}
	if !within {
		warnings = append(warnings, domain.WarningOutsideHours)
		room = ""
	}
	return warnings, room, nil
}

func uniqueDays(first, last string) []string {
	if first == last {
		return []string{first}
	}
	return []string{first, last}
}

// Create is the staff use case: book a visit for a registered patient. Admin, doctor, nurse, staff. A doctor books
// only for themself and may omit the doctor.
func (s *Service) Create(ctx context.Context, who authctx.Principal, in CreateInput) (Result, error) {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return Result{}, domain.ErrForbidden
	}
	doctorID := in.DoctorID
	if domain.OwnVisitsOnly(who.Role) {
		if doctorID == "" {
			doctorID = who.UserID
		}
		if !strings.EqualFold(doctorID, who.UserID) {
			return Result{}, domain.ErrForbidden
		}
	}
	return s.Book(ctx, BookInput{
		FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		DoctorID: doctorID, PatientID: in.PatientID, StartsAt: in.StartsAt, Minutes: in.Minutes, Kind: in.Kind,
		VisitType: in.VisitType, Reason: in.Reason, Note: in.Note, ReminderRequested: in.ReminderRequested,
		Source: domain.SourceStaff,
	})
}

// CreateInput is a staff booking.
type CreateInput struct {
	DoctorID          string
	PatientID         string
	StartsAt          time.Time
	Minutes           int
	Kind              string
	VisitType         string
	Reason            string
	Note              string
	ReminderRequested bool
}

// --- read ---

// Detail is one appointment with its status history.
type Detail struct {
	Appointment domain.Appointment
	Events      []domain.Event
}

// Get returns one appointment. A doctor sees only their own (another doctor's is not found).
func (s *Service) Get(ctx context.Context, who authctx.Principal, id string) (Detail, error) {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return Detail{}, domain.ErrForbidden
	}
	a, loc, err := s.load(ctx, who, id)
	if err != nil {
		return Detail{}, err
	}
	events, err := s.store.Events(ctx, who.FacilityID, a.ID)
	if err != nil {
		return Detail{}, err
	}
	meta := map[string]any{"doctor_id": a.Doctor.ID}
	if err := s.record(ctx, who.FacilityID, who.UserID, who.Role, "appointment.read", a, meta); err != nil {
		return Detail{}, err
	}
	a.Date, a.Time = localDate(a.StartsAt, loc)
	return Detail{Appointment: a, Events: events}, nil
}

// load fetches an appointment visible to the caller.
func (s *Service) load(ctx context.Context, who authctx.Principal, id string) (domain.Appointment, *time.Location, error) {
	a, err := s.store.Get(ctx, who.FacilityID, id)
	if err != nil {
		return domain.Appointment{}, nil, err
	}
	if domain.OwnVisitsOnly(who.Role) && a.Doctor.ID != who.UserID {
		return domain.Appointment{}, nil, domain.ErrNotFound
	}
	loc, err := s.location(ctx, who.FacilityID)
	if err != nil {
		return domain.Appointment{}, nil, err
	}
	return a, loc, nil
}

// ListQuery filters List. From and To are facility-local days (To inclusive).
type ListQuery struct {
	From, To  string
	DoctorID  string
	PatientID string
	Statuses  []string
	Kinds     []string
	Limit     int
	Cursor    *domain.Cursor
}

// Page is a page of appointments.
type Page struct {
	Appointments []domain.Appointment
	Next         *domain.Cursor
}

// List returns the calendar of a date range ordered by start time. A doctor only ever sees their own visits.
func (s *Service) List(ctx context.Context, who authctx.Principal, q ListQuery) (Page, error) {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return Page{}, domain.ErrForbidden
	}
	loc, err := s.location(ctx, who.FacilityID)
	if err != nil {
		return Page{}, err
	}
	from, to, fields := parseRange(q.From, q.To, domain.MaxRangeDays, loc)
	for _, st := range q.Statuses {
		if !domain.ValidStatus(st) {
			fields["status"] = "unknown status " + st
		}
	}
	for _, k := range q.Kinds {
		if !domain.ValidKind(k) {
			fields["kind"] = "unknown kind " + k
		}
	}
	limit := q.Limit
	if limit == 0 {
		limit = domain.DefaultListLimit
	}
	if limit < 1 || limit > domain.MaxListLimit {
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxListLimit)
	}
	if len(fields) > 0 {
		return Page{}, &domain.ValidationError{Fields: fields}
	}

	doctorID, empty := q.DoctorID, false
	if domain.OwnVisitsOnly(who.Role) {
		empty = q.DoctorID != "" && !strings.EqualFold(q.DoctorID, who.UserID)
		doctorID = who.UserID
	}
	var rows []domain.Appointment
	if !empty {
		rows, err = s.store.List(ctx, who.FacilityID, domain.ListFilter{From: from, To: to, DoctorID: doctorID, PatientID: q.PatientID,
			Statuses: q.Statuses, Kinds: q.Kinds, Cursor: q.Cursor, Limit: limit})
		if err != nil {
			return Page{}, err
		}
	}
	page := Page{Appointments: rows}
	if len(rows) > limit {
		page.Appointments = rows[:limit]
		last := rows[limit-1]
		page.Next = &domain.Cursor{StartsAt: last.StartsAt, ID: last.ID}
	}
	for i := range page.Appointments {
		page.Appointments[i].Date, page.Appointments[i].Time = localDate(page.Appointments[i].StartsAt, loc)
	}
	meta := map[string]any{"from": q.From, "to": q.To}
	if q.DoctorID != "" {
		meta["doctor_id"] = q.DoctorID
	}
	if q.PatientID != "" {
		meta["patient_id"] = q.PatientID
	}
	if len(q.Statuses) > 0 {
		meta["status"] = strings.Join(q.Statuses, ",")
	}
	if len(q.Kinds) > 0 {
		meta["kind"] = strings.Join(q.Kinds, ",")
	}
	// No patient names or ids of the result: this row says that the calendar was read, with which filters.
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: "appointment.list", Resource: "appointment", Metadata: meta}); err != nil {
		return Page{}, fmt.Errorf("audit appointment.list: %w", err)
	}
	return page, nil
}

// Counts returns the number of appointments per local day for the month view, excluding open blocks, cancelled and
// no-show. A doctor only counts their own.
func (s *Service) Counts(ctx context.Context, who authctx.Principal, fromDay, toDay, doctorID string) ([]domain.DayCount, error) {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return nil, domain.ErrForbidden
	}
	loc, err := s.location(ctx, who.FacilityID)
	if err != nil {
		return nil, err
	}
	from, to, fields := parseRange(fromDay, toDay, domain.MaxCountRangeDays, loc)
	if len(fields) > 0 {
		return nil, &domain.ValidationError{Fields: fields}
	}
	if domain.OwnVisitsOnly(who.Role) {
		if doctorID != "" && !strings.EqualFold(doctorID, who.UserID) {
			return []domain.DayCount{}, nil
		}
		doctorID = who.UserID
	}
	tz, err := s.store.Timezone(ctx, who.FacilityID)
	if err != nil {
		return nil, err
	}
	return s.store.Counts(ctx, who.FacilityID, tz, from, to, doctorID)
}

// parseRange turns two local days (To inclusive) into instants [from, to+1 day). Field errors go to the returned map.
func parseRange(fromDay, toDay string, maxDays int, loc *time.Location) (from, to time.Time, fields map[string]string) {
	fields = map[string]string{}
	f, ferr := time.ParseInLocation(dateLayout, fromDay, loc)
	t, terr := time.ParseInLocation(dateLayout, toDay, loc)
	if ferr != nil {
		fields["from"] = "required, format YYYY-MM-DD"
	}
	if terr != nil {
		fields["to"] = "required, format YYYY-MM-DD"
	}
	if ferr != nil || terr != nil {
		return from, to, fields
	}
	days := daysBetween(fromDay, toDay)
	switch {
	case days < 0:
		fields["to"] = "must not be before from"
	case days > maxDays:
		fields["to"] = fmt.Sprintf("range must be %d days or less", maxDays)
	}
	return f, t.AddDate(0, 0, 1), fields
}

func daysBetween(fromDay, toDay string) int {
	f, _ := time.Parse(dateLayout, fromDay)
	t, _ := time.Parse(dateLayout, toDay)
	return int(t.Sub(f).Hours() / 24)
}

// --- change ---

// UpdateInput is a partial update; nil fields are left alone. Moving means DoctorID, StartsAt or Minutes.
type UpdateInput struct {
	DoctorID *string
	StartsAt *time.Time
	Minutes  *int
	Reason   *string
	Note     *string
}

// Update moves a visit and/or edits its reason and note. Admin, nurse, staff, and a doctor for their own visits.
// Only a booked visit can change doctor, time or length.
func (s *Service) Update(ctx context.Context, who authctx.Principal, id string, in UpdateInput) (Result, error) {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return Result{}, domain.ErrForbidden
	}
	a, loc, err := s.load(ctx, who, id)
	if err != nil {
		return Result{}, err
	}
	if in.DoctorID != nil && domain.OwnVisitsOnly(who.Role) && !strings.EqualFold(*in.DoctorID, a.Doctor.ID) {
		return Result{}, domain.ErrForbidden // a doctor does not hand visits to colleagues; the front desk does
	}
	fields := map[string]string{}
	moving := false
	ch := domain.Change{}
	target := a
	if in.DoctorID != nil {
		if !strings.EqualFold(*in.DoctorID, a.Doctor.ID) {
			moving = true
			ch.DoctorID = in.DoctorID
		}
	}
	if in.StartsAt != nil {
		switch {
		case in.StartsAt.IsZero():
			fields["starts_at"] = "required"
		case !in.StartsAt.Equal(a.StartsAt):
			moving = true
			u := in.StartsAt.UTC()
			ch.StartsAt = &u
			target.StartsAt = u
		}
	}
	if in.Minutes != nil {
		if *in.Minutes < domain.MinMinutes || *in.Minutes > domain.MaxMinutes {
			fields["minutes"] = fmt.Sprintf("must be between %d and %d", domain.MinMinutes, domain.MaxMinutes)
		} else if *in.Minutes != a.Minutes {
			moving = true
			m := *in.Minutes
			ch.Minutes = &m
			target.Minutes = m
		}
	}
	if in.Reason != nil {
		r := strings.TrimSpace(*in.Reason)
		ch.Reason = &r
	}
	if in.Note != nil {
		n := strings.TrimSpace(*in.Note)
		ch.Note = &n
	}
	reason, note := a.Reason, a.Note
	if ch.Reason != nil {
		reason = *ch.Reason
	}
	if ch.Note != nil {
		note = *ch.Note
	}
	validateTexts(reason, note, fields)
	if moving && target.StartsAt.Before(s.now().Truncate(time.Minute)) {
		fields["starts_at"] = "must not be in the past"
	}
	if len(fields) > 0 {
		return Result{}, &domain.ValidationError{Fields: fields}
	}
	if moving && a.Status != domain.StatusBooked {
		return Result{}, domain.ErrNotMovable
	}

	warnings := []string{}
	if moving {
		doctorID := a.Doctor.ID
		if ch.DoctorID != nil {
			doc, err := s.store.Doctor(ctx, who.FacilityID, *ch.DoctorID)
			if err != nil {
				return Result{}, err
			}
			doctorID = doc.ID
			ch.DoctorID = &doc.ID
		}
		var room string
		if warnings, room, err = s.checkTime(ctx, who.FacilityID, doctorID, target.StartsAt, target.Minutes, loc); err != nil {
			return Result{}, err
		}
		ch.Room = &room
		ch.RequireBooked = true
	}
	updated, err := s.store.Update(ctx, who.FacilityID, a.ID, ch)
	if err != nil {
		return Result{}, err
	}
	if moving {
		meta := map[string]any{
			"from_doctor_id": a.Doctor.ID, "to_doctor_id": updated.Doctor.ID,
			"from_starts_at": a.StartsAt.UTC().Format(time.RFC3339), "to_starts_at": updated.StartsAt.UTC().Format(time.RFC3339),
		}
		err = s.record(ctx, who.FacilityID, who.UserID, who.Role, "appointment.move", updated, meta)
	} else if ch.Reason != nil || ch.Note != nil {
		changed := []string{}
		if ch.Reason != nil {
			changed = append(changed, "reason")
		}
		if ch.Note != nil {
			changed = append(changed, "note")
		}
		err = s.record(ctx, who.FacilityID, who.UserID, who.Role, "appointment.update", updated, map[string]any{"fields": changed})
	}
	if err != nil {
		return Result{}, err
	}
	updated.Date, updated.Time = localDate(updated.StartsAt, loc)
	return Result{Appointment: updated, Warnings: warnings}, nil
}

// Cancel is the staff use case: cancel a visit (soft). Admin, nurse, staff, and a doctor for their own visits.
// Cancelling a cancelled visit succeeds without doing anything.
func (s *Service) Cancel(ctx context.Context, who authctx.Principal, id, reason string) error {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return domain.ErrForbidden
	}
	if _, _, err := s.load(ctx, who, id); err != nil { // visibility: a doctor's colleague visit is not found
		return err
	}
	return s.CancelAppointment(ctx, CancelInput{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role, ID: id, Reason: reason})
}

// CancelInput cancels one appointment of a facility.
type CancelInput struct {
	FacilityID string
	ActorID    string
	ActorRole  string
	ID         string
	Reason     string
	// BookedBy, when set, restricts the cancel to appointments booked by that user (the patient app cancelling its own
	// booking); any other appointment is reported as not found.
	BookedBy string
}

// CancelAppointment cancels an appointment without a role check; the caller authorized the actor (see CancelInput.BookedBy).
// Errors: domain.ErrNotFound, domain.ErrNotCancellable, *domain.ValidationError.
func (s *Service) CancelAppointment(ctx context.Context, in CancelInput) error {
	reason := strings.TrimSpace(in.Reason)
	if utf8.RuneCountInString(reason) > domain.MaxReasonRunes {
		return &domain.ValidationError{Fields: map[string]string{"reason": fmt.Sprintf("must be at most %d characters", domain.MaxReasonRunes)}}
	}
	a, err := s.store.Get(ctx, in.FacilityID, in.ID)
	if err != nil {
		return err
	}
	if in.BookedBy != "" && a.BookedByUserID != in.BookedBy {
		return domain.ErrNotFound
	}
	switch {
	case a.Status == domain.StatusCancelled:
		return nil
	case !domain.Cancellable(a.Status):
		return domain.ErrNotCancellable
	}
	done, err := s.store.Cancel(ctx, in.FacilityID, a.ID, in.ActorID, reason, s.now())
	if err != nil {
		return err
	}
	if err := s.record(ctx, in.FacilityID, in.ActorID, in.ActorRole, "appointment.cancel", done,
		map[string]any{"from_status": a.Status, "doctor_id": a.Doctor.ID}); err != nil {
		return err
	}
	s.changed(done)
	return nil
}

// --- ports for other modules (the adapters live in cmd/api/main.go) ---

// Busy returns the intervals within [from, to) occupied by the doctor's non-cancelled, non-open appointments.
func (s *Service) Busy(ctx context.Context, facilityID, doctorID string, from, to time.Time) ([]domain.Interval, error) {
	return s.store.Busy(ctx, facilityID, doctorID, from, to)
}

// Booked returns the doctor's visits with status booked that start within [from, to).
func (s *Service) Booked(ctx context.Context, facilityID, doctorID string, from, to time.Time) ([]domain.BookedVisit, error) {
	return s.store.Booked(ctx, facilityID, doctorID, from, to)
}

// Visit returns one appointment of the facility for another module (records). It neither audits nor applies the
// doctor-sees-own-visits rule: the calling module authorizes and audits its own access. Date and Time are filled.
func (s *Service) Visit(ctx context.Context, facilityID, id string) (domain.Appointment, error) {
	a, err := s.store.Get(ctx, facilityID, id)
	if err != nil {
		return domain.Appointment{}, err
	}
	loc, err := s.location(ctx, facilityID)
	if err != nil {
		return domain.Appointment{}, err
	}
	a.Date, a.Time = localDate(a.StartsAt, loc)
	return a, nil
}

// LocalDate returns the facility-local calendar day (YYYY-MM-DD) of t.
func (s *Service) LocalDate(ctx context.Context, facilityID string, t time.Time) (string, error) {
	loc, err := s.location(ctx, facilityID)
	if err != nil {
		return "", err
	}
	return t.In(loc).Format(dateLayout), nil
}

// PatientVisits returns the next appointment and last visit date of many patients in one query, for the patient list.
func (s *Service) PatientVisits(ctx context.Context, facilityID string, patientIDs []string) (map[string]domain.PatientVisits, error) {
	if len(patientIDs) == 0 {
		return map[string]domain.PatientVisits{}, nil
	}
	tz, err := s.store.Timezone(ctx, facilityID)
	if err != nil {
		return nil, err
	}
	return s.store.PatientVisits(ctx, facilityID, tz, patientIDs, s.now())
}

// --- helpers ---

func (s *Service) location(ctx context.Context, facilityID string) (*time.Location, error) {
	tz, err := s.store.Timezone(ctx, facilityID)
	if err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("load facility time zone: %w", err)
	}
	return loc, nil
}

func localDate(t time.Time, loc *time.Location) (date, clock string) {
	l := t.In(loc)
	return l.Format(dateLayout), l.Format("15:04")
}

// record writes an audit row. Metadata holds ids, enums and timestamps only.
func (s *Service) record(ctx context.Context, facilityID, actorID, role, action string, a domain.Appointment, meta map[string]any) error {
	e := audit.Entry{FacilityID: facilityID, ActorID: actorID, ActorRole: role, Action: action, Resource: "appointment", ResourceID: a.ID, Metadata: meta}
	if a.Patient != nil {
		e.PatientID = a.Patient.ID
	}
	if err := s.audit.Record(ctx, e); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

// changed tells the account that booked the appointment (patient app) about its new status.
func (s *Service) changed(a domain.Appointment) {
	if s.events != nil && a.BookedByUserID != "" {
		s.events.BookingUpdated(a.BookedByUserID, a.ID, domain.BookingStatus(a.Status))
	}
}

// VisitIDsOn lists the ids of the facility's visits of a local day that are past booked: the ones that should have a bill (billing's
// "visits without a bill"). Open blocks, cancelled and no-show visits are not included. It neither authorizes nor audits.
func (s *Service) VisitIDsOn(ctx context.Context, facilityID, date string) ([]string, error) {
	loc, err := s.location(ctx, facilityID)
	if err != nil {
		return nil, err
	}
	from, to, fields := parseRange(date, date, domain.MaxRangeDays, loc)
	if len(fields) > 0 {
		return nil, &domain.ValidationError{Fields: fields}
	}
	var ids []string
	var cur *domain.Cursor
	for {
		rows, err := s.store.List(ctx, facilityID, domain.ListFilter{From: from, To: to,
			Statuses: []string{domain.StatusWaiting, domain.StatusInRoom, domain.StatusAtLab, domain.StatusBackFromLab, domain.StatusDone},
			Kinds:    []string{domain.KindInPerson, domain.KindNew}, Cursor: cur, Limit: domain.MaxListLimit})
		if err != nil {
			return nil, err
		}
		for _, a := range rows {
			ids = append(ids, a.ID)
		}
		if len(rows) < domain.MaxListLimit {
			return ids, nil
		}
		last := rows[len(rows)-1]
		cur = &domain.Cursor{StartsAt: last.StartsAt, ID: last.ID}
	}
}
