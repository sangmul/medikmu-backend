// Package service implements the maternal-child use cases (#34). Staff book pregnancies and record antenatal, postnatal and
// newborn visits for their facility's patients; the patient app reads the same records over every linked record of a family
// member the caller owns, in plain language without the clinical alerts.
package service

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/maternal/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var (
	uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	wib    = time.FixedZone("WIB", 7*3600)
)

// ErrBPRequired is returned for a postnatal visit without a blood pressure.
var ErrBPRequired = fmt.Errorf("blood pressure required")

// Service holds the use cases.
type Service struct {
	store    domain.Store
	patients domain.Patients
	members  domain.Members
	audit    audit.Recorder
	now      func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithMembers connects the patient app's access rule (#28). Without it the /kia endpoints answer ErrForbidden.
func WithMembers(m domain.Members) Option { return func(s *Service) { s.members = m } }

// New builds a Service.
func New(store domain.Store, patients domain.Patients, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, patients: patients, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Today is the current date in Asia/Jakarta.
func (s *Service) Today() string { return s.now().In(wib).Format(time.DateOnly) }

func (s *Service) record(ctx context.Context, facilityID, actorID, role, action, resourceID, patientID string, meta map[string]any) error {
	err := s.audit.Record(ctx, audit.Entry{FacilityID: facilityID, ActorID: actorID, ActorRole: role, Action: action, Resource: "pregnancy", ResourceID: resourceID, PatientID: patientID, Metadata: meta})
	if err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func staff(a authctx.Principal) error {
	if !a.HasFacility() || !domain.CanCare(a.Role) {
		return domain.ErrForbidden
	}
	return nil
}

func text(f map[string]string, name, v string, max int, required bool) string {
	v = strings.TrimSpace(v)
	switch n := utf8.RuneCountInString(v); {
	case n == 0 && required:
		f[name] = "required"
	case n > max:
		f[name] = fmt.Sprintf("must be at most %d characters", max)
	}
	return v
}

func oneOf(f map[string]string, name, v string, allowed []string) {
	if !slices.Contains(allowed, v) {
		f[name] = "must be one of: " + strings.Join(allowed, ", ")
	}
}

func rangeF(f map[string]string, name string, v *float64, lo, hi float64) {
	if v != nil && (*v < lo || *v > hi) {
		f[name] = fmt.Sprintf("must be between %g and %g", lo, hi)
	}
}

func rangeI(f map[string]string, name string, v *int, lo, hi int) {
	if v != nil && (*v < lo || *v > hi) {
		f[name] = fmt.Sprintf("must be between %d and %d", lo, hi)
	}
}

func subset(f map[string]string, name string, vals, allowed []string) []string {
	out := []string{}
	for _, v := range vals {
		if !slices.Contains(allowed, v) {
			f[name] = "has an unknown value: " + v
			return out
		}
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func bpPair(f map[string]string, sys, dia *int) {
	switch {
	case (sys == nil) != (dia == nil):
		f["bp"] = "enter both numbers of the blood pressure"
	case sys != nil && *sys <= *dia:
		f["bp"] = "the top number must be higher than the bottom"
	}
	rangeI(f, "bp_sys", sys, 50, 300)
	rangeI(f, "bp_dia", dia, 20, 200)
}

func (s *Service) pregnancy(ctx context.Context, a authctx.Principal, id string) (domain.Pregnancy, error) {
	if err := staff(a); err != nil {
		return domain.Pregnancy{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Pregnancy{}, domain.ErrPregnancyNotFound
	}
	return s.store.GetPregnancy(ctx, a.FacilityID, id)
}

func (s *Service) subject(ctx context.Context, a authctx.Principal, patientID string) (domain.Subject, error) {
	if err := staff(a); err != nil {
		return domain.Subject{}, err
	}
	if !uuidRe.MatchString(patientID) {
		return domain.Subject{}, domain.ErrPatientNotFound
	}
	return s.patients.Subject(ctx, a.FacilityID, patientID)
}

// BookInput is POST /patients/{id}/pregnancies.
type BookInput struct {
	LMP                   string
	Gravida, Para         int
	Risks                 []string
	PreWeightKg, HeightCm *float64
}

// Book books a pregnancy (admin, doctor, nurse). ErrPregnancyActive when one is already active.
func (s *Service) Book(ctx context.Context, a authctx.Principal, patientID string, in BookInput) (domain.Pregnancy, error) {
	sub, err := s.subject(ctx, a, patientID)
	if err != nil {
		return domain.Pregnancy{}, err
	}
	f := map[string]string{}
	today := s.Today()
	switch {
	case !domain.ValidDate(in.LMP):
		f["lmp"] = "format YYYY-MM-DD"
	case in.LMP > today:
		f["lmp"] = "cannot be in the future"
	case domain.WeeksOn(in.LMP, today) > 44:
		f["lmp"] = "is more than 44 weeks ago"
	}
	if in.Gravida < 1 || in.Gravida > 20 {
		f["gravida"] = "must be between 1 and 20 (this pregnancy included)"
	}
	if in.Para < 0 || in.Para >= in.Gravida {
		f["para"] = "must be less than gravida"
	}
	risks := subset(f, "risks", in.Risks, domain.RiskFactors)
	rangeF(f, "pre_pregnancy_weight_kg", in.PreWeightKg, 25, 200)
	rangeF(f, "height_cm", in.HeightCm, 100, 220)
	if len(f) > 0 {
		return domain.Pregnancy{}, &domain.ValidationError{Fields: f}
	}
	p, err := s.store.CreatePregnancy(ctx, domain.Pregnancy{FacilityID: a.FacilityID, PatientID: sub.ID, LMP: in.LMP, Gravida: in.Gravida, Para: in.Para, Risks: risks,
		PreWeightKg: in.PreWeightKg, HeightCm: in.HeightCm, CreatedBy: a.UserID})
	if err != nil {
		return domain.Pregnancy{}, err
	}
	if err := s.record(ctx, a.FacilityID, a.UserID, a.Role, "pregnancy.create", p.ID, sub.ID, nil); err != nil {
		return domain.Pregnancy{}, err
	}
	return p, nil
}

// Pregnancies lists the patient's pregnancies, newest first. Audited.
func (s *Service) Pregnancies(ctx context.Context, a authctx.Principal, patientID string) ([]domain.Pregnancy, error) {
	sub, err := s.subject(ctx, a, patientID)
	if err != nil {
		return nil, err
	}
	list, err := s.store.ListPregnancies(ctx, a.FacilityID, sub.ID)
	if err != nil {
		return nil, err
	}
	if err := s.record(ctx, a.FacilityID, a.UserID, a.Role, "pregnancy.read", "", sub.ID, nil); err != nil {
		return nil, err
	}
	return list, nil
}

// Detail is a pregnancy with everything recorded under it.
type Detail struct {
	Pregnancy domain.Pregnancy
	Visits    []domain.Visit
	Postnatal []domain.Postnatal
	Neonatal  []domain.Neonatal
	BirthCare *domain.BirthCare
	Today     string
}

// Get returns a pregnancy with its visits (admin, doctor, nurse). Audited.
func (s *Service) Get(ctx context.Context, a authctx.Principal, id string) (Detail, error) {
	p, err := s.pregnancy(ctx, a, id)
	if err != nil {
		return Detail{}, err
	}
	d := Detail{Pregnancy: p, Today: s.Today()}
	if d.Visits, err = s.store.ListVisits(ctx, a.FacilityID, p.ID); err != nil {
		return Detail{}, err
	}
	if p.Status == domain.StatusDelivered {
		if d.Postnatal, err = s.store.ListPostnatal(ctx, a.FacilityID, p.ID); err != nil {
			return Detail{}, err
		}
		if d.Neonatal, err = s.store.ListNeonatal(ctx, a.FacilityID, p.ID); err != nil {
			return Detail{}, err
		}
		if d.BirthCare, err = s.store.GetBirthCare(ctx, a.FacilityID, p.ID); err != nil {
			return Detail{}, err
		}
	}
	if err := s.record(ctx, a.FacilityID, a.UserID, a.Role, "pregnancy.read", p.ID, p.PatientID, nil); err != nil {
		return Detail{}, err
	}
	return d, nil
}

// VisitInput is POST /pregnancies/{id}/visits.
type VisitInput struct {
	Date                           string
	WeightKg, LilaCm, FundalCm, Hb *float64
	BPSys, BPDia, FHR              *int
	Td                             bool
	Checks                         []domain.Check
	Note, SharedNote               string
}

// CheckKeys are the structured antenatal checks a visit can record, and their statuses.
var (
	CheckKeys     = []string{"blood_tests", "triple_elimination", "usg_t1", "usg_t3", "glucose", "td"}
	CheckStatuses = []string{"done", "abnormal"}
)

// AddVisit records an antenatal visit and returns it with the staff alerts of its readings.
func (s *Service) AddVisit(ctx context.Context, a authctx.Principal, pregnancyID string, in VisitInput) (domain.Visit, []domain.Alert, error) {
	p, err := s.pregnancy(ctx, a, pregnancyID)
	if err != nil {
		return domain.Visit{}, nil, err
	}
	if p.Status != domain.StatusActive {
		return domain.Visit{}, nil, domain.ErrPregnancyClosed
	}
	f := map[string]string{}
	switch {
	case !domain.ValidDate(in.Date):
		f["date"] = "format YYYY-MM-DD"
	case in.Date > s.Today():
		f["date"] = "cannot be in the future"
	case in.Date < p.LMP:
		return domain.Visit{}, nil, domain.ErrDateBeforeLMP
	}
	bpPair(f, in.BPSys, in.BPDia)
	rangeF(f, "weight_kg", in.WeightKg, 25, 200)
	rangeF(f, "lila_cm", in.LilaCm, 10, 50)
	rangeF(f, "fundal_cm", in.FundalCm, 5, 60)
	rangeF(f, "hb", in.Hb, 2, 20)
	rangeI(f, "fhr", in.FHR, 40, 240)
	note := text(f, "note", in.Note, domain.MaxNoteRunes, false)
	shared := text(f, "shared_note", in.SharedNote, domain.MaxNoteRunes, false)
	seen := map[string]bool{}
	for _, c := range in.Checks {
		switch {
		case !slices.Contains(CheckKeys, c.Key):
			f["checks"] = "unknown check: " + c.Key
		case !slices.Contains(CheckStatuses, c.Status):
			f["checks"] = "status must be done or abnormal"
		case seen[c.Key]:
			f["checks"] = "duplicate check: " + c.Key
		case utf8.RuneCountInString(c.Value) > 60:
			f["checks"] = "value is too long"
		}
		seen[c.Key] = true
	}
	hasReading := in.BPSys != nil || in.WeightKg != nil || in.FHR != nil || in.LilaCm != nil || in.FundalCm != nil || in.Hb != nil || in.Td || len(in.Checks) > 0
	if len(f) == 0 && !hasReading && note == "" {
		f["readings"] = "record at least one reading or a note"
	}
	if len(f) > 0 {
		return domain.Visit{}, nil, &domain.ValidationError{Fields: f}
	}
	checks := in.Checks
	if checks == nil {
		checks = []domain.Check{}
	}
	v, err := s.store.AddVisit(ctx, domain.Visit{PregnancyID: p.ID, FacilityID: a.FacilityID, PatientID: p.PatientID, Date: in.Date, Weeks: domain.WeeksOn(p.LMP, in.Date),
		WeightKg: in.WeightKg, LilaCm: in.LilaCm, FundalCm: in.FundalCm, Hb: in.Hb, BPSys: in.BPSys, BPDia: in.BPDia, FHR: in.FHR, Td: in.Td, Checks: checks, Note: note, SharedNote: shared, CreatedBy: a.UserID})
	if err != nil {
		return domain.Visit{}, nil, err
	}
	if err := s.record(ctx, a.FacilityID, a.UserID, a.Role, "anc_visit.create", v.ID, p.PatientID, map[string]any{"pregnancy_id": p.ID, "weeks": v.Weeks}); err != nil {
		return domain.Visit{}, nil, err
	}
	return v, domain.VisitAlerts(v), nil
}

// Close closes a pregnancy with an outcome. status must match the outcome kind (delivered or ended).
func (s *Service) Close(ctx context.Context, a authctx.Principal, id, status string, o domain.Outcome) (domain.Pregnancy, error) {
	p, err := s.pregnancy(ctx, a, id)
	if err != nil {
		return domain.Pregnancy{}, err
	}
	if p.Status != domain.StatusActive {
		return domain.Pregnancy{}, domain.ErrPregnancyClosed
	}
	f := map[string]string{}
	want, ok := domain.Outcomes[o.Kind]
	switch {
	case !ok:
		f["kind"] = "must be one of the listed outcomes"
	case status != want:
		f["status"] = "does not match the outcome: " + want
	}
	o.Note = text(f, "note", o.Note, domain.MaxNoteRunes, false)
	switch {
	case !domain.ValidDate(o.Date):
		f["date"] = "format YYYY-MM-DD"
	case o.Date > s.Today():
		f["date"] = "cannot be in the future"
	case o.Date < p.LMP && len(f) == 0:
		return domain.Pregnancy{}, domain.ErrDateBeforeLMP
	}
	if len(f) > 0 {
		return domain.Pregnancy{}, &domain.ValidationError{Fields: f}
	}
	out, err := s.store.ClosePregnancy(ctx, a.FacilityID, p.ID, want, o)
	if err != nil {
		return domain.Pregnancy{}, err
	}
	// The outcome kind is sensitive (a miscarriage): the audit row carries the status only.
	if err := s.record(ctx, a.FacilityID, a.UserID, a.Role, "pregnancy.close", p.ID, p.PatientID, map[string]any{"status": want}); err != nil {
		return domain.Pregnancy{}, err
	}
	return out, nil
}

// PostnatalInput is POST /pregnancies/{id}/postnatal-visits.
type PostnatalInput struct {
	Date                    string
	BPSys, BPDia            *int
	TempC                   *float64
	Lochia, Fundus, Feeding string
	VitaminA                bool
	FamilyPlanning          string
	Signs                   []string
	Note                    string
}

// AddPostnatal records a KF visit; the window follows from the days since birth.
func (s *Service) AddPostnatal(ctx context.Context, a authctx.Principal, pregnancyID string, in PostnatalInput) (domain.Postnatal, []domain.Alert, error) {
	p, err := s.pregnancy(ctx, a, pregnancyID)
	if err != nil {
		return domain.Postnatal{}, nil, err
	}
	if p.Status != domain.StatusDelivered || p.Outcome == nil {
		return domain.Postnatal{}, nil, domain.ErrNotDelivered
	}
	f := map[string]string{}
	window := ""
	switch {
	case !domain.ValidDate(in.Date):
		f["date"] = "format YYYY-MM-DD"
	case in.Date < p.Outcome.Date:
		f["date"] = "is before the birth"
	case in.Date > s.Today():
		f["date"] = "cannot be in the future"
	default:
		if window = domain.WindowFor(domain.KFWindows, domain.DaysBetween(p.Outcome.Date, in.Date)); window == "" {
			return domain.Postnatal{}, nil, domain.ErrAfterPostnatalPeriod
		}
	}
	bpPair(f, in.BPSys, in.BPDia)
	rangeF(f, "temp_c", in.TempC, 34, 42)
	oneOf(f, "lochia", in.Lochia, domain.Lochia)
	oneOf(f, "fundus", in.Fundus, domain.Fundus)
	oneOf(f, "feeding", in.Feeding, domain.Feeding)
	signs := subset(f, "signs", in.Signs, domain.PostnatalSigns)
	note := text(f, "note", in.Note, domain.MaxNoteRunes, false)
	fp := text(f, "family_planning", in.FamilyPlanning, 60, false)
	if len(f) > 0 {
		return domain.Postnatal{}, nil, &domain.ValidationError{Fields: f}
	}
	if in.BPSys == nil {
		return domain.Postnatal{}, nil, ErrBPRequired
	}
	v, err := s.store.AddPostnatal(ctx, domain.Postnatal{PregnancyID: p.ID, FacilityID: a.FacilityID, PatientID: p.PatientID, Date: in.Date, Window: window, BPSys: *in.BPSys, BPDia: *in.BPDia,
		TempC: in.TempC, Lochia: in.Lochia, Fundus: in.Fundus, Feeding: in.Feeding, VitaminA: in.VitaminA, FamilyPlanning: fp, Signs: signs, Note: note, CreatedBy: a.UserID})
	if err != nil {
		return domain.Postnatal{}, nil, err
	}
	if err := s.record(ctx, a.FacilityID, a.UserID, a.Role, "postnatal_visit.create", v.ID, p.PatientID, map[string]any{"pregnancy_id": p.ID, "window": window}); err != nil {
		return domain.Postnatal{}, nil, err
	}
	return v, domain.PostnatalAlerts(v), nil
}

// NeonatalInput is POST /pregnancies/{id}/neonatal-visits.
type NeonatalInput struct {
	Date                    string
	WeightG, BreathsPerMin  *int
	LengthCm, HeadCm, TempC *float64
	Feeding, Cord           string
	Signs, GivenNow         []string
	Counselled, Referred    bool
	Note                    string
}

// AddNeonatal records a KN visit of a baby born alive.
func (s *Service) AddNeonatal(ctx context.Context, a authctx.Principal, pregnancyID string, in NeonatalInput) (domain.Neonatal, []domain.Alert, error) {
	p, err := s.pregnancy(ctx, a, pregnancyID)
	if err != nil {
		return domain.Neonatal{}, nil, err
	}
	if !p.IsLiveBirth() {
		return domain.Neonatal{}, nil, domain.ErrNotLiveBirth
	}
	f := map[string]string{}
	window := ""
	switch {
	case !domain.ValidDate(in.Date):
		f["date"] = "format YYYY-MM-DD"
	case in.Date < p.Outcome.Date:
		f["date"] = "is before the birth"
	case in.Date > s.Today():
		f["date"] = "cannot be in the future"
	default:
		if window = domain.WindowFor(domain.KNWindows, domain.DaysBetween(p.Outcome.Date, in.Date)); window == "" {
			return domain.Neonatal{}, nil, domain.ErrAfterNeonatalPeriod
		}
	}
	rangeI(f, "weight_g", in.WeightG, 500, 6000)
	rangeF(f, "temp_c", in.TempC, 33, 42)
	rangeI(f, "breaths_per_min", in.BreathsPerMin, 10, 120)
	rangeF(f, "length_cm", in.LengthCm, 30, 70)
	rangeF(f, "head_cm", in.HeadCm, 25, 45)
	oneOf(f, "feeding", in.Feeding, domain.Feeding)
	oneOf(f, "cord", in.Cord, domain.Cords)
	signs := subset(f, "signs", in.Signs, domain.NeonatalSigns)
	given := subset(f, "given_now", in.GivenNow, domain.GivenNow)
	note := text(f, "note", in.Note, domain.MaxNoteRunes, false)
	if len(f) == 0 && in.WeightG == nil && in.TempC == nil && in.BreathsPerMin == nil {
		f["readings"] = "record at least the weight, the temperature or the breathing rate"
	}
	if len(f) > 0 {
		return domain.Neonatal{}, nil, &domain.ValidationError{Fields: f}
	}
	v, err := s.store.AddNeonatal(ctx, domain.Neonatal{PregnancyID: p.ID, FacilityID: a.FacilityID, PatientID: p.PatientID, Date: in.Date, Window: window, WeightG: in.WeightG,
		LengthCm: in.LengthCm, HeadCm: in.HeadCm, TempC: in.TempC, BreathsPerMin: in.BreathsPerMin, Feeding: in.Feeding, Cord: in.Cord, Signs: signs, GivenNow: given,
		Counselled: in.Counselled, Referred: in.Referred, Note: note, CreatedBy: a.UserID})
	if err != nil {
		return domain.Neonatal{}, nil, err
	}
	if err := s.record(ctx, a.FacilityID, a.UserID, a.Role, "neonatal_visit.create", v.ID, p.PatientID, map[string]any{"pregnancy_id": p.ID, "window": window}); err != nil {
		return domain.Neonatal{}, nil, err
	}
	return v, domain.NeonatalAlerts(v), nil
}

// BirthCareInput is PUT /pregnancies/{id}/birth-care.
type BirthCareInput struct {
	Date                       string
	Done                       map[string]bool
	Hepb0BatchNo               string
	BirthWeightG               *int
	BirthLengthCm, BirthHeadCm *float64
	Screenings                 map[string]string
	Note                       string
}

// SaveBirthCare records (or corrects) the care at birth of a baby born alive.
func (s *Service) SaveBirthCare(ctx context.Context, a authctx.Principal, pregnancyID string, in BirthCareInput) (domain.BirthCare, error) {
	p, err := s.pregnancy(ctx, a, pregnancyID)
	if err != nil {
		return domain.BirthCare{}, err
	}
	if !p.IsLiveBirth() {
		return domain.BirthCare{}, domain.ErrNotLiveBirth
	}
	f := map[string]string{}
	switch {
	case !domain.ValidDate(in.Date):
		f["date"] = "format YYYY-MM-DD"
	case in.Date < p.Outcome.Date:
		f["date"] = "is before the birth"
	case in.Date > s.Today():
		f["date"] = "cannot be in the future"
	}
	done := map[string]bool{}
	for _, k := range domain.BirthCareKeys {
		done[k] = in.Done[k]
	}
	for k := range in.Done {
		if !slices.Contains(domain.BirthCareKeys, k) {
			f["done"] = "unknown care: " + k
		}
	}
	scr := map[string]string{}
	for k, v := range in.Screenings {
		if !slices.Contains(domain.ScreeningKeys, k) || (v != "done" && v != "pending") {
			f["screenings"] = "keys thyroid and heart, values done or pending"
			continue
		}
		scr[k] = v
	}
	batch := text(f, "hepb0_batch_no", in.Hepb0BatchNo, 60, false)
	rangeI(f, "birth_weight_g", in.BirthWeightG, 300, 6500)
	rangeF(f, "birth_length_cm", in.BirthLengthCm, 30, 70)
	rangeF(f, "birth_head_cm", in.BirthHeadCm, 25, 45)
	note := text(f, "note", in.Note, domain.MaxNoteRunes, false)
	if len(f) > 0 {
		return domain.BirthCare{}, &domain.ValidationError{Fields: f}
	}
	b, err := s.store.SaveBirthCare(ctx, domain.BirthCare{PregnancyID: p.ID, FacilityID: a.FacilityID, PatientID: p.PatientID, Date: in.Date, Done: done, Hepb0BatchNo: batch,
		BirthWeightG: in.BirthWeightG, BirthLengthCm: in.BirthLengthCm, BirthHeadCm: in.BirthHeadCm, Screenings: scr, Note: note, SavedBy: a.UserID})
	if err != nil {
		return domain.BirthCare{}, err
	}
	if err := s.record(ctx, a.FacilityID, a.UserID, a.Role, "birth_care.save", p.ID, p.PatientID, nil); err != nil {
		return domain.BirthCare{}, err
	}
	return b, nil
}

// DueItem is a mother or baby who needs a visit.
type DueItem struct {
	Pregnancy       domain.Pregnancy
	Day             int
	KFDue, KFMissed []string
	KNDue, KNMissed []string
}

// Due lists the facility's mothers and babies with a KF or KN visit due or missed, most missed first (the web's postnatalDue
// and neonatalDue). Antenatal follow-up is not part of it yet.
func (s *Service) Due(ctx context.Context, a authctx.Principal) ([]DueItem, error) {
	if err := staff(a); err != nil {
		return nil, err
	}
	today := s.Today()
	list, err := s.store.Delivered(ctx, a.FacilityID, domain.AddDays(today, -(domain.PostnatalDays+14)))
	if err != nil {
		return nil, err
	}
	out := []DueItem{}
	for _, p := range list {
		if p.Outcome == nil {
			continue
		}
		day := domain.DaysBetween(p.Outcome.Date, today)
		pn, err := s.store.ListPostnatal(ctx, a.FacilityID, p.ID)
		if err != nil {
			return nil, err
		}
		it := DueItem{Pregnancy: p, Day: day}
		for _, w := range domain.KFWindows {
			doneIn := slices.ContainsFunc(pn, func(v domain.Postnatal) bool { return v.Window == w.Code })
			switch domain.WindowState(w, doneIn, day) {
			case domain.StateDue:
				it.KFDue = append(it.KFDue, w.Code)
			case domain.StateMissed:
				it.KFMissed = append(it.KFMissed, w.Code)
			}
		}
		if p.IsLiveBirth() {
			kn, err := s.store.ListNeonatal(ctx, a.FacilityID, p.ID)
			if err != nil {
				return nil, err
			}
			for _, w := range domain.KNWindows {
				doneIn := slices.ContainsFunc(kn, func(v domain.Neonatal) bool { return v.Window == w.Code })
				switch domain.WindowState(w, doneIn, day) {
				case domain.StateDue:
					it.KNDue = append(it.KNDue, w.Code)
				case domain.StateMissed:
					it.KNMissed = append(it.KNMissed, w.Code)
				}
			}
		}
		if len(it.KFDue)+len(it.KFMissed)+len(it.KNDue)+len(it.KNMissed) > 0 {
			out = append(out, it)
		}
	}
	slices.SortStableFunc(out, func(x, y DueItem) int {
		return (len(y.KFMissed) + len(y.KNMissed)) - (len(x.KFMissed) + len(x.KNMissed))
	})
	if err := s.record(ctx, a.FacilityID, a.UserID, a.Role, "pregnancy.read", "", "", map[string]any{"scope": "due"}); err != nil {
		return nil, err
	}
	return out, nil
}
