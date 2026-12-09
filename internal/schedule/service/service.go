// Package service implements the schedule use cases: weekly hours, leave, availability and bookable slots.
// Authorization (role + facility) and auditing happen here, never only in the HTTP layer.
package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	_ "time/tzdata" // facility time zones must resolve on hosts without a tz database
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/schedule/domain"
	"github.com/sangmul/medikmu-backend/internal/schedule/slots"
)

// Service holds the schedule use cases.
type Service struct {
	store domain.Store
	audit audit.Recorder
	appts domain.Appointments // nil until the appointments module is wired: nobody has any visits
	now   func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithAppointments supplies existing appointments (busy intervals and booked visits).
func WithAppointments(a domain.Appointments) Option { return func(s *Service) { s.appts = a } }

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

// --- hours ---

// HourInput is one requested working range ("HH:MM" strings as sent by the client).
type HourInput struct {
	Weekday int
	Start   string
	End     string
	Room    string
}

// HoursView is a doctor's week in the facility time zone.
type HoursView struct {
	Timezone string
	Hours    []slots.HourRange
	// AffectedAppointments counts booked future visits outside the hours just saved (set by SetHours only).
	AffectedAppointments int
}

// GetHours returns the weekly hours of a doctor.
func (s *Service) GetHours(ctx context.Context, who authctx.Principal, userID string) (HoursView, error) {
	if !who.HasFacility() || !domain.CanRead(who.Role) {
		return HoursView{}, domain.ErrForbidden
	}
	doc, err := s.store.Doctor(ctx, who.FacilityID, userID)
	if err != nil {
		return HoursView{}, err
	}
	hours, err := s.store.Hours(ctx, who.FacilityID, userID)
	if err != nil {
		return HoursView{}, err
	}
	return HoursView{Timezone: doc.Timezone, Hours: hours}, nil
}

// SetHours replaces the whole week. Admin, or the doctor themself. Existing visits that now fall outside the
// hours are counted, not cancelled. A bookable doctor must keep at least one range.
func (s *Service) SetHours(ctx context.Context, who authctx.Principal, userID string, in []HourInput) (HoursView, error) {
	if !who.HasFacility() || !domain.CanEdit(who.Role, who.UserID, userID) {
		return HoursView{}, domain.ErrForbidden
	}
	doc, err := s.store.Doctor(ctx, who.FacilityID, userID)
	if err != nil {
		return HoursView{}, err
	}
	hours, fields := validateHours(in)
	if len(fields) == 0 && len(hours) == 0 && doc.Bookable {
		fields["hours"] = "dokter yang dapat dipesan harus memiliki jam praktik; nonaktifkan pemesanan terlebih dahulu"
	}
	if len(fields) > 0 {
		return HoursView{}, &domain.ValidationError{Fields: fields}
	}
	loc, err := time.LoadLocation(doc.Timezone)
	if err != nil {
		return HoursView{}, fmt.Errorf("load facility time zone: %w", err)
	}
	if err := s.store.ReplaceHours(ctx, who.FacilityID, userID, hours); err != nil {
		return HoursView{}, err
	}
	affected, err := s.countOutside(ctx, who.FacilityID, userID, hours, loc)
	if err != nil {
		return HoursView{}, err
	}
	if err := s.audit.Record(ctx, audit.Entry{
		FacilityID: who.FacilityID, ActorID: who.UserID, Action: "doctor.hours.update", Resource: "doctor_hours", ResourceID: userID,
		Metadata: map[string]any{"ranges": len(hours), "affected_appointments": affected},
	}); err != nil {
		return HoursView{}, fmt.Errorf("audit doctor.hours.update: %w", err)
	}
	return HoursView{Timezone: doc.Timezone, Hours: hours, AffectedAppointments: affected}, nil
}

func (s *Service) countOutside(ctx context.Context, facilityID, userID string, hours []slots.HourRange, loc *time.Location) (int, error) {
	if s.appts == nil {
		return 0, nil
	}
	now := s.now()
	visits, err := s.appts.Booked(ctx, facilityID, userID, now, now.AddDate(0, 0, domain.MaxLeaveDays))
	if err != nil {
		return 0, fmt.Errorf("list booked visits: %w", err)
	}
	n := 0
	for _, v := range visits {
		if !slots.Within(hours, v.StartsAt, v.Minutes, loc) {
			n++
		}
	}
	return n, nil
}

func validateHours(in []HourInput) ([]slots.HourRange, map[string]string) {
	f := map[string]string{}
	if len(in) > domain.MaxHourRows {
		f["hours"] = fmt.Sprintf("maksimal %d rentang jam", domain.MaxHourRows)
		return nil, f
	}
	out := make([]slots.HourRange, 0, len(in))
	valid := make([]bool, len(in))
	for i, h := range in {
		key := fmt.Sprintf("hours[%d]", i)
		ok := true
		if h.Weekday < 0 || h.Weekday > 6 {
			f[key+".weekday"] = "harus 0 (Minggu) sampai 6 (Sabtu)"
			ok = false
		}
		start, sok := slots.ParseClock(strings.TrimSpace(h.Start))
		if !sok {
			f[key+".start_time"] = "format harus HH:MM"
			ok = false
		}
		end, eok := slots.ParseClock(strings.TrimSpace(h.End))
		if !eok {
			f[key+".end_time"] = "format harus HH:MM"
			ok = false
		}
		if sok && eok && end <= start {
			f[key+".end_time"] = "harus setelah jam mulai"
			ok = false
		}
		room := strings.TrimSpace(h.Room)
		if utf8.RuneCountInString(room) > domain.MaxRoomRunes {
			f[key+".room"] = fmt.Sprintf("maksimal %d karakter", domain.MaxRoomRunes)
			ok = false
		}
		valid[i] = ok
		out = append(out, slots.HourRange{Weekday: h.Weekday, StartMin: start, EndMin: end, Room: room})
	}
	for i := range out {
		if !valid[i] {
			continue
		}
		for j := 0; j < i; j++ {
			if valid[j] && out[j].Weekday == out[i].Weekday && out[i].StartMin < out[j].EndMin && out[j].StartMin < out[i].EndMin {
				f[fmt.Sprintf("hours[%d]", i)] = fmt.Sprintf("tumpang tindih dengan hours[%d]", j)
				break
			}
		}
	}
	if len(f) > 0 {
		return nil, f
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].Weekday != out[b].Weekday {
			return out[a].Weekday < out[b].Weekday
		}
		return out[a].StartMin < out[b].StartMin
	})
	return out, f
}

// HasHours reports whether the doctor has at least one weekly range. The doctors module uses it (through an
// adapter in cmd/api/main.go) for the rule "bookable requires an hours row".
func (s *Service) HasHours(ctx context.Context, facilityID, userID string) (bool, error) {
	hours, err := s.store.Hours(ctx, facilityID, userID)
	if err != nil {
		return false, err
	}
	return len(hours) > 0, nil
}

// --- leave ---

// LeaveQuery filters ListLeaves. Empty From means "today in the facility zone" unless IncludePast.
type LeaveQuery struct {
	From        string
	To          string
	IncludePast bool
}

// LeaveInput is a new leave.
type LeaveInput struct {
	From string
	To   string
	Type string
	Note string
}

// AffectedVisit is a booked visit that someone must move because of a new leave.
type AffectedVisit struct {
	ID          string
	Date        string
	Time        string
	Minutes     int
	PatientName string
	Reason      string
	Status      string
}

// LeaveResult is a created leave and the visits it covers.
type LeaveResult struct {
	Leave    domain.Leave
	Affected []AffectedVisit
}

// ListLeaves returns the doctor's leave, soonest first.
func (s *Service) ListLeaves(ctx context.Context, who authctx.Principal, userID string, q LeaveQuery) ([]domain.Leave, error) {
	if !who.HasFacility() || !domain.CanRead(who.Role) {
		return nil, domain.ErrForbidden
	}
	doc, err := s.store.Doctor(ctx, who.FacilityID, userID)
	if err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(doc.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load facility time zone: %w", err)
	}
	f := map[string]string{}
	from, to := q.From, q.To
	if from != "" {
		if _, err := slots.ParseDate(from); err != nil {
			f["from"] = "format tanggal harus YYYY-MM-DD"
		}
	} else if !q.IncludePast {
		from = slots.Today(s.now(), loc)
	}
	if to != "" {
		if _, err := slots.ParseDate(to); err != nil {
			f["to"] = "format tanggal harus YYYY-MM-DD"
		}
	}
	if len(f) > 0 {
		return nil, &domain.ValidationError{Fields: f}
	}
	return s.store.ListLeaves(ctx, who.FacilityID, userID, from, to)
}

// CreateLeave adds time off. Admin, or the doctor themself. Booked visits inside the period are returned, not
// cancelled: someone has to move them.
func (s *Service) CreateLeave(ctx context.Context, who authctx.Principal, userID string, in LeaveInput) (LeaveResult, error) {
	if !who.HasFacility() || !domain.CanEdit(who.Role, who.UserID, userID) {
		return LeaveResult{}, domain.ErrForbidden
	}
	doc, err := s.store.Doctor(ctx, who.FacilityID, userID)
	if err != nil {
		return LeaveResult{}, err
	}
	loc, err := time.LoadLocation(doc.Timezone)
	if err != nil {
		return LeaveResult{}, fmt.Errorf("load facility time zone: %w", err)
	}
	now := s.now()
	l, fields := validateLeave(in, slots.Today(now, loc))
	if len(fields) > 0 {
		return LeaveResult{}, &domain.ValidationError{Fields: fields}
	}
	l.FacilityID, l.DoctorID, l.CreatedBy, l.CreatedAt = who.FacilityID, userID, who.UserID, now
	saved, err := s.store.CreateLeave(ctx, l)
	if err != nil {
		return LeaveResult{}, err
	}
	affected, err := s.visitsOn(ctx, who.FacilityID, userID, saved.From, saved.To, loc)
	if err != nil {
		return LeaveResult{}, err
	}
	if err := s.audit.Record(ctx, audit.Entry{
		FacilityID: who.FacilityID, ActorID: who.UserID, Action: "doctor.leave.create", Resource: "doctor_leave", ResourceID: saved.ID,
		Metadata: map[string]any{"doctor_id": userID, "type": saved.Type, "affected_appointments": len(affected)},
	}); err != nil {
		return LeaveResult{}, fmt.Errorf("audit doctor.leave.create: %w", err)
	}
	return LeaveResult{Leave: saved, Affected: affected}, nil
}

func (s *Service) visitsOn(ctx context.Context, facilityID, userID, from, to string, loc *time.Location) ([]AffectedVisit, error) {
	out := []AffectedVisit{}
	if s.appts == nil {
		return out, nil
	}
	start, err := slots.Instant(from, 0, loc)
	if err != nil {
		return nil, err
	}
	last, err := slots.Instant(to, 0, loc)
	if err != nil {
		return nil, err
	}
	visits, err := s.appts.Booked(ctx, facilityID, userID, start, last.AddDate(0, 0, 1))
	if err != nil {
		return nil, fmt.Errorf("list booked visits: %w", err)
	}
	sort.Slice(visits, func(i, j int) bool { return visits[i].StartsAt.Before(visits[j].StartsAt) })
	for _, v := range visits {
		l := v.StartsAt.In(loc)
		out = append(out, AffectedVisit{ID: v.ID, Date: l.Format(slots.DateLayout), Time: l.Format("15:04"),
			Minutes: v.Minutes, PatientName: v.PatientName, Reason: v.Reason, Status: v.Status})
	}
	return out, nil
}

func validateLeave(in LeaveInput, today string) (domain.Leave, map[string]string) {
	f := map[string]string{}
	l := domain.Leave{From: strings.TrimSpace(in.From), To: strings.TrimSpace(in.To), Type: in.Type, Note: strings.TrimSpace(in.Note)}
	from, ferr := slots.ParseDate(l.From)
	to, terr := slots.ParseDate(l.To)
	if ferr != nil {
		f["from_date"] = "wajib diisi, format YYYY-MM-DD"
	}
	if terr != nil {
		f["to_date"] = "wajib diisi, format YYYY-MM-DD"
	}
	if ferr == nil && terr == nil {
		switch {
		case to.Before(from):
			f["to_date"] = "tidak boleh sebelum tanggal mulai"
		case l.To < today:
			f["to_date"] = "periode sudah berlalu"
		case int(to.Sub(from).Hours()/24)+1 > domain.MaxLeaveDays:
			f["to_date"] = fmt.Sprintf("maksimal %d hari", domain.MaxLeaveDays)
		}
	}
	if !domain.ValidLeaveType(l.Type) {
		f["type"] = "harus salah satu dari annual, sick, training, other"
	}
	if utf8.RuneCountInString(l.Note) > domain.MaxNoteRunes {
		f["note"] = fmt.Sprintf("maksimal %d karakter", domain.MaxNoteRunes)
	}
	return l, f
}

// DeleteLeave removes a leave. Admin, or the owning doctor.
func (s *Service) DeleteLeave(ctx context.Context, who authctx.Principal, id string) error {
	if !who.HasFacility() || (who.Role != "admin" && who.Role != "doctor") {
		return domain.ErrForbidden
	}
	l, err := s.store.GetLeave(ctx, who.FacilityID, id)
	if err != nil {
		return err
	}
	if !domain.CanEdit(who.Role, who.UserID, l.DoctorID) {
		return domain.ErrForbidden
	}
	if err := s.store.DeleteLeave(ctx, who.FacilityID, l.ID); err != nil {
		return err
	}
	if err := s.audit.Record(ctx, audit.Entry{
		FacilityID: who.FacilityID, ActorID: who.UserID, Action: "doctor.leave.delete", Resource: "doctor_leave", ResourceID: l.ID,
		Metadata: map[string]any{"doctor_id": l.DoctorID},
	}); err != nil {
		return fmt.Errorf("audit doctor.leave.delete: %w", err)
	}
	return nil
}

// --- availability and slots ---

// AvailabilityDay is one calendar day of the availability view.
type AvailabilityDay struct {
	slots.Day
	FreeSlots   int
	BookedSlots int
}

// Availability is the per-day view of a date range.
type Availability struct {
	Timezone string
	DoctorID string
	Days     []AvailabilityDay
}

// Availability returns one entry per day in [from, to] (at most 62 days) for the month calendar.
func (s *Service) Availability(ctx context.Context, who authctx.Principal, userID, from, to string) (Availability, error) {
	if !who.HasFacility() || !domain.CanRead(who.Role) {
		return Availability{}, domain.ErrForbidden
	}
	doc, err := s.store.Doctor(ctx, who.FacilityID, userID)
	if err != nil {
		return Availability{}, err
	}
	fields := map[string]string{}
	f, ferr := slots.ParseDate(from)
	t, terr := slots.ParseDate(to)
	if ferr != nil {
		fields["from"] = "wajib diisi, format YYYY-MM-DD"
	}
	if terr != nil {
		fields["to"] = "wajib diisi, format YYYY-MM-DD"
	}
	if ferr == nil && terr == nil {
		switch {
		case t.Before(f):
			fields["to"] = "tidak boleh sebelum from"
		case int(t.Sub(f).Hours()/24)+1 > domain.MaxAvailabilityDays:
			fields["to"] = fmt.Sprintf("rentang maksimal %d hari", domain.MaxAvailabilityDays)
		}
	}
	if len(fields) > 0 {
		return Availability{}, &domain.ValidationError{Fields: fields}
	}
	loc, err := time.LoadLocation(doc.Timezone)
	if err != nil {
		return Availability{}, fmt.Errorf("load facility time zone: %w", err)
	}
	in, err := s.inputs(ctx, who.FacilityID, userID, from, to, loc)
	if err != nil {
		return Availability{}, err
	}
	out := Availability{Timezone: doc.Timezone, DoctorID: userID}
	now := s.now()
	for d := f; !d.After(t); d = d.AddDate(0, 0, 1) {
		p := slots.Params{Hours: in.hours, Leaves: in.leaves, Busy: in.busy, Date: d.Format(slots.DateLayout),
			Minutes: doc.SlotMinutes, SlotMinutes: doc.SlotMinutes, Loc: loc, Now: now}
		day, err := slots.Compute(p)
		if err != nil {
			return Availability{}, err
		}
		ad := AvailabilityDay{Day: day}
		for _, sl := range day.Slots {
			switch {
			case sl.Available:
				ad.FreeSlots++
			case sl.Reason == slots.ReasonBooked:
				ad.BookedSlots++
			}
		}
		out.Days = append(out.Days, ad)
	}
	return out, nil
}

// SlotsResult is the slot grid of one date.
type SlotsResult struct {
	Timezone    string
	DoctorID    string
	Day         slots.Day
	SlotMinutes int
	Minutes     int
}

// Slots returns the bookable slots of one date for a visit of `minutes` (0 = the doctor's profile slot length).
func (s *Service) Slots(ctx context.Context, who authctx.Principal, userID, date string, minutes int) (SlotsResult, error) {
	if !who.HasFacility() || !domain.CanRead(who.Role) {
		return SlotsResult{}, domain.ErrForbidden
	}
	doc, err := s.store.Doctor(ctx, who.FacilityID, userID)
	if err != nil {
		return SlotsResult{}, err
	}
	fields := map[string]string{}
	if _, err := slots.ParseDate(date); err != nil {
		fields["date"] = "wajib diisi, format YYYY-MM-DD"
	}
	if minutes == 0 {
		minutes = doc.SlotMinutes
	}
	if minutes < domain.MinVisitMinutes || minutes > domain.MaxVisitMinutes {
		fields["minutes"] = fmt.Sprintf("harus antara %d dan %d", domain.MinVisitMinutes, domain.MaxVisitMinutes)
	}
	if len(fields) > 0 {
		return SlotsResult{}, &domain.ValidationError{Fields: fields}
	}
	loc, err := time.LoadLocation(doc.Timezone)
	if err != nil {
		return SlotsResult{}, fmt.Errorf("load facility time zone: %w", err)
	}
	in, err := s.inputs(ctx, who.FacilityID, userID, date, date, loc)
	if err != nil {
		return SlotsResult{}, err
	}
	day, err := slots.Compute(slots.Params{Hours: in.hours, Leaves: in.leaves, Busy: in.busy, Date: date,
		Minutes: minutes, SlotMinutes: doc.SlotMinutes, Loc: loc, Now: s.now()})
	if err != nil {
		return SlotsResult{}, err
	}
	return SlotsResult{Timezone: doc.Timezone, DoctorID: userID, Day: day, SlotMinutes: doc.SlotMinutes, Minutes: minutes}, nil
}

type scheduleInputs struct {
	hours  []slots.HourRange
	leaves []slots.Leave
	busy   []slots.Interval
}

// inputs loads what slots.Compute needs for the civil dates [from, to].
func (s *Service) inputs(ctx context.Context, facilityID, userID, from, to string, loc *time.Location) (scheduleInputs, error) {
	var in scheduleInputs
	var err error
	if in.hours, err = s.store.Hours(ctx, facilityID, userID); err != nil {
		return in, err
	}
	leaves, err := s.store.ListLeaves(ctx, facilityID, userID, from, to)
	if err != nil {
		return in, err
	}
	for _, l := range leaves {
		in.leaves = append(in.leaves, slots.Leave{ID: l.ID, From: l.From, To: l.To, Type: l.Type})
	}
	if s.appts != nil {
		start, err := slots.Instant(from, 0, loc)
		if err != nil {
			return in, err
		}
		last, err := slots.Instant(to, 0, loc)
		if err != nil {
			return in, err
		}
		if in.busy, err = s.appts.Busy(ctx, facilityID, userID, start, last.AddDate(0, 0, 1)); err != nil {
			return in, fmt.Errorf("list busy intervals: %w", err)
		}
	}
	return in, nil
}
