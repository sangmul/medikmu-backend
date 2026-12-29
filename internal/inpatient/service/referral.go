package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var (
	refReadRoles    = []string{domain.RoleAdmin, domain.RoleDoctor, domain.RoleNurse, domain.RoleStaff}
	refCreateIn     = []string{domain.RoleDoctor, domain.RoleNurse, domain.RoleAdmin, domain.RoleStaff}
	refFlowRoles    = []string{domain.RoleNurse, domain.RoleDoctor, domain.RoleAdmin}
	refAnswerRoles  = []string{domain.RoleDoctor, domain.RoleAdmin}
	refAcceptedByMn = 3
)

func (s *Service) refGate(ctx context.Context, a authctx.Principal, roles []string) error {
	if s.adm == nil {
		return errors.New("referrals are not configured")
	}
	return s.gate(ctx, a, roles)
}

// recRef writes the audit row of a referral change; a referral of a stay names the registered patient.
func (s *Service) recRef(ctx context.Context, a authctx.Principal, action string, r domain.Referral, meta map[string]any) error {
	e := audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: action, Resource: "referral", ResourceID: r.ID, Metadata: meta}
	if r.AdmissionID != "" {
		if adm, err := s.adm.Get(ctx, a.FacilityID, r.AdmissionID); err == nil {
			e.PatientID = adm.PatientID
		}
	}
	if err := s.audit.Record(ctx, e); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func (s *Service) refFor(ctx context.Context, a authctx.Principal, roles []string, id string) (domain.Referral, error) {
	if err := s.refGate(ctx, a, roles); err != nil {
		return domain.Referral{}, err
	}
	if !validID(id) {
		return domain.Referral{}, domain.ErrReferralNotFound
	}
	return s.adm.Referral(ctx, a.FacilityID, id)
}

// OutgoingInput is POST /referrals/outgoing.
type OutgoingInput struct {
	AdmissionID, PatientName, Age, Sex, Reason, Facility string
	Urgent                                               bool
	Letter                                               domain.Letter
}

// CreateOutgoing is POST /referrals/outgoing.
func (s *Service) CreateOutgoing(ctx context.Context, a authctx.Principal, in OutgoingInput) (domain.Referral, error) {
	if err := s.refGate(ctx, a, doctorOnly); err != nil {
		return domain.Referral{}, err
	}
	in.PatientName, in.Age, in.Reason, in.Facility = strings.TrimSpace(in.PatientName), strings.TrimSpace(in.Age), strings.TrimSpace(in.Reason), strings.TrimSpace(in.Facility)
	l := in.Letter
	l.Diagnosis, l.Done, l.Medicines, l.Allergy = strings.TrimSpace(l.Diagnosis), strings.TrimSpace(l.Done), strings.TrimSpace(l.Medicines), strings.TrimSpace(l.Allergy)
	f := map[string]string{}
	if in.Facility == "" || len(in.Facility) > 120 {
		f["facility"] = "wajib diisi, maksimal 120 karakter"
	}
	if len([]rune(in.Reason)) < minTextLength || len(in.Reason) > 1000 {
		f["reason"] = "3-1000 karakter"
	}
	if len([]rune(l.Diagnosis)) < minTextLength {
		f["letter.diagnosis"] = "minimal 3 karakter"
	}
	for k, v := range map[string]string{"letter.done": l.Done, "letter.medicines": l.Medicines, "letter.allergy": l.Allergy} {
		if len(v) > 2000 {
			f[k] = "terlalu panjang"
		}
	}
	if in.AdmissionID == "" {
		if in.PatientName == "" {
			f["patient_name"] = "wajib diisi"
		}
		if in.Sex != "" && in.Sex != "M" && in.Sex != "F" {
			f["sex"] = "harus F atau M"
		}
	}
	if len(f) > 0 {
		return domain.Referral{}, &domain.ValidationError{Fields: f}
	}
	by, err := s.actorName(ctx, a)
	if err != nil {
		return domain.Referral{}, err
	}
	n := domain.NewReferral{Direction: domain.RefOut, PatientName: in.PatientName, Age: in.Age, Sex: in.Sex, Reason: in.Reason, Facility: in.Facility, Urgent: in.Urgent,
		CreatedBy: a.UserID, Now: s.now()}
	l.SignedBy = by
	n.Letter = &l
	if in.AdmissionID != "" {
		adm, err := s.load(ctx, a, in.AdmissionID)
		if err != nil {
			return domain.Referral{}, err
		}
		if adm.Status != domain.Admitted {
			return domain.Referral{}, domain.ErrNotAdmitted
		}
		n.AdmissionID, n.PatientName, n.Age, n.Sex = adm.ID, adm.Name, adm.Age, adm.Sex
	}
	r, err := s.adm.CreateReferral(ctx, a.FacilityID, n)
	if err != nil {
		return domain.Referral{}, err
	}
	return r, s.recRef(ctx, a, "referral.create", r, map[string]any{"urgent": r.Urgent})
}

// HospitalAccepts is POST /referrals/outgoing/{id}/hospital-accepts.
func (s *Service) HospitalAccepts(ctx context.Context, a authctx.Principal, id, acceptedBy string) (domain.Referral, error) {
	if _, err := s.refFor(ctx, a, refFlowRoles, id); err != nil {
		return domain.Referral{}, err
	}
	acceptedBy = strings.TrimSpace(acceptedBy)
	if n := len([]rune(acceptedBy)); n < refAcceptedByMn || n > 120 {
		return domain.Referral{}, &domain.ValidationError{Fields: map[string]string{"accepted_by": "3-120 karakter"}}
	}
	r, err := s.adm.HospitalAccepts(ctx, a.FacilityID, id, acceptedBy, s.now())
	if err != nil {
		return domain.Referral{}, err
	}
	return r, s.recRef(ctx, a, "referral.accepted", r, nil)
}

// Dispatch is POST /referrals/outgoing/{id}/ambulance.
func (s *Service) Dispatch(ctx context.Context, a authctx.Principal, id string, amb domain.Ambulance) (domain.Referral, error) {
	if _, err := s.refFor(ctx, a, refFlowRoles, id); err != nil {
		return domain.Referral{}, err
	}
	amb.Driver, amb.Plate, amb.Crew = strings.TrimSpace(amb.Driver), strings.TrimSpace(amb.Plate), strings.TrimSpace(amb.Crew)
	f := map[string]string{}
	if amb.Driver == "" || len(amb.Driver) > 80 {
		f["driver"] = "wajib diisi, maksimal 80 karakter"
	}
	if amb.Plate == "" || len(amb.Plate) > 20 {
		f["plate"] = "wajib diisi, maksimal 20 karakter"
	}
	if len(amb.Crew) > 120 {
		f["crew"] = "terlalu panjang"
	}
	if len(f) > 0 {
		return domain.Referral{}, &domain.ValidationError{Fields: f}
	}
	r, err := s.adm.Dispatch(ctx, a.FacilityID, id, amb, s.now())
	if err != nil {
		return domain.Referral{}, err
	}
	return r, s.recRef(ctx, a, "referral.ambulance", r, nil)
}

// Arrived is POST /referrals/outgoing/{id}/arrived.
func (s *Service) Arrived(ctx context.Context, a authctx.Principal, id string) (domain.ArrivedResult, error) {
	if _, err := s.refFor(ctx, a, refFlowRoles, id); err != nil {
		return domain.ArrivedResult{}, err
	}
	by, err := s.actorName(ctx, a)
	if err != nil {
		return domain.ArrivedResult{}, err
	}
	res, err := s.adm.ReferralArrived(ctx, a.FacilityID, id, by, s.now())
	if err != nil {
		return domain.ArrivedResult{}, err
	}
	meta := map[string]any{}
	if res.Admission != nil {
		meta["discharged"] = true
	}
	return res, s.recRef(ctx, a, "referral.arrived", res.Referral, meta)
}

// AddSummary is POST /referrals/outgoing/{id}/summary.
func (s *Service) AddSummary(ctx context.Context, a authctx.Principal, id, text string) (domain.Referral, error) {
	if _, err := s.refFor(ctx, a, doctorOnly, id); err != nil {
		return domain.Referral{}, err
	}
	text = strings.TrimSpace(text)
	if n := len([]rune(text)); n < 5 || n > 5000 {
		return domain.Referral{}, &domain.ValidationError{Fields: map[string]string{"text": "5-5000 karakter"}}
	}
	r, err := s.adm.AddReferralSummary(ctx, a.FacilityID, id, text, s.now())
	if err != nil {
		return domain.Referral{}, err
	}
	return r, s.recRef(ctx, a, "referral.summary", r, nil)
}

// ReadSummary is POST /referrals/{id}/summary/read.
func (s *Service) ReadSummary(ctx context.Context, a authctx.Principal, id string) (domain.Referral, error) {
	if _, err := s.refFor(ctx, a, doctorOnly, id); err != nil {
		return domain.Referral{}, err
	}
	r, err := s.adm.ReadReferralSummary(ctx, a.FacilityID, id)
	if err != nil {
		return domain.Referral{}, err
	}
	return r, s.recRef(ctx, a, "referral.summary_read", r, nil)
}

// CancelOutgoing is POST /referrals/outgoing/{id}/cancel.
func (s *Service) CancelOutgoing(ctx context.Context, a authctx.Principal, id string) (domain.Referral, error) {
	if _, err := s.refFor(ctx, a, refAnswerRoles, id); err != nil {
		return domain.Referral{}, err
	}
	r, err := s.adm.CancelReferral(ctx, a.FacilityID, id, s.now())
	if err != nil {
		return domain.Referral{}, err
	}
	return r, s.recRef(ctx, a, "referral.cancel", r, nil)
}

// IncomingInput is POST /referrals/incoming.
type IncomingInput struct {
	PatientName, Age, Sex, Reason, Facility string
	Urgent                                  bool
}

// CreateIncoming is POST /referrals/incoming.
func (s *Service) CreateIncoming(ctx context.Context, a authctx.Principal, in IncomingInput) (domain.Referral, error) {
	if err := s.refGate(ctx, a, refCreateIn); err != nil {
		return domain.Referral{}, err
	}
	in.PatientName, in.Age, in.Reason, in.Facility = strings.TrimSpace(in.PatientName), strings.TrimSpace(in.Age), strings.TrimSpace(in.Reason), strings.TrimSpace(in.Facility)
	f := map[string]string{}
	if in.PatientName == "" || len(in.PatientName) > 120 {
		f["patient_name"] = "wajib diisi, maksimal 120 karakter"
	}
	if in.Facility == "" || len(in.Facility) > 120 {
		f["facility"] = "wajib diisi, maksimal 120 karakter"
	}
	if len([]rune(in.Reason)) < minTextLength || len(in.Reason) > 1000 {
		f["reason"] = "3-1000 karakter"
	}
	if in.Sex != "M" && in.Sex != "F" {
		f["sex"] = "harus F atau M"
	}
	if in.Age == "" || len(in.Age) > 30 {
		f["age"] = "wajib diisi, maksimal 30 karakter"
	}
	if len(f) > 0 {
		return domain.Referral{}, &domain.ValidationError{Fields: f}
	}
	r, err := s.adm.CreateReferral(ctx, a.FacilityID, domain.NewReferral{Direction: domain.RefIn, PatientName: in.PatientName, Age: in.Age, Sex: in.Sex, Reason: in.Reason,
		Facility: in.Facility, Urgent: in.Urgent, CreatedBy: a.UserID, Now: s.now()})
	if err != nil {
		return domain.Referral{}, err
	}
	return r, s.recRef(ctx, a, "referral.receive", r, nil)
}

// SetChecks is PUT /referrals/incoming/{id}/checks.
func (s *Service) SetChecks(ctx context.Context, a authctx.Principal, id string, c domain.RefChecks) (domain.Referral, error) {
	if _, err := s.refFor(ctx, a, refFlowRoles, id); err != nil {
		return domain.Referral{}, err
	}
	r, err := s.adm.SetReferralChecks(ctx, a.FacilityID, id, c)
	if err != nil {
		return domain.Referral{}, err
	}
	return r, s.recRef(ctx, a, "referral.checks", r, nil)
}

// AcceptResult is the answer to accepting an incoming referral.
type AcceptResult struct {
	Referral  domain.Referral
	Admission AdmissionView
}

// AcceptIncoming is POST /referrals/incoming/{id}/accept.
func (s *Service) AcceptIncoming(ctx context.Context, a authctx.Principal, id, bedID, doctorID string) (AcceptResult, error) {
	if _, err := s.refFor(ctx, a, refAnswerRoles, id); err != nil {
		return AcceptResult{}, err
	}
	f := map[string]string{}
	if !validID(bedID) {
		f["bed_id"] = "bukan UUID"
	}
	doctorName := ""
	if !validID(doctorID) {
		f["doctor_user_id"] = "bukan UUID"
	} else {
		m, ok, err := s.staff.Member(ctx, a.FacilityID, doctorID)
		if err != nil {
			return AcceptResult{}, fmt.Errorf("doctor: %w", err)
		}
		if !ok || m.Role != domain.RoleDoctor {
			f["doctor_user_id"] = "harus dokter di fasilitas ini"
		}
		doctorName = m.Name
	}
	if len(f) > 0 {
		return AcceptResult{}, &domain.ValidationError{Fields: f}
	}
	set, err := s.admissionRules(ctx, a)
	if err != nil {
		return AcceptResult{}, err
	}
	by, err := s.actorName(ctx, a)
	if err != nil {
		return AcceptResult{}, err
	}
	now := s.now()
	r, adm, err := s.adm.AcceptReferral(ctx, a.FacilityID, id, domain.AdmitRecord{DoctorID: doctorID, DoctorName: doctorName, BedID: bedID, ByID: a.UserID, ByName: by,
		Year: now.In(s.loc).Year(), MaxActive: min(domain.MaxBeds, set.BedCount), Now: now})
	if err != nil {
		return AcceptResult{}, err
	}
	if err := s.recAdm(ctx, a, "inpatient.admit", adm, map[string]any{"source": adm.Source, "bed_id": adm.BedID}); err != nil {
		return AcceptResult{}, err
	}
	return AcceptResult{Referral: r, Admission: s.admView(adm)}, s.recRef(ctx, a, "referral.accept", r, map[string]any{"admission_id": adm.ID})
}

// DeclineIncoming is POST /referrals/incoming/{id}/decline.
func (s *Service) DeclineIncoming(ctx context.Context, a authctx.Principal, id, reason string) (domain.Referral, error) {
	if _, err := s.refFor(ctx, a, refAnswerRoles, id); err != nil {
		return domain.Referral{}, err
	}
	reason = strings.TrimSpace(reason)
	if n := len([]rune(reason)); n < minTextLength || n > 500 {
		return domain.Referral{}, &domain.ValidationError{Fields: map[string]string{"reason": "3-500 karakter, agar klinik lain dapat mencari tempat lain"}}
	}
	r, err := s.adm.DeclineReferral(ctx, a.FacilityID, id, reason, s.now())
	if err != nil {
		return domain.Referral{}, err
	}
	return r, s.recRef(ctx, a, "referral.decline", r, nil)
}

// ReferralPage is GET /referrals.
type ReferralPage struct {
	Data []domain.Referral
	Next string
}

// Referrals is GET /referrals. Reading lists patient names, so it is audited.
func (s *Service) Referrals(ctx context.Context, a authctx.Principal, f domain.ReferralFilter) (ReferralPage, error) {
	if err := s.refGate(ctx, a, refReadRoles); err != nil {
		return ReferralPage{}, err
	}
	if f.Limit <= 0 {
		f.Limit = defaultLimit
	}
	if f.Limit > maxListLimit {
		f.Limit = maxListLimit
	}
	if f.AdmissionID != "" && !validID(f.AdmissionID) {
		return ReferralPage{Data: []domain.Referral{}}, nil
	}
	list, next, err := s.adm.ListReferrals(ctx, a.FacilityID, f)
	if err != nil {
		return ReferralPage{}, err
	}
	e := audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: "referral.list", Resource: "referral", Metadata: map[string]any{"count": len(list)}}
	if err := s.audit.Record(ctx, e); err != nil {
		return ReferralPage{}, fmt.Errorf("audit referral list: %w", err)
	}
	return ReferralPage{Data: list, Next: next}, nil
}
