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
	surgeryBookRoles   = []string{domain.RoleDoctor, domain.RoleAdmin}
	surgeryReadRoles   = []string{domain.RoleDoctor, domain.RoleNurse, domain.RoleAdmin, domain.RoleStaff}
	surgeryTickRoles   = []string{domain.RoleNurse, domain.RoleDoctor}
	surgeryCancelRoles = []string{domain.RoleDoctor, domain.RoleAdmin}
	surgeryTeamRoles   = []string{domain.RoleNurse, domain.RoleDoctor, domain.RoleAdmin}
)

// SurgeryList is GET /inpatient/surgeries.
type SurgeryList struct {
	Data []domain.Surgery
	Next string
	Case *domain.Surgery
}

func (s *Service) surgeryGate(ctx context.Context, a authctx.Principal, roles []string) error {
	if s.adm == nil {
		return errors.New("surgery is not configured")
	}
	return s.gate(ctx, a, roles)
}

func (s *Service) recSurgery(ctx context.Context, a authctx.Principal, action string, c domain.Surgery, meta map[string]any) error {
	e := audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: action, Resource: "surgery", ResourceID: c.ID, Metadata: meta}
	if c.AdmissionID != "" {
		// A registered patient of the stay is named in the audit row.
		if adm, err := s.adm.Get(ctx, a.FacilityID, c.AdmissionID); err == nil {
			e.PatientID = adm.PatientID
		}
	}
	if err := s.audit.Record(ctx, e); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func (s *Service) doctorMember(ctx context.Context, a authctx.Principal, id string) (domain.StaffMember, bool, error) {
	m, ok, err := s.staff.Member(ctx, a.FacilityID, id)
	if err != nil {
		return domain.StaffMember{}, false, fmt.Errorf("staff: %w", err)
	}
	return m, ok && m.Role == domain.RoleDoctor, nil
}

// BookSurgery is POST /inpatient/surgeries.
func (s *Service) BookSurgery(ctx context.Context, a authctx.Principal, in domain.SurgeryInput) (domain.Surgery, error) {
	if err := s.surgeryGate(ctx, a, surgeryBookRoles); err != nil {
		return domain.Surgery{}, err
	}
	in.Operation, in.PatientName, in.Age = strings.TrimSpace(in.Operation), strings.TrimSpace(in.PatientName), strings.TrimSpace(in.Age)
	f := in.Validate()
	if len(f) > 0 {
		return domain.Surgery{}, &domain.ValidationError{Fields: f}
	}
	if domain.NeedsAnaesthetist(in.Anaesthesia) && in.AnaesthetistID == "" {
		return domain.Surgery{}, domain.ErrAnaesthetistReq
	}
	n := domain.NewSurgery{PatientName: in.PatientName, Age: in.Age, Operation: in.Operation, Anaesthesia: in.Anaesthesia, ASA: in.ASA, Room: in.Room, Start: in.Start, Minutes: in.Minutes, CreatedBy: a.UserID}
	var patientID string
	if in.AdmissionID != "" {
		if !validID(in.AdmissionID) {
			return domain.Surgery{}, domain.ErrAdmissionNotFound
		}
		adm, err := s.adm.Get(ctx, a.FacilityID, in.AdmissionID)
		if err != nil {
			return domain.Surgery{}, err
		}
		if adm.Status != domain.Admitted {
			return domain.Surgery{}, domain.ErrNotAdmitted
		}
		n.AdmissionID, n.PatientName, n.Age, patientID = adm.ID, adm.Name, adm.Age, adm.PatientID
	}
	sm, ok, err := s.doctorMember(ctx, a, in.SurgeonID)
	if err != nil {
		return domain.Surgery{}, err
	}
	if !ok {
		return domain.Surgery{}, &domain.ValidationError{Fields: map[string]string{"surgeon_user_id": "harus dokter di fasilitas ini"}}
	}
	n.SurgeonID, n.Surgeon = sm.ID, sm.Name
	if in.AnaesthetistID != "" {
		am, ok, err := s.doctorMember(ctx, a, in.AnaesthetistID)
		if err != nil {
			return domain.Surgery{}, err
		}
		if !ok {
			return domain.Surgery{}, &domain.ValidationError{Fields: map[string]string{"anaesthetist_user_id": "harus dokter di fasilitas ini"}}
		}
		n.AnaesthetistID, n.Anaesthetist = am.ID, am.Name
	}
	set, err := s.store.Settings(ctx, a.FacilityID)
	if err != nil {
		return domain.Surgery{}, err
	}
	if code, msg := domain.Refusal(in.Anaesthesia, in.ASA, set.MajorSurgery); code != "" {
		n.RefusedCode, n.Note = code, msg
	}
	c, err := s.adm.BookSurgery(ctx, a.FacilityID, n)
	if err != nil {
		return domain.Surgery{}, err
	}
	meta := map[string]any{"room": c.Room, "status": c.Status}
	if c.RefusedCode != "" {
		meta["refused"] = c.RefusedCode
	}
	e := audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: "inpatient.surgery_book", Resource: "surgery", ResourceID: c.ID, PatientID: patientID, Metadata: meta}
	if err := s.audit.Record(ctx, e); err != nil {
		return domain.Surgery{}, fmt.Errorf("audit surgery book: %w", err)
	}
	return c, nil
}

// Surgeries is GET /inpatient/surgeries.
func (s *Service) Surgeries(ctx context.Context, a authctx.Principal, f domain.SurgeryFilter) (SurgeryList, error) {
	if err := s.surgeryGate(ctx, a, surgeryReadRoles); err != nil {
		return SurgeryList{}, err
	}
	if f.Limit <= 0 {
		f.Limit = defaultLimit
	}
	if f.Limit > maxListLimit {
		f.Limit = maxListLimit
	}
	if f.AdmissionID != "" && !validID(f.AdmissionID) {
		return SurgeryList{Data: []domain.Surgery{}}, nil
	}
	list, next, err := s.adm.ListSurgeries(ctx, a.FacilityID, f, s.loc)
	if err != nil {
		return SurgeryList{}, err
	}
	nc, err := s.adm.NextSurgery(ctx, a.FacilityID, s.now())
	if err != nil {
		return SurgeryList{}, err
	}
	e := audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: "inpatient.surgery_list", Resource: "surgery", Metadata: map[string]any{"count": len(list)}}
	if err := s.audit.Record(ctx, e); err != nil {
		return SurgeryList{}, fmt.Errorf("audit surgery list: %w", err)
	}
	return SurgeryList{Data: list, Next: next, Case: nc}, nil
}

// surgeryFor reads a case of the facility after the role check.
func (s *Service) surgeryFor(ctx context.Context, a authctx.Principal, roles []string, id string) (domain.Surgery, error) {
	if err := s.surgeryGate(ctx, a, roles); err != nil {
		return domain.Surgery{}, err
	}
	if !validID(id) {
		return domain.Surgery{}, domain.ErrSurgeryNotFound
	}
	return s.adm.Surgery(ctx, a.FacilityID, id)
}

// TickChecklist is PUT /inpatient/surgeries/{id}/checklist/{item}.
func (s *Service) TickChecklist(ctx context.Context, a authctx.Principal, id, item string, on bool, note string) (domain.Surgery, error) {
	if !domain.ValidChecklistItem(item) {
		return domain.Surgery{}, &domain.ValidationError{Fields: map[string]string{"item": "tidak dikenal"}}
	}
	note = strings.TrimSpace(note)
	if len(note) > 200 {
		return domain.Surgery{}, &domain.ValidationError{Fields: map[string]string{"note": "terlalu panjang"}}
	}
	if _, err := s.surgeryFor(ctx, a, surgeryTickRoles, id); err != nil {
		return domain.Surgery{}, err
	}
	by, err := s.actorName(ctx, a)
	if err != nil {
		return domain.Surgery{}, err
	}
	c, err := s.adm.TickCheck(ctx, a.FacilityID, id, item, on, by, note, s.now())
	if err != nil {
		return domain.Surgery{}, err
	}
	return c, s.recSurgery(ctx, a, "inpatient.surgery_checklist", c, map[string]any{"item": item, "on": on})
}

// StartSurgery is POST /inpatient/surgeries/{id}/start.
func (s *Service) StartSurgery(ctx context.Context, a authctx.Principal, id string) (domain.Surgery, error) {
	if _, err := s.surgeryFor(ctx, a, doctorOnly, id); err != nil {
		return domain.Surgery{}, err
	}
	c, err := s.adm.StartSurgery(ctx, a.FacilityID, id, s.now())
	if err != nil {
		return domain.Surgery{}, err
	}
	return c, s.recSurgery(ctx, a, "inpatient.surgery_start", c, nil)
}

// FinishSurgery is POST /inpatient/surgeries/{id}/finish.
func (s *Service) FinishSurgery(ctx context.Context, a authctx.Principal, id string) (domain.Surgery, error) {
	if _, err := s.surgeryFor(ctx, a, doctorOnly, id); err != nil {
		return domain.Surgery{}, err
	}
	c, err := s.adm.FinishSurgery(ctx, a.FacilityID, id, s.now())
	if err != nil {
		return domain.Surgery{}, err
	}
	return c, s.recSurgery(ctx, a, "inpatient.surgery_finish", c, nil)
}

// CancelSurgery is POST /inpatient/surgeries/{id}/cancel.
func (s *Service) CancelSurgery(ctx context.Context, a authctx.Principal, id, reason string) (domain.Surgery, error) {
	if _, err := s.surgeryFor(ctx, a, surgeryCancelRoles, id); err != nil {
		return domain.Surgery{}, err
	}
	reason = strings.TrimSpace(reason)
	if n := len([]rune(reason)); n < minTextLength || n > 300 {
		return domain.Surgery{}, &domain.ValidationError{Fields: map[string]string{"reason": "3-300 karakter"}}
	}
	c, err := s.adm.CancelSurgery(ctx, a.FacilityID, id, reason)
	if err != nil {
		return domain.Surgery{}, err
	}
	return c, s.recSurgery(ctx, a, "inpatient.surgery_cancel", c, nil)
}

// SetSurgeryTeam is PUT /inpatient/surgeries/{id}/team.
func (s *Service) SetSurgeryTeam(ctx context.Context, a authctx.Principal, id string, scrub, circulating string) (domain.Surgery, error) {
	if _, err := s.surgeryFor(ctx, a, surgeryTeamRoles, id); err != nil {
		return domain.Surgery{}, err
	}
	scrub, circulating = strings.TrimSpace(scrub), strings.TrimSpace(circulating)
	f := map[string]string{}
	if len(scrub) > 80 {
		f["scrub"] = "maks 80 karakter"
	}
	if len(circulating) > 80 {
		f["circulating"] = "maks 80 karakter"
	}
	if len(f) > 0 {
		return domain.Surgery{}, &domain.ValidationError{Fields: f}
	}
	c, err := s.adm.SetTeam(ctx, a.FacilityID, id, scrub, circulating)
	if err != nil {
		return domain.Surgery{}, err
	}
	return c, s.recSurgery(ctx, a, "inpatient.surgery_team", c, nil)
}
