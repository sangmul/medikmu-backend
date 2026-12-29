package service

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// This file is the day-of-visit workflow (Phase 2 #14): check-in, the queue, calling patients, the lab round trip,
// completion, status corrections, the waiting-room board and the call announcement settings. A visit is the
// appointment row; every change goes through domain.Store.Transition, whose guarded UPDATE keeps concurrent changes
// consistent, and writes an audit row (ids only).

// WithVisitExtras supplies vitals and lab counts for the queue (the records and labs modules, through an adapter).
func WithVisitExtras(e domain.VisitExtras) Option { return func(s *Service) { s.extras = e } }

// --- queue ---

// VisitQuery filters ListVisits. Date is a facility-local day, default today.
type VisitQuery struct {
	Date     string
	DoctorID string
	Statuses []string
	Limit    int
}

// VisitView is one row of the queue.
type VisitView struct {
	Appointment domain.Appointment
	// WaitMinutes is the time from check-in to now (or to the latest call); nil before check-in.
	WaitMinutes *int
	Vitals      domain.VisitVitals
	Labs        domain.VisitLabs
}

var visitKinds = []string{domain.KindInPerson, domain.KindNew}

// ListVisits returns the visits of one day: open blocks and cancelled visits excluded, back_from_lab first, then by
// start time. A doctor only sees their own.
func (s *Service) ListVisits(ctx context.Context, who authctx.Principal, q VisitQuery) ([]VisitView, error) {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return nil, domain.ErrForbidden
	}
	loc, err := s.location(ctx, who.FacilityID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	day := q.Date
	if day == "" {
		day = now.In(loc).Format(dateLayout)
	}
	fields := map[string]string{}
	from, err := time.ParseInLocation(dateLayout, day, loc)
	if err != nil {
		fields["date"] = "format YYYY-MM-DD"
	}
	statuses := []string{}
	for _, st := range q.Statuses {
		switch {
		case !domain.ValidStatus(st):
			fields["status"] = "unknown status " + st
		case st != domain.StatusCancelled:
			statuses = append(statuses, st)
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
		return nil, &domain.ValidationError{Fields: fields}
	}
	if len(q.Statuses) > 0 && len(statuses) == 0 {
		return []VisitView{}, nil // only cancelled was asked for, and it is never shown
	}
	if len(statuses) == 0 {
		for _, st := range domain.Statuses {
			if st != domain.StatusCancelled {
				statuses = append(statuses, st)
			}
		}
	}

	doctorID, empty := q.DoctorID, false
	if domain.OwnVisitsOnly(who.Role) {
		empty = q.DoctorID != "" && !strings.EqualFold(q.DoctorID, who.UserID)
		doctorID = who.UserID
	}
	rows := []domain.Appointment{}
	if !empty {
		rows, err = s.store.List(ctx, who.FacilityID, domain.ListFilter{From: from, To: from.AddDate(0, 0, 1), DoctorID: doctorID,
			Statuses: statuses, Kinds: visitKinds, Limit: limit})
		if err != nil {
			return nil, err
		}
		if len(rows) > limit {
			rows = rows[:limit]
		}
	}
	sortQueue(rows)

	var extras map[string]domain.VisitExtra
	if s.extras != nil && len(rows) > 0 {
		ids := make([]string, len(rows))
		for i, a := range rows {
			ids[i] = a.ID
		}
		if extras, err = s.extras.VisitExtras(ctx, who.FacilityID, ids); err != nil {
			return nil, fmt.Errorf("visit extras: %w", err)
		}
	}
	out := make([]VisitView, len(rows))
	for i, a := range rows {
		a.Date, a.Time = localDate(a.StartsAt, loc)
		v := VisitView{Appointment: a, WaitMinutes: waitMinutes(a, now)}
		if x, ok := extras[a.ID]; ok {
			v.Vitals, v.Labs = x.Vitals, x.Labs
		}
		out[i] = v
	}

	meta := map[string]any{"date": day}
	if q.DoctorID != "" {
		meta["doctor_id"] = q.DoctorID
	}
	if len(q.Statuses) > 0 {
		meta["status"] = strings.Join(q.Statuses, ",")
	}
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: "visit.list", Resource: "appointment", Metadata: meta}); err != nil {
		return nil, fmt.Errorf("audit visit.list: %w", err)
	}
	return out, nil
}

// sortQueue puts patients back from the lab first (the doctor is waiting for them), then orders by start time.
func sortQueue(rows []domain.Appointment) {
	sort.SliceStable(rows, func(i, j int) bool {
		bi, bj := rows[i].Status == domain.StatusBackFromLab, rows[j].Status == domain.StatusBackFromLab
		if bi != bj {
			return bi
		}
		if !rows[i].StartsAt.Equal(rows[j].StartsAt) {
			return rows[i].StartsAt.Before(rows[j].StartsAt)
		}
		return rows[i].ID < rows[j].ID
	})
}

func waitMinutes(a domain.Appointment, now time.Time) *int {
	if a.CheckedInAt == nil {
		return nil
	}
	end := now
	if a.CalledAt != nil {
		end = *a.CalledAt
	}
	m := max(int(end.Sub(*a.CheckedInAt).Minutes()), 0)
	return &m
}

// --- transitions ---

// CheckIn moves a booked visit to waiting. patientID is required only when the appointment has no linked patient.
// Admin, nurse, staff, and a doctor for their own visits. Errors: ErrNotFound, *InvalidTransitionError,
// ErrPatientRequired, ErrPatientNotFound, *ValidationError.
func (s *Service) CheckIn(ctx context.Context, who authctx.Principal, id, patientID string) (domain.Appointment, error) {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return domain.Appointment{}, domain.ErrForbidden
	}
	a, loc, err := s.load(ctx, who, id)
	if err != nil {
		return domain.Appointment{}, err
	}
	if a.Status != domain.StatusBooked {
		return domain.Appointment{}, &domain.InvalidTransitionError{From: a.Status, To: domain.StatusWaiting}
	}
	if a.Kind == domain.KindOpen {
		return domain.Appointment{}, &domain.ValidationError{Fields: map[string]string{"kind": "an open block is not a visit"}}
	}
	link := ""
	switch {
	case a.Patient == nil && patientID == "":
		return domain.Appointment{}, domain.ErrPatientRequired
	case a.Patient == nil:
		link = patientID
	case patientID != "" && !strings.EqualFold(patientID, a.Patient.ID):
		return domain.Appointment{}, &domain.ValidationError{Fields: map[string]string{"patient_id": "the visit already has another patient"}}
	}
	now := s.now()
	today := now.In(loc).Format(dateLayout)
	if d := daysBetween(a.StartsAt.In(loc).Format(dateLayout), today); d > 1 || d < -1 {
		return domain.Appointment{}, &domain.ValidationError{Fields: map[string]string{"date": "appointment is not today"}}
	}
	done, err := s.store.Transition(ctx, who.FacilityID, a.ID, domain.Transition{
		From: []string{domain.StatusBooked}, To: domain.StatusWaiting, ActorID: who.UserID, At: now, PatientID: link})
	if err != nil {
		return domain.Appointment{}, err
	}
	meta := map[string]any{"doctor_id": done.Doctor.ID, "patient_linked": link != ""}
	if err := s.record(ctx, who.FacilityID, who.UserID, who.Role, "visit.check_in", done, meta); err != nil {
		return domain.Appointment{}, err
	}
	s.changed(done)
	done.Date, done.Time = localDate(done.StartsAt, loc)
	return done, nil
}

// CallResult is a called visit and what to show and speak.
type CallResult struct {
	Appointment  domain.Appointment
	Announcement Announcement
}

// Announcement is the call text rendered from the facility settings, so every device says the same.
type Announcement struct {
	Speech    string
	Screen    string
	ShortName string
	Repeat    int
}

// Call moves a visit into the room or, if it is already there, calls again (only call_count and called_at change).
// Doctor (own visit only: another doctor's is ErrForbidden), nurse, admin; not the front desk.
func (s *Service) Call(ctx context.Context, who authctx.Principal, id string) (CallResult, error) {
	if !who.HasFacility() || !domain.CanCall(who.Role) {
		return CallResult{}, domain.ErrForbidden
	}
	a, loc, err := s.loadOwn(ctx, who, id)
	if err != nil {
		return CallResult{}, err
	}
	if !slices.Contains(domain.CallFrom, a.Status) {
		return CallResult{}, &domain.InvalidTransitionError{From: a.Status, To: domain.StatusInRoom}
	}
	settings, err := s.store.CallSettings(ctx, who.FacilityID)
	if err != nil {
		return CallResult{}, err
	}
	done, err := s.store.Transition(ctx, who.FacilityID, a.ID, domain.Transition{
		From: domain.CallFrom, To: domain.StatusInRoom, ActorID: who.UserID, At: s.now(), Call: true})
	if err != nil {
		return CallResult{}, err
	}
	meta := map[string]any{"doctor_id": done.Doctor.ID, "from_status": a.Status, "call_count": done.CallCount, "call_seq": done.CallSeq}
	if err := s.record(ctx, who.FacilityID, who.UserID, who.Role, "visit.call", done, meta); err != nil {
		return CallResult{}, err
	}
	s.changed(done)
	done.Date, done.Time = localDate(done.StartsAt, loc)
	return CallResult{Appointment: done, Announcement: announce(settings, done, patientName(done))}, nil
}

// BackFromLab marks a patient as back from the lab (only from at_lab). Admin, nurse, staff, and a doctor for their own.
func (s *Service) BackFromLab(ctx context.Context, who authctx.Principal, id string) (domain.Appointment, error) {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return domain.Appointment{}, domain.ErrForbidden
	}
	a, loc, err := s.load(ctx, who, id)
	if err != nil {
		return domain.Appointment{}, err
	}
	return s.move(ctx, who, a, loc, "visit.back_from_lab", domain.Transition{From: domain.BackFromLabFrom, To: domain.StatusBackFromLab})
}

// Complete finishes the visit. Doctor (own visit only: another doctor's is ErrForbidden) and admin; not the nurse.
func (s *Service) Complete(ctx context.Context, who authctx.Principal, id string) (domain.Appointment, error) {
	if !who.HasFacility() || !domain.CanComplete(who.Role) {
		return domain.Appointment{}, domain.ErrForbidden
	}
	a, loc, err := s.loadOwn(ctx, who, id)
	if err != nil {
		return domain.Appointment{}, err
	}
	return s.move(ctx, who, a, loc, "visit.complete", domain.Transition{From: domain.CompleteFrom, To: domain.StatusDone})
}

// SetStatus applies a status correction that has no dedicated button (no_show, undo a check-in, cancel, ...). Admin,
// staff, and a doctor for their own visits. The state machine decides what is allowed; the change is atomic.
func (s *Service) SetStatus(ctx context.Context, who authctx.Principal, id, status, reason string) (domain.Appointment, error) {
	if !who.HasFacility() || !domain.CanCorrectStatus(who.Role) {
		return domain.Appointment{}, domain.ErrForbidden
	}
	reason = strings.TrimSpace(reason)
	fields := map[string]string{}
	if !domain.ValidStatus(status) {
		fields["status"] = "must be one of " + strings.Join(domain.Statuses, ", ")
	}
	if utf8.RuneCountInString(reason) > domain.MaxReasonRunes {
		fields["reason"] = fmt.Sprintf("must be at most %d characters", domain.MaxReasonRunes)
	}
	if len(fields) > 0 {
		return domain.Appointment{}, &domain.ValidationError{Fields: fields}
	}
	a, loc, err := s.load(ctx, who, id)
	if err != nil {
		return domain.Appointment{}, err
	}
	if !domain.CanTransition(a.Status, status) {
		return domain.Appointment{}, &domain.InvalidTransitionError{From: a.Status, To: status}
	}
	if a.Kind == domain.KindOpen {
		return domain.Appointment{}, &domain.ValidationError{Fields: map[string]string{"kind": "an open block is not a visit"}}
	}
	if a.Status == domain.StatusBooked && status == domain.StatusWaiting && a.Patient == nil {
		return domain.Appointment{}, domain.ErrPatientRequired
	}
	return s.move(ctx, who, a, loc, "visit.status", domain.Transition{From: []string{a.Status}, To: status, Reason: reason})
}

// loadOwn fetches a visit for an action only its own doctor may do: a doctor on a colleague's visit gets ErrForbidden.
func (s *Service) loadOwn(ctx context.Context, who authctx.Principal, id string) (domain.Appointment, *time.Location, error) {
	a, err := s.store.Get(ctx, who.FacilityID, id)
	if err != nil {
		return domain.Appointment{}, nil, err
	}
	if domain.OwnVisitsOnly(who.Role) && a.Doctor.ID != who.UserID {
		return domain.Appointment{}, nil, domain.ErrForbidden
	}
	loc, err := s.location(ctx, who.FacilityID)
	if err != nil {
		return domain.Appointment{}, nil, err
	}
	return a, loc, nil
}

// move checks the current status against the action's allowed sources, applies the change atomically and audits it.
func (s *Service) move(ctx context.Context, who authctx.Principal, a domain.Appointment, loc *time.Location, action string, t domain.Transition) (domain.Appointment, error) {
	if !slices.Contains(t.From, a.Status) {
		return domain.Appointment{}, &domain.InvalidTransitionError{From: a.Status, To: t.To}
	}
	t.ActorID, t.At = who.UserID, s.now()
	done, err := s.store.Transition(ctx, who.FacilityID, a.ID, t)
	if err != nil {
		return domain.Appointment{}, err
	}
	meta := map[string]any{"doctor_id": done.Doctor.ID, "from_status": a.Status, "to_status": done.Status}
	if err := s.record(ctx, who.FacilityID, who.UserID, who.Role, action, done, meta); err != nil {
		return domain.Appointment{}, err
	}
	s.changed(done)
	done.Date, done.Time = localDate(done.StartsAt, loc)
	return done, nil
}

// --- announcements and the board ---

var varRe = regexp.MustCompile(`\{([^{}]*)\}`)

var allowedVars = []string{"nama", "dokter", "ruang"}

// announce renders the call text with the given patient name (the full name for the staff member who calls, the short
// name for the public board).
func announce(c domain.CallSettings, a domain.Appointment, name string) Announcement {
	r := strings.NewReplacer("{nama}", name, "{dokter}", doctorShort(a.Doctor.FullName), "{ruang}", c.Room)
	return Announcement{Speech: r.Replace(c.SpeechTemplate), Screen: r.Replace(c.ScreenTemplate), ShortName: shortName(name), Repeat: c.Repeat}
}

func patientName(a domain.Appointment) string {
	switch {
	case a.Patient != nil:
		return a.Patient.FullName
	case a.RequestedPatient != nil:
		return a.RequestedPatient.FullName
	}
	return ""
}

// shortName is "Salsabila N.": the first name and the initial of the second word, safe for a public screen.
func shortName(full string) string {
	words := strings.Fields(full)
	switch len(words) {
	case 0:
		return ""
	case 1:
		return words[0]
	}
	r, _ := utf8.DecodeRuneInString(words[1])
	return words[0] + " " + strings.ToUpper(string(r)) + "."
}

// doctorShort is the spoken form of a doctor's name: "dr. Anindya Prameswari, Sp.A" becomes "dr. Anindya".
func doctorShort(full string) string {
	base, _, _ := strings.Cut(full, ",")
	words := strings.Fields(base)
	if len(words) >= 2 {
		switch strings.ToLower(words[0]) {
		case "dr", "dr.", "drg", "drg.":
			return words[0] + " " + words[1]
		}
	}
	return strings.TrimSpace(base)
}

// BoardEntry is one patient on the waiting-room screen: a short name, never a full name, MRN or reason.
type BoardEntry struct {
	ID         string
	ShortName  string
	DoctorName string
	Time       string
	Status     string
}

// BoardCall is the visit that was called last.
type BoardCall struct {
	ID         string
	ShortName  string
	DoctorName string
	Screen     string
	Speech     string
	CalledAt   time.Time
	CallSeq    int64
	Repeat     int
}

// Board is the public waiting-room feed.
type Board struct {
	Date       string
	NowCalling *BoardCall
	Waiting    []BoardEntry
	InRoom     []BoardEntry
}

// Board returns today's waiting-room feed. Any facility role may read it (the screen runs under a staff session).
// Deliberately not audited per request (the screen polls every few seconds) and limited to short names.
func (s *Service) Board(ctx context.Context, who authctx.Principal, doctorID string) (Board, error) {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return Board{}, domain.ErrForbidden
	}
	loc, err := s.location(ctx, who.FacilityID)
	if err != nil {
		return Board{}, err
	}
	day := s.now().In(loc).Format(dateLayout)
	from, _ := time.ParseInLocation(dateLayout, day, loc)
	rows, err := s.store.List(ctx, who.FacilityID, domain.ListFilter{From: from, To: from.AddDate(0, 0, 1), DoctorID: doctorID,
		Statuses: []string{domain.StatusWaiting, domain.StatusBackFromLab, domain.StatusInRoom}, Kinds: visitKinds, Limit: domain.MaxListLimit})
	if err != nil {
		return Board{}, err
	}
	if len(rows) > domain.MaxListLimit {
		rows = rows[:domain.MaxListLimit]
	}
	settings, err := s.store.CallSettings(ctx, who.FacilityID)
	if err != nil {
		return Board{}, err
	}
	sortQueue(rows)
	b := Board{Date: day, Waiting: []BoardEntry{}, InRoom: []BoardEntry{}}
	var last *domain.Appointment
	for i := range rows {
		a := rows[i]
		_, clock := localDate(a.StartsAt, loc)
		e := BoardEntry{ID: a.ID, ShortName: shortName(patientName(a)), DoctorName: doctorShort(a.Doctor.FullName), Time: clock, Status: a.Status}
		if a.Status == domain.StatusInRoom {
			b.InRoom = append(b.InRoom, e)
			if a.CallSeq > 0 && a.CalledAt != nil && (last == nil || a.CallSeq > last.CallSeq) {
				last = &rows[i]
			}
			continue
		}
		b.Waiting = append(b.Waiting, e)
	}
	if last != nil {
		// The public screen gets the text with the short name: the full name must never appear on the board feed
		// (deviation from the sample in the issue, which shows the full name in `speech`).
		an := announce(settings, *last, shortName(patientName(*last)))
		b.NowCalling = &BoardCall{ID: last.ID, ShortName: an.ShortName, DoctorName: doctorShort(last.Doctor.FullName), Screen: an.Screen,
			Speech: an.Speech, CalledAt: *last.CalledAt, CallSeq: last.CallSeq, Repeat: an.Repeat}
	}
	return b, nil
}

// --- call settings ---

// GetCallSettings returns the facility's call settings (the defaults until an admin saves some).
func (s *Service) GetCallSettings(ctx context.Context, who authctx.Principal) (domain.CallSettings, error) {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return domain.CallSettings{}, domain.ErrForbidden
	}
	return s.store.CallSettings(ctx, who.FacilityID)
}

// PutCallSettings saves the facility's call settings. Admin only. Errors: ErrForbidden, *ValidationError.
func (s *Service) PutCallSettings(ctx context.Context, who authctx.Principal, c domain.CallSettings) (domain.CallSettings, error) {
	if !who.HasFacility() || !domain.CanConfigureCalls(who.Role) {
		return domain.CallSettings{}, domain.ErrForbidden
	}
	c.SpeechTemplate, c.ScreenTemplate, c.Room = strings.TrimSpace(c.SpeechTemplate), strings.TrimSpace(c.ScreenTemplate), strings.TrimSpace(c.Room)
	fields := map[string]string{}
	validateTemplate("speech_template", c.SpeechTemplate, fields)
	validateTemplate("screen_template", c.ScreenTemplate, fields)
	if c.Room == "" || utf8.RuneCountInString(c.Room) > domain.MaxRoomRunes {
		fields["room"] = fmt.Sprintf("required, at most %d characters", domain.MaxRoomRunes)
	}
	if c.Repeat < 1 || c.Repeat > 5 {
		fields["repeat"] = "must be 1 to 5"
	}
	if len(fields) > 0 {
		return domain.CallSettings{}, &domain.ValidationError{Fields: fields}
	}
	if err := s.store.SaveCallSettings(ctx, who.FacilityID, who.UserID, c); err != nil {
		return domain.CallSettings{}, err
	}
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: "queue.call_settings_update", Resource: "facility", ResourceID: who.FacilityID,
		Metadata: map[string]any{"repeat": c.Repeat}}); err != nil {
		return domain.CallSettings{}, fmt.Errorf("audit queue.call_settings_update: %w", err)
	}
	return c, nil
}

func validateTemplate(field, tpl string, fields map[string]string) {
	if tpl == "" || utf8.RuneCountInString(tpl) > domain.MaxTemplateRunes {
		fields[field] = fmt.Sprintf("required, at most %d characters", domain.MaxTemplateRunes)
		return
	}
	for _, m := range varRe.FindAllStringSubmatch(tpl, -1) {
		if !slices.Contains(allowedVars, m[1]) {
			fields[field] = "unknown variable {" + m[1] + "}; allowed: {nama}, {dokter}, {ruang}"
			return
		}
	}
}

// OpenVisit returns the visit a patient is in right now (checked in and not done, started within a day of now), the
// latest one if there are several, or nil. It is the port the records module uses for the chart header; the caller
// authorizes and audits its own access.
func (s *Service) OpenVisit(ctx context.Context, facilityID, patientID string) (*domain.Appointment, error) {
	now := s.now()
	rows, err := s.store.List(ctx, facilityID, domain.ListFilter{
		From: now.Add(-36 * time.Hour), To: now.Add(36 * time.Hour), PatientID: patientID,
		Statuses: []string{domain.StatusWaiting, domain.StatusInRoom, domain.StatusAtLab, domain.StatusBackFromLab},
		Kinds:    []string{domain.KindInPerson, domain.KindNew}, Limit: 20,
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	a := rows[len(rows)-1] // ordered by start: the latest (a patient is rarely in two visits at once)
	return &a, nil
}
