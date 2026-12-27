package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// WithAdmissions enables the admission endpoints: the store, the staff directory and the patient records.
func WithAdmissions(st domain.AdmissionStore, staff domain.Staff, patients domain.Patients) Option {
	return func(s *Service) { s.adm, s.staff, s.patients = st, staff, patients }
}

var (
	admitRoles    = []string{domain.RoleAdmin, domain.RoleDoctor, domain.RoleNurse}
	listRoles     = []string{domain.RoleAdmin, domain.RoleDoctor, domain.RoleNurse, domain.RoleStaff, "finance"}
	chartRoles    = []string{domain.RoleAdmin, domain.RoleDoctor, domain.RoleNurse}
	patchRoles    = []string{domain.RoleDoctor, domain.RoleAdmin}
	bedsideRoles  = []string{domain.RoleNurse, domain.RoleDoctor}
	doctorOnly    = []string{domain.RoleDoctor}
	maxListLimit  = 100
	defaultLimit  = 50
	minTextLength = 3
)

// AdmissionView is an admission with the stay computations of the moment of the request.
type AdmissionView struct {
	domain.Admission
	StayDay   int
	OverStay  bool
	NearLimit bool
	// HideClinical is true for roles that must not see the diagnosis (staff, finance).
	HideClinical bool
}

// ChartView is GET /inpatient/admissions/{id}.
type ChartView struct {
	AdmissionView
	domain.Chart
	Criteria []domain.Criterion
}

func (s *Service) admView(a domain.Admission) AdmissionView {
	v := AdmissionView{Admission: a}
	end := s.now()
	if a.DischargedAt != nil {
		end = *a.DischargedAt
	}
	v.StayDay = domain.StayDay(a.AdmittedAt, end, s.loc)
	if a.Status == domain.Admitted {
		v.OverStay, v.NearLimit = domain.OverStay(v.StayDay), domain.NearLimit(v.StayDay)
	}
	return v
}

func (s *Service) admGate(ctx context.Context, a authctx.Principal, roles []string) error {
	if s.adm == nil {
		return errors.New("admissions are not configured")
	}
	return s.gate(ctx, a, roles)
}

// recPatient writes an audit row that names the patient (when the stay has a registered one).
func (s *Service) recAdm(ctx context.Context, a authctx.Principal, action string, adm domain.Admission, meta map[string]any) error {
	e := audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: action, Resource: "admission", ResourceID: adm.ID, PatientID: adm.PatientID, Metadata: meta}
	if err := s.audit.Record(ctx, e); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func (s *Service) actorName(ctx context.Context, a authctx.Principal) (string, error) {
	m, ok, err := s.staff.Member(ctx, a.FacilityID, a.UserID)
	if err != nil {
		return "", fmt.Errorf("actor: %w", err)
	}
	if !ok || m.Name == "" {
		return "", domain.ErrForbidden
	}
	return m.Name, nil
}

func validID(id string) bool { return uuidRe.MatchString(id) }

// admissionRules checks what every admission needs before it is looked at: inpatient care enabled, beds configured and a doctor on duty.
func (s *Service) admissionRules(ctx context.Context, a authctx.Principal) (domain.Settings, error) {
	set, err := s.store.Settings(ctx, a.FacilityID)
	if err != nil {
		return set, err
	}
	switch {
	case !set.Enabled:
		return set, domain.ErrNotEnabled
	case set.BedCount <= 0:
		return set, domain.ErrNoBeds
	}
	if !set.OnDutyConfirmed {
		// The roster supplements the manual confirmation: a doctor on duty by the roster is enough.
		onDuty := false
		if s.duty != nil {
			if onDuty, err = s.duty.OnDuty(ctx, a.FacilityID, s.now()); err != nil {
				return set, fmt.Errorf("duty roster: %w", err)
			}
		}
		if !onDuty {
			return set, domain.ErrNoDutyDoctor
		}
	}
	return set, nil
}

// Admit is POST /inpatient/admissions.
func (s *Service) Admit(ctx context.Context, a authctx.Principal, in domain.AdmitInput) (AdmissionView, error) {
	if err := s.admGate(ctx, a, admitRoles); err != nil {
		return AdmissionView{}, err
	}
	set, err := s.admissionRules(ctx, a)
	if err != nil {
		return AdmissionView{}, err
	}
	in.Diagnosis = strings.TrimSpace(in.Diagnosis)
	in.Name, in.Age = strings.TrimSpace(in.Name), strings.TrimSpace(in.Age)
	f := map[string]string{}
	if !domain.ValidSource(in.Source) {
		f["source"] = "tidak dikenal"
	}
	if len([]rune(in.Diagnosis)) < minTextLength {
		f["diagnosis"] = "minimal 3 karakter"
	}
	if in.PatientID != "" {
		if !validID(in.PatientID) {
			f["patient_id"] = "bukan UUID"
		}
	} else {
		if in.Name == "" {
			f["name"] = "wajib diisi untuk pasien yang belum terdaftar"
		}
		if in.Age == "" {
			f["age"] = "wajib diisi untuk pasien yang belum terdaftar"
		}
		if in.Sex != "F" && in.Sex != "M" {
			f["sex"] = "harus F atau M"
		}
	}
	if in.SourceRef != "" && !validID(in.SourceRef) {
		f["source_ref"] = "bukan UUID"
	}
	if !validID(in.BedID) {
		f["bed_id"] = "bukan UUID"
	}
	doctorName := ""
	if !validID(in.DoctorID) {
		f["doctor_user_id"] = "bukan UUID"
	} else {
		m, ok, err := s.staff.Member(ctx, a.FacilityID, in.DoctorID)
		if err != nil {
			return AdmissionView{}, fmt.Errorf("doctor: %w", err)
		}
		if !ok || m.Role != domain.RoleDoctor {
			f["doctor_user_id"] = "harus dokter di fasilitas ini"
		}
		doctorName = m.Name
	}
	if len(f) > 0 {
		return AdmissionView{}, &domain.ValidationError{Fields: f}
	}
	snap := domain.Snapshot{Name: in.Name, Age: in.Age, Sex: in.Sex}
	if in.PatientID != "" {
		if snap, err = s.patients.Snapshot(ctx, a.FacilityID, a.UserID, a.Role, in.PatientID); err != nil {
			return AdmissionView{}, err
		}
	}
	by, err := s.actorName(ctx, a)
	if err != nil {
		return AdmissionView{}, err
	}
	now := s.now()
	adm, err := s.adm.Admit(ctx, a.FacilityID, domain.AdmitRecord{
		Snapshot: snap, Source: in.Source, SourceRef: in.SourceRef, Diagnosis: in.Diagnosis, DoctorID: in.DoctorID, DoctorName: doctorName,
		BedID: in.BedID, BPJS: snap.BPJS, ByID: a.UserID, ByName: by, Year: now.In(s.loc).Year(), MaxActive: min(domain.MaxBeds, set.BedCount), Now: now,
	})
	if err != nil {
		return AdmissionView{}, err
	}
	adm.Allergies = snap.Allergies
	if err := s.recAdm(ctx, a, "inpatient.admit", adm, map[string]any{"source": adm.Source, "bed_id": adm.BedID}); err != nil {
		return AdmissionView{}, err
	}
	return s.admView(adm), nil
}

// Admissions is the page of GET /inpatient/admissions.
type Admissions struct {
	Items []AdmissionView
	Next  string
}

// List is GET /inpatient/admissions. Staff and finance do not see the diagnosis.
func (s *Service) List(ctx context.Context, a authctx.Principal, f domain.ListFilter) (Admissions, error) {
	if err := s.admGate(ctx, a, listRoles); err != nil {
		return Admissions{}, err
	}
	if f.Status == "" {
		f.Status = domain.Admitted
	}
	fields := map[string]string{}
	if f.Status != domain.Admitted && f.Status != domain.Discharged {
		fields["status"] = "harus admitted atau discharged"
	}
	if f.PatientID != "" && !validID(f.PatientID) {
		fields["patient_id"] = "bukan UUID"
	}
	if f.Ward != "" && f.Ward != "A" && f.Ward != "B" && f.Ward != "C" {
		fields["ward"] = "harus A, B atau C"
	}
	if f.Limit < 0 {
		fields["limit"] = "tidak boleh negatif"
	}
	if len(fields) > 0 {
		return Admissions{}, &domain.ValidationError{Fields: fields}
	}
	if f.Limit == 0 {
		f.Limit = defaultLimit
	}
	f.Limit = min(f.Limit, maxListLimit)
	rows, next, err := s.adm.List(ctx, a.FacilityID, f)
	if err != nil {
		return Admissions{}, err
	}
	if err := s.rec(ctx, a, "inpatient.admissions_list", "admission", "", map[string]any{"count": len(rows)}); err != nil {
		return Admissions{}, err
	}
	hide := a.Role == domain.RoleStaff || a.Role == "finance"
	out := Admissions{Next: next, Items: make([]AdmissionView, len(rows))}
	for i, r := range rows {
		v := s.admView(r)
		v.HideClinical = hide
		out.Items[i] = v
	}
	return out, nil
}

// load reads an admission of the facility.
func (s *Service) load(ctx context.Context, a authctx.Principal, id string) (domain.Admission, error) {
	if !validID(id) {
		return domain.Admission{}, domain.ErrAdmissionNotFound
	}
	return s.adm.Get(ctx, a.FacilityID, id)
}

// withAllergies reads the allergies from the patient record (registered patients only).
func (s *Service) withAllergies(ctx context.Context, a authctx.Principal, adm domain.Admission) domain.Admission {
	if adm.PatientID == "" || s.patients == nil {
		return adm
	}
	if snap, err := s.patients.Snapshot(ctx, a.FacilityID, a.UserID, a.Role, adm.PatientID); err == nil {
		adm.Allergies = snap.Allergies
	}
	return adm
}

// Get is GET /inpatient/admissions/{id}: the admission and its whole chart.
func (s *Service) Get(ctx context.Context, a authctx.Principal, id string) (ChartView, error) {
	if err := s.admGate(ctx, a, chartRoles); err != nil {
		return ChartView{}, err
	}
	adm, err := s.load(ctx, a, id)
	if err != nil {
		return ChartView{}, err
	}
	chart, err := s.adm.Chart(ctx, a.FacilityID, id)
	if err != nil {
		return ChartView{}, err
	}
	if err := s.recAdm(ctx, a, "inpatient.chart.read", adm, nil); err != nil {
		return ChartView{}, err
	}
	adm = s.withAllergies(ctx, a, adm)
	return ChartView{AdmissionView: s.admView(adm), Chart: chart, Criteria: domain.Criteria(chart.Vitals, adm.EatingWalking, s.now(), s.loc)}, nil
}

// VitalsPage is GET /inpatient/admissions/{id}/vitals.
type VitalsPage struct {
	Items []domain.Vital
	Next  string
}

// Vitals lists the readings, oldest first.
func (s *Service) Vitals(ctx context.Context, a authctx.Principal, id string, limit int, cursor string) (VitalsPage, error) {
	if err := s.admGate(ctx, a, chartRoles); err != nil {
		return VitalsPage{}, err
	}
	adm, err := s.load(ctx, a, id)
	if err != nil {
		return VitalsPage{}, err
	}
	if limit <= 0 {
		limit = defaultLimit
	}
	limit = min(limit, maxListLimit)
	items, next, err := s.adm.Vitals(ctx, a.FacilityID, id, limit, cursor)
	if err != nil {
		return VitalsPage{}, err
	}
	if err := s.recAdm(ctx, a, "inpatient.chart.read", adm, map[string]any{"part": "vitals"}); err != nil {
		return VitalsPage{}, err
	}
	return VitalsPage{Items: items, Next: next}, nil
}

// Transfer is POST /inpatient/admissions/{id}/transfer.
func (s *Service) Transfer(ctx context.Context, a authctx.Principal, id, toBedID, reason string) (AdmissionView, error) {
	if err := s.admGate(ctx, a, admitRoles); err != nil {
		return AdmissionView{}, err
	}
	if !validID(id) {
		return AdmissionView{}, domain.ErrAdmissionNotFound
	}
	if !validID(toBedID) {
		return AdmissionView{}, domain.ErrBedNotFound
	}
	by, err := s.actorName(ctx, a)
	if err != nil {
		return AdmissionView{}, err
	}
	adm, err := s.adm.Transfer(ctx, a.FacilityID, id, toBedID, strings.TrimSpace(reason), a.UserID, by, s.now())
	if err != nil {
		return AdmissionView{}, err
	}
	if err := s.recAdm(ctx, a, "inpatient.transfer", adm, map[string]any{"to_bed_id": toBedID}); err != nil {
		return AdmissionView{}, err
	}
	return s.admView(s.withAllergies(ctx, a, adm)), nil
}

// UpdateInput is PATCH /inpatient/admissions/{id}; nil fields are unchanged.
type UpdateInput struct {
	DoctorID    *string
	Diagnosis   *string
	SEP         *string
	BPJSPackage *int64
	// SEPSet and PackageSet tell an explicit null from an absent field.
	SEPSet, PackageSet bool
}

// Update is PATCH /inpatient/admissions/{id}.
func (s *Service) Update(ctx context.Context, a authctx.Principal, id string, in UpdateInput) (AdmissionView, error) {
	if err := s.admGate(ctx, a, patchRoles); err != nil {
		return AdmissionView{}, err
	}
	if !validID(id) {
		return AdmissionView{}, domain.ErrAdmissionNotFound
	}
	f := map[string]string{}
	p := domain.Patch{}
	if in.DoctorID != nil {
		m, ok, err := s.staff.Member(ctx, a.FacilityID, *in.DoctorID)
		if err != nil {
			return AdmissionView{}, fmt.Errorf("doctor: %w", err)
		}
		if !validID(*in.DoctorID) || !ok || m.Role != domain.RoleDoctor {
			f["doctor_user_id"] = "harus dokter di fasilitas ini"
		}
		p.DoctorID, p.DoctorName = in.DoctorID, m.Name
	}
	if in.Diagnosis != nil {
		d := strings.TrimSpace(*in.Diagnosis)
		if len([]rune(d)) < minTextLength {
			f["diagnosis"] = "minimal 3 karakter"
		}
		p.Diagnosis = &d
	}
	if in.PackageSet {
		if in.BPJSPackage != nil && *in.BPJSPackage < 0 {
			f["bpjs_package"] = "tidak boleh negatif"
		}
		p.BPJSPackage, p.PackageSet = in.BPJSPackage, true
	}
	if in.SEPSet {
		sep := ""
		if in.SEP != nil {
			sep = strings.TrimSpace(*in.SEP)
		}
		if len(sep) > 40 {
			f["sep"] = "terlalu panjang"
		}
		p.SEP, p.SEPSet = &sep, true
	}
	if len(f) > 0 {
		return AdmissionView{}, &domain.ValidationError{Fields: f}
	}
	if p.DoctorID == nil && p.Diagnosis == nil && !p.SEPSet && !p.PackageSet {
		return AdmissionView{}, &domain.ValidationError{Fields: map[string]string{"body": "tidak ada yang diubah"}}
	}
	adm, err := s.adm.Update(ctx, a.FacilityID, id, p)
	if err != nil {
		return AdmissionView{}, err
	}
	if err := s.recAdm(ctx, a, "inpatient.update", adm, nil); err != nil {
		return AdmissionView{}, err
	}
	return s.admView(s.withAllergies(ctx, a, adm)), nil
}

// bedside runs a chart write: role check, the actor's name, the audit row.
func (s *Service) bedside(ctx context.Context, a authctx.Principal, roles []string, id string) (domain.Admission, string, error) {
	if err := s.admGate(ctx, a, roles); err != nil {
		return domain.Admission{}, "", err
	}
	adm, err := s.load(ctx, a, id)
	if err != nil {
		return domain.Admission{}, "", err
	}
	by, err := s.actorName(ctx, a)
	return adm, by, err
}

// AddVitals is POST /inpatient/admissions/{id}/vitals.
func (s *Service) AddVitals(ctx context.Context, a authctx.Principal, id string, in domain.VitalInput) (domain.Vital, error) {
	adm, by, err := s.bedside(ctx, a, bedsideRoles, id)
	if err != nil {
		return domain.Vital{}, err
	}
	if in.Empty() {
		return domain.Vital{}, domain.ErrNoReadings
	}
	if f := in.Validate(); len(f) > 0 {
		return domain.Vital{}, &domain.ValidationError{Fields: f}
	}
	in.Note = strings.TrimSpace(in.Note)
	v, err := s.adm.AddVitals(ctx, a.FacilityID, id, a.UserID, by, in, s.now())
	if err != nil {
		return domain.Vital{}, err
	}
	return v, s.recAdm(ctx, a, "inpatient.vitals", adm, map[string]any{"vital_id": v.ID})
}

// AddNote is POST /inpatient/admissions/{id}/notes.
func (s *Service) AddNote(ctx context.Context, a authctx.Principal, id, text string) (domain.Event, error) {
	adm, by, err := s.bedside(ctx, a, bedsideRoles, id)
	if err != nil {
		return domain.Event{}, err
	}
	text = strings.TrimSpace(text)
	if len([]rune(text)) < minTextLength {
		return domain.Event{}, &domain.ValidationError{Fields: map[string]string{"text": "minimal 3 karakter"}}
	}
	e, err := s.adm.AddNote(ctx, a.FacilityID, id, by, text, s.now())
	if err != nil {
		return domain.Event{}, err
	}
	return e, s.recAdm(ctx, a, "inpatient.note", adm, nil)
}

// AddOrder is POST /inpatient/admissions/{id}/orders (doctors only).
func (s *Service) AddOrder(ctx context.Context, a authctx.Principal, id, kind, label, detail string) (domain.Order, error) {
	adm, by, err := s.bedside(ctx, a, doctorOnly, id)
	if err != nil {
		return domain.Order{}, err
	}
	label, detail = strings.TrimSpace(label), strings.TrimSpace(detail)
	f := map[string]string{}
	if !domain.ValidOrderKind(kind) {
		f["kind"] = "tidak dikenal"
	}
	if len([]rune(label)) < minTextLength {
		f["label"] = "minimal 3 karakter"
	}
	if len(f) > 0 {
		return domain.Order{}, &domain.ValidationError{Fields: f}
	}
	o, err := s.adm.AddOrder(ctx, a.FacilityID, id, a.UserID, by, kind, label, detail, s.now())
	if err != nil {
		return domain.Order{}, err
	}
	return o, s.recAdm(ctx, a, "inpatient.order", adm, map[string]any{"order_id": o.ID, "kind": kind})
}

// CompleteOrder is POST .../orders/{order_id}/complete.
func (s *Service) CompleteOrder(ctx context.Context, a authctx.Principal, id, orderID, result string) (domain.Order, error) {
	adm, by, err := s.bedside(ctx, a, bedsideRoles, id)
	if err != nil {
		return domain.Order{}, err
	}
	if !validID(orderID) {
		return domain.Order{}, domain.ErrOrderNotFound
	}
	o, err := s.adm.CompleteOrder(ctx, a.FacilityID, id, orderID, by, strings.TrimSpace(result), s.now())
	if err != nil {
		return domain.Order{}, err
	}
	return o, s.recAdm(ctx, a, "inpatient.order_complete", adm, map[string]any{"order_id": orderID})
}

// StopOrder is POST .../orders/{order_id}/stop (doctors only).
func (s *Service) StopOrder(ctx context.Context, a authctx.Principal, id, orderID string) (domain.Order, error) {
	adm, by, err := s.bedside(ctx, a, doctorOnly, id)
	if err != nil {
		return domain.Order{}, err
	}
	if !validID(orderID) {
		return domain.Order{}, domain.ErrOrderNotFound
	}
	o, err := s.adm.StopOrder(ctx, a.FacilityID, id, orderID, by, s.now())
	if err != nil {
		return domain.Order{}, err
	}
	return o, s.recAdm(ctx, a, "inpatient.order_stop", adm, map[string]any{"order_id": orderID})
}

func (s *Service) today() string { return s.now().In(s.loc).Format("2006-01-02") }

// SaveRound is PUT /inpatient/admissions/{id}/rounds/today.
func (s *Service) SaveRound(ctx context.Context, a authctx.Principal, id string, in domain.RoundInput) (domain.Round, error) {
	adm, by, err := s.bedside(ctx, a, doctorOnly, id)
	if err != nil {
		return domain.Round{}, err
	}
	if f := in.Validate(); len(f) > 0 {
		return domain.Round{}, &domain.ValidationError{Fields: f}
	}
	r, err := s.adm.SaveRound(ctx, a.FacilityID, id, a.UserID, by, s.today(), domain.StayDay(adm.AdmittedAt, s.now(), s.loc), in, s.now())
	if err != nil {
		return domain.Round{}, err
	}
	return r, s.recAdm(ctx, a, "inpatient.round_save", adm, map[string]any{"round_id": r.ID})
}

// SignRound is POST /inpatient/admissions/{id}/rounds/today/sign.
func (s *Service) SignRound(ctx context.Context, a authctx.Principal, id string, in domain.RoundInput) (domain.Round, error) {
	adm, by, err := s.bedside(ctx, a, doctorOnly, id)
	if err != nil {
		return domain.Round{}, err
	}
	if f := in.Validate(); len(f) > 0 {
		return domain.Round{}, &domain.ValidationError{Fields: f}
	}
	if field := in.Incomplete(); field != "" {
		return domain.Round{}, &domain.RoundIncompleteError{Field: field}
	}
	r, err := s.adm.SignRound(ctx, a.FacilityID, id, a.UserID, by, s.today(), domain.StayDay(adm.AdmittedAt, s.now(), s.loc), in, s.now())
	if err != nil {
		return domain.Round{}, err
	}
	if err := s.recAdm(ctx, a, "inpatient.round_sign", adm, map[string]any{"round_id": r.ID}); err != nil {
		return domain.Round{}, err
	}
	s.chargeVisite(ctx, a, adm, r.Date)
	return r, nil
}

// AddAddendum is POST .../rounds/{round_id}/addenda.
func (s *Service) AddAddendum(ctx context.Context, a authctx.Principal, id, roundID, text string) (domain.Addendum, error) {
	adm, by, err := s.bedside(ctx, a, doctorOnly, id)
	if err != nil {
		return domain.Addendum{}, err
	}
	if !validID(roundID) {
		return domain.Addendum{}, domain.ErrRoundNotFound
	}
	text = strings.TrimSpace(text)
	if len([]rune(text)) < minTextLength {
		return domain.Addendum{}, &domain.ValidationError{Fields: map[string]string{"text": "minimal 3 karakter"}}
	}
	ad, err := s.adm.AddAddendum(ctx, a.FacilityID, id, roundID, by, text, s.now())
	if err != nil {
		return domain.Addendum{}, err
	}
	return ad, s.recAdm(ctx, a, "inpatient.round_addendum", adm, map[string]any{"round_id": roundID})
}

// EatingWalking is PUT /inpatient/admissions/{id}/eating-walking; it returns the recomputed criteria.
func (s *Service) EatingWalking(ctx context.Context, a authctx.Principal, id string, on bool) ([]domain.Criterion, error) {
	adm, by, err := s.bedside(ctx, a, bedsideRoles, id)
	if err != nil {
		return nil, err
	}
	if err := s.adm.SetEatingWalking(ctx, a.FacilityID, id, by, on, s.now()); err != nil {
		return nil, err
	}
	if err := s.recAdm(ctx, a, "inpatient.eating_walking", adm, map[string]any{"on": on}); err != nil {
		return nil, err
	}
	chart, err := s.adm.Chart(ctx, a.FacilityID, id)
	if err != nil {
		return nil, err
	}
	return domain.Criteria(chart.Vitals, on, s.now(), s.loc), nil
}

// Flow returns, for each local date of loc from the day of from up to the day before to, how many stays were admitted and
// discharged, oldest first, with zeros for quiet days. It takes no principal: it is the inpatient port of the dashboard, whose
// service has authorized the caller; it returns counts only.
func (s *Service) Flow(ctx context.Context, facilityID string, from, to time.Time, loc *time.Location) ([]domain.FlowDay, error) {
	rows, err := s.adm.Flow(ctx, facilityID, from, to, loc.String())
	if err != nil {
		return nil, err
	}
	by := make(map[string]domain.FlowDay, len(rows))
	for _, r := range rows {
		by[r.Date] = r
	}
	var out []domain.FlowDay
	for d := from.In(loc); d.Before(to); d = d.AddDate(0, 0, 1) {
		date := d.Format("2006-01-02")
		r := by[date]
		out = append(out, domain.FlowDay{Date: date, Admitted: r.Admitted, Discharged: r.Discharged})
	}
	return out, nil
}
