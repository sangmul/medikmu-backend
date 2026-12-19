// Package service implements the duty roster use cases (#69). Roles are checked here, not only in the handler.
package service

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/roster/domain"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Service holds the use cases.
type Service struct {
	store domain.Store
	staff domain.Staff
	audit audit.Recorder
	now   func() time.Time
	loc   *time.Location
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds a Service.
func New(store domain.Store, staff domain.Staff, rec audit.Recorder, opts ...Option) *Service {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	s := &Service{store: store, staff: staff, audit: rec, now: time.Now, loc: loc}
	for _, o := range opts {
		o(s)
	}
	return s
}

var (
	readRoles  = []string{domain.RoleAdmin, domain.RoleDoctor, domain.RoleNurse, domain.RoleStaff}
	adminOnly  = []string{domain.RoleAdmin}
	swapRoles  = []string{domain.RoleDoctor, domain.RoleAdmin}
	doctorOnly = []string{domain.RoleDoctor}
)

func gate(a authctx.Principal, roles []string) error {
	if !a.HasFacility() {
		return domain.ErrForbidden
	}
	for _, r := range roles {
		if a.Role == r {
			return nil
		}
	}
	return domain.ErrForbidden
}

func (s *Service) rec(ctx context.Context, a authctx.Principal, action, resource, id string, meta map[string]any) error {
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: action, Resource: resource, ResourceID: id, Metadata: meta}); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func (s *Service) member(ctx context.Context, facilityID, id string) (domain.Member, bool, error) {
	m, ok, err := s.staff.Member(ctx, facilityID, id)
	if err != nil {
		return domain.Member{}, false, fmt.Errorf("staff: %w", err)
	}
	return m, ok, nil
}

func (s *Service) today() string { return s.now().In(s.loc).Format("2006-01-02") }

// Roster is GET /roster.
type Roster struct {
	Shifts []domain.Shift
	Swaps  []domain.Swap
	Open   []domain.Open
	Now    *OnDuty
}

// OnDuty is who is on duty at the moment of the request.
type OnDuty struct {
	Date, Shift string
	Doctors     []string
}

func parseDate(s string, loc *time.Location) (time.Time, bool) {
	t, err := time.ParseInLocation("2006-01-02", s, loc)
	return t, err == nil
}

// Get is GET /roster. from defaults to the Monday of this week, to to from + 6 days.
func (s *Service) Get(ctx context.Context, a authctx.Principal, from, to string) (Roster, error) {
	if err := gate(a, readRoles); err != nil {
		return Roster{}, err
	}
	n := s.now().In(s.loc)
	if from == "" {
		back := (int(n.Weekday()) + 6) % 7
		from = time.Date(n.Year(), n.Month(), n.Day()-back, 0, 0, 0, 0, s.loc).Format("2006-01-02")
	}
	f, ok := parseDate(from, s.loc)
	if !ok {
		return Roster{}, &domain.ValidationError{Fields: map[string]string{"from": "format YYYY-MM-DD"}}
	}
	if to == "" {
		to = f.AddDate(0, 0, 6).Format("2006-01-02")
	}
	t, ok := parseDate(to, s.loc)
	if !ok {
		return Roster{}, &domain.ValidationError{Fields: map[string]string{"to": "format YYYY-MM-DD"}}
	}
	if t.Before(f) || t.Sub(f) > 31*24*time.Hour {
		return Roster{}, &domain.ValidationError{Fields: map[string]string{"to": "harus setelah from, maksimal 31 hari"}}
	}
	shifts, swaps, err := s.store.Range(ctx, a.FacilityID, from, to)
	if err != nil {
		return Roster{}, err
	}
	duty := map[string]bool{}
	for _, sh := range shifts {
		if sh.Role == domain.DoctorOnDuty {
			duty[sh.Date+"|"+sh.Shift] = true
		}
	}
	open := []domain.Open{}
	for d := f; !d.After(t); d = d.AddDate(0, 0, 1) {
		date := d.Format("2006-01-02")
		for _, sh := range domain.Shifts {
			if !duty[date+"|"+sh] {
				open = append(open, domain.Open{Date: date, Shift: sh})
			}
		}
	}
	date, shift := domain.ShiftAt(s.now(), s.loc)
	docs, err := s.store.DoctorsOn(ctx, a.FacilityID, date, shift)
	if err != nil {
		return Roster{}, err
	}
	return Roster{Shifts: shifts, Swaps: swaps, Open: open, Now: &OnDuty{Date: date, Shift: shift, Doctors: docs}}, nil
}

// OnDutyDoctor reports whether a doctor holds a doctor_on_duty shift at the moment. The inpatient module uses it for admissions.
func (s *Service) OnDutyDoctor(ctx context.Context, facilityID string, at time.Time) (bool, error) {
	date, shift := domain.ShiftAt(at, s.loc)
	docs, err := s.store.DoctorsOn(ctx, facilityID, date, shift)
	if err != nil {
		return false, err
	}
	return len(docs) > 0, nil
}

// ShiftInput is POST /roster/shifts.
type ShiftInput struct {
	Date, Shift, DoctorID, Specialty, Role, Phone string
}

// AddShift is POST /roster/shifts.
func (s *Service) AddShift(ctx context.Context, a authctx.Principal, in ShiftInput) (domain.Shift, error) {
	if err := gate(a, adminOnly); err != nil {
		return domain.Shift{}, err
	}
	in.Specialty, in.Phone = strings.TrimSpace(in.Specialty), strings.TrimSpace(in.Phone)
	f := map[string]string{}
	if _, ok := parseDate(in.Date, s.loc); !ok {
		f["date"] = "format YYYY-MM-DD"
	}
	if !domain.ValidShift(in.Shift) {
		f["shift"] = "harus morning, afternoon atau night"
	}
	if !domain.ValidRole(in.Role) {
		f["role"] = "tidak dikenal"
	}
	if len(in.Specialty) > 80 {
		f["specialty"] = "terlalu panjang"
	}
	if len(in.Phone) > 30 {
		f["phone"] = "terlalu panjang"
	}
	var m domain.Member
	if !uuidRe.MatchString(in.DoctorID) {
		f["doctor_user_id"] = "bukan UUID"
	} else {
		var ok bool
		var err error
		if m, ok, err = s.member(ctx, a.FacilityID, in.DoctorID); err != nil {
			return domain.Shift{}, err
		} else if !ok || m.Role != domain.RoleDoctor {
			f["doctor_user_id"] = "harus dokter di fasilitas ini"
		}
	}
	if len(f) > 0 {
		return domain.Shift{}, &domain.ValidationError{Fields: f}
	}
	sh, err := s.store.AddShift(ctx, a.FacilityID, domain.NewShift{Date: in.Date, Shift: in.Shift, DoctorID: m.ID, Doctor: m.Name, Specialty: in.Specialty, Role: in.Role, Phone: in.Phone, CreatedBy: a.UserID})
	if err != nil {
		return domain.Shift{}, err
	}
	return sh, s.rec(ctx, a, "roster.shift_add", "roster_shift", sh.ID, map[string]any{"date": sh.Date, "shift": sh.Shift, "role": sh.Role})
}

// DeleteShift is DELETE /roster/shifts/{id}.
func (s *Service) DeleteShift(ctx context.Context, a authctx.Principal, id string) error {
	if err := gate(a, adminOnly); err != nil {
		return err
	}
	if !uuidRe.MatchString(id) {
		return domain.ErrShiftNotFound
	}
	if err := s.store.DeleteShift(ctx, a.FacilityID, id); err != nil {
		return err
	}
	return s.rec(ctx, a, "roster.shift_delete", "roster_shift", id, nil)
}

// SwapInput is POST /roster/swaps.
type SwapInput struct {
	Kind, Date, Shift, CoverID, Reason string
}

// RequestSwap is POST /roster/swaps. The caller is the requester.
func (s *Service) RequestSwap(ctx context.Context, a authctx.Principal, in SwapInput) (domain.Swap, error) {
	if err := gate(a, swapRoles); err != nil {
		return domain.Swap{}, err
	}
	in.Reason = strings.TrimSpace(in.Reason)
	f := map[string]string{}
	if in.Kind != domain.KindSwap && in.Kind != domain.KindOff {
		f["kind"] = "harus swap atau off"
	}
	if _, ok := parseDate(in.Date, s.loc); !ok {
		f["date"] = "format YYYY-MM-DD"
	}
	if n := len([]rune(in.Reason)); n < 3 || n > 300 {
		f["reason"] = "3-300 karakter"
	}
	if in.Kind == domain.KindSwap && !domain.ValidShift(in.Shift) {
		f["shift"] = "harus morning, afternoon atau night"
	}
	if in.CoverID != "" && !uuidRe.MatchString(in.CoverID) {
		f["cover_user_id"] = "bukan UUID"
	}
	if len(f) > 0 {
		return domain.Swap{}, &domain.ValidationError{Fields: f}
	}
	if in.Kind == domain.KindSwap && in.CoverID == "" {
		return domain.Swap{}, domain.ErrCoverRequired
	}
	me, ok, err := s.member(ctx, a.FacilityID, a.UserID)
	if err != nil {
		return domain.Swap{}, err
	}
	if !ok {
		return domain.Swap{}, domain.ErrForbidden
	}
	n := domain.NewSwap{Kind: in.Kind, RequesterID: a.UserID, Requester: me.Name, Date: in.Date, Reason: in.Reason, Status: domain.Waiting}
	if in.Kind == domain.KindSwap {
		n.Shift = in.Shift
		on, err := s.store.OnShift(ctx, a.FacilityID, a.UserID, in.Date, in.Shift)
		if err != nil {
			return domain.Swap{}, err
		}
		if !on {
			return domain.Swap{}, domain.ErrNotOnThatShift
		}
	}
	if in.CoverID != "" {
		cm, ok, err := s.member(ctx, a.FacilityID, in.CoverID)
		if err != nil {
			return domain.Swap{}, err
		}
		if !ok || cm.Role != domain.RoleDoctor || cm.ID == a.UserID {
			return domain.Swap{}, &domain.ValidationError{Fields: map[string]string{"cover_user_id": "harus dokter lain di fasilitas ini"}}
		}
		n.CoverID, n.Cover, n.Status = cm.ID, cm.Name, domain.WaitingColleague
	}
	sw, err := s.store.CreateSwap(ctx, a.FacilityID, n)
	if err != nil {
		return domain.Swap{}, err
	}
	return sw, s.rec(ctx, a, "roster.swap_request", "roster_swap", sw.ID, map[string]any{"kind": sw.Kind, "date": sw.Date})
}

// Agree is POST /roster/swaps/{id}/agree: only the named cover.
func (s *Service) Agree(ctx context.Context, a authctx.Principal, id string) (domain.Swap, error) {
	if err := gate(a, doctorOnly); err != nil {
		return domain.Swap{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Swap{}, domain.ErrSwapNotFound
	}
	sw, err := s.store.Agree(ctx, a.FacilityID, id, a.UserID)
	if err != nil {
		return domain.Swap{}, err
	}
	return sw, s.rec(ctx, a, "roster.swap_agree", "roster_swap", sw.ID, nil)
}

// Decide is POST /roster/swaps/{id}/decide.
func (s *Service) Decide(ctx context.Context, a authctx.Principal, id string, approve bool, note string) (domain.Swap, error) {
	if err := gate(a, adminOnly); err != nil {
		return domain.Swap{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Swap{}, domain.ErrSwapNotFound
	}
	note = strings.TrimSpace(note)
	if len(note) > 300 {
		return domain.Swap{}, &domain.ValidationError{Fields: map[string]string{"note": "terlalu panjang"}}
	}
	sw, err := s.store.Decide(ctx, a.FacilityID, id, approve, note, a.UserID)
	if err != nil {
		return domain.Swap{}, err
	}
	return sw, s.rec(ctx, a, "roster.swap_decide", "roster_swap", sw.ID, map[string]any{"approve": approve})
}
