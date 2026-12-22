// Package service implements the inpatient capacity use cases (#64). Roles are checked here, not only in the handler.
package service

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Service holds the use cases.
type Service struct {
	store      domain.Store
	facilities domain.Facilities
	occupants  domain.Occupants
	audit      audit.Recorder
	adm        domain.AdmissionStore
	staff      domain.Staff
	patients   domain.Patients
	billing    domain.Billing
	duty       domain.Duty
	med        domain.MedStore
	pharm      domain.Pharmacy
	doseBill   domain.DoseBilling
	now        func() time.Time
	loc        *time.Location
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithDuty lets the duty roster stand in for the manual on-duty confirmation.
func WithDuty(d domain.Duty) Option { return func(s *Service) { s.duty = d } }

// WithOccupants supplies the active stays (admissions, #65).
func WithOccupants(o domain.Occupants) Option { return func(s *Service) { s.occupants = o } }

// New builds a Service.
func New(store domain.Store, facilities domain.Facilities, rec audit.Recorder, opts ...Option) *Service {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	s := &Service{store: store, facilities: facilities, audit: rec, now: time.Now, loc: loc}
	for _, o := range opts {
		o(s)
	}
	return s
}

var (
	readRoles    = []string{domain.RoleAdmin, domain.RoleDoctor, domain.RoleNurse, domain.RoleStaff}
	cleanedRoles = []string{domain.RoleNurse, domain.RoleAdmin, domain.RoleStaff}
	adminOnly    = []string{domain.RoleAdmin}
)

func allowed(a authctx.Principal, roles []string) bool {
	if !a.HasFacility() {
		return false
	}
	for _, r := range roles {
		if a.Role == r {
			return true
		}
	}
	return false
}

// gate checks the role and that the facility can offer inpatient care at all.
func (s *Service) gate(ctx context.Context, a authctx.Principal, roles []string) error {
	if !allowed(a, roles) {
		return domain.ErrForbidden
	}
	kind, err := s.facilities.Kind(ctx, a.FacilityID)
	if err != nil {
		return fmt.Errorf("facility kind: %w", err)
	}
	if kind != "clinic" && kind != "hospital" {
		return domain.ErrNotAvailable
	}
	return nil
}

func (s *Service) rec(ctx context.Context, a authctx.Principal, action, resource, id string, meta map[string]any) error {
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: action, Resource: resource, ResourceID: id, Metadata: meta}); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

// Settings is GET /inpatient/settings.
func (s *Service) Settings(ctx context.Context, a authctx.Principal) (domain.Settings, error) {
	if err := s.gate(ctx, a, readRoles); err != nil {
		return domain.Settings{}, err
	}
	return s.store.Settings(ctx, a.FacilityID)
}

// UpdateSettings is PUT /inpatient/settings.
func (s *Service) UpdateSettings(ctx context.Context, a authctx.Principal, in domain.SettingsInput) (domain.Settings, error) {
	if err := s.gate(ctx, a, adminOnly); err != nil {
		return domain.Settings{}, err
	}
	if in.BedCount < 0 || in.BedCount > domain.MaxBeds {
		return domain.Settings{}, &domain.ValidationError{Fields: map[string]string{"bed_count": fmt.Sprintf("harus antara 0 dan %d", domain.MaxBeds)}}
	}
	out, err := s.store.Save(ctx, a.FacilityID, a.UserID, in)
	if err != nil {
		return domain.Settings{}, err
	}
	if err := s.rec(ctx, a, "inpatient.settings_update", "inpatient_settings", a.FacilityID,
		map[string]any{"enabled": out.Enabled, "on_duty_confirmed": out.OnDutyConfirmed, "bed_count": out.BedCount}); err != nil {
		return domain.Settings{}, err
	}
	return out, nil
}

// Ward is a ward with its bed count.
type Ward struct {
	ID       string
	Label    string
	BedCount int
}

// Wards is GET /inpatient/wards.
func (s *Service) Wards(ctx context.Context, a authctx.Principal) ([]Ward, error) {
	if err := s.gate(ctx, a, readRoles); err != nil {
		return nil, err
	}
	beds, err := s.store.Beds(ctx, a.FacilityID, domain.BedFilter{})
	if err != nil {
		return nil, err
	}
	count := map[string]int{}
	for _, b := range beds {
		count[b.Ward]++
	}
	out := make([]Ward, 0, len(domain.Wards))
	for _, w := range domain.Wards {
		out = append(out, Ward{ID: w, Label: "Ward " + w, BedCount: count[w]})
	}
	return out, nil
}

// BedView is a bed with the stay computations for the moment of the request.
type BedView struct {
	domain.Bed
	StayDay   int
	NearLimit bool
	OverStay  bool
}

func (s *Service) view(b domain.Bed) BedView {
	v := BedView{Bed: b}
	if b.Stay != nil {
		v.StayDay = domain.StayDay(b.Stay.AdmittedAt, s.now(), s.loc)
		v.NearLimit, v.OverStay = domain.NearLimit(v.StayDay), domain.OverStay(v.StayDay)
	}
	return v
}

// withStays attaches the active stays to occupied beds.
func (s *Service) withStays(ctx context.Context, facilityID string, beds []domain.Bed) error {
	if s.occupants == nil {
		return nil
	}
	stays, err := s.occupants.Stays(ctx, facilityID)
	if err != nil {
		return fmt.Errorf("stays: %w", err)
	}
	for i := range beds {
		if st, ok := stays[beds[i].ID]; ok {
			st := st
			beds[i].Stay = &st
		}
	}
	return nil
}

// Beds is GET /inpatient/beds. Occupants are medical data, so the read is audited (one row, fail closed).
func (s *Service) Beds(ctx context.Context, a authctx.Principal, f domain.BedFilter) ([]BedView, error) {
	if err := s.gate(ctx, a, readRoles); err != nil {
		return nil, err
	}
	fields := map[string]string{}
	if f.Ward != "" && f.Ward != "A" && f.Ward != "B" && f.Ward != "C" {
		fields["ward"] = "harus A, B atau C"
	}
	if f.Status != "" && !domain.ValidStatus(f.Status) {
		fields["status"] = "tidak dikenal"
	}
	if len(fields) > 0 {
		return nil, &domain.ValidationError{Fields: fields}
	}
	beds, err := s.store.Beds(ctx, a.FacilityID, f)
	if err != nil {
		return nil, err
	}
	if err := s.withStays(ctx, a.FacilityID, beds); err != nil {
		return nil, err
	}
	if err := s.rec(ctx, a, "inpatient.beds_list", "bed", "", map[string]any{"count": len(beds)}); err != nil {
		return nil, err
	}
	out := make([]BedView, len(beds))
	for i, b := range beds {
		out[i] = s.view(b)
	}
	return out, nil
}

// Summary is GET /inpatient/bed-board/summary.
func (s *Service) Summary(ctx context.Context, a authctx.Principal) (domain.Counts, error) {
	if err := s.gate(ctx, a, readRoles); err != nil {
		return domain.Counts{}, err
	}
	beds, err := s.store.Beds(ctx, a.FacilityID, domain.BedFilter{})
	if err != nil {
		return domain.Counts{}, err
	}
	if err := s.withStays(ctx, a.FacilityID, beds); err != nil {
		return domain.Counts{}, err
	}
	c := domain.Counts{Total: len(beds)}
	for _, b := range beds {
		switch b.Status {
		case domain.StatusOccupied:
			c.Occupied++
			v := s.view(b)
			if v.OverStay {
				c.OverStay++
			}
			if v.NearLimit {
				c.DueToday++
			}
		case domain.StatusCleaning:
			c.Cleaning++
		case domain.StatusOutOfService:
			c.OutOfService++
		default:
			c.Free++
		}
	}
	if s.occupants != nil {
		n := s.now().In(s.loc)
		midnight := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, s.loc)
		if c.AdmittedToday, err = s.occupants.AdmittedSince(ctx, a.FacilityID, midnight); err != nil {
			return domain.Counts{}, fmt.Errorf("admitted today: %w", err)
		}
	}
	return c, nil
}

// MarkCleaned is POST /inpatient/beds/{id}/cleaned.
func (s *Service) MarkCleaned(ctx context.Context, a authctx.Principal, id string) (BedView, error) {
	if err := s.gate(ctx, a, cleanedRoles); err != nil {
		return BedView{}, err
	}
	if !uuidRe.MatchString(id) {
		return BedView{}, domain.ErrBedNotFound
	}
	b, err := s.store.MarkCleaned(ctx, a.FacilityID, id)
	if err != nil {
		return BedView{}, err
	}
	if err := s.rec(ctx, a, "inpatient.bed_cleaned", "bed", id, nil); err != nil {
		return BedView{}, err
	}
	return s.view(b), nil
}

// SetOutOfService is PUT /inpatient/beds/{id}/out-of-service.
func (s *Service) SetOutOfService(ctx context.Context, a authctx.Principal, id string, out bool, reason string) (BedView, error) {
	if err := s.gate(ctx, a, adminOnly); err != nil {
		return BedView{}, err
	}
	if !uuidRe.MatchString(id) {
		return BedView{}, domain.ErrBedNotFound
	}
	if out && (reason == "" || len([]rune(reason)) > 200) {
		return BedView{}, &domain.ValidationError{Fields: map[string]string{"reason": "wajib diisi, maksimal 200 karakter"}}
	}
	if !out {
		reason = ""
	}
	b, err := s.store.SetOutOfService(ctx, a.FacilityID, id, out, reason)
	if err != nil {
		return BedView{}, err
	}
	if err := s.rec(ctx, a, "inpatient.bed_out_of_service", "bed", id, map[string]any{"out_of_service": out}); err != nil {
		return BedView{}, err
	}
	return s.view(b), nil
}
