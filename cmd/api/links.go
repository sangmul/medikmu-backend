package main

import (
	"context"
	"errors"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	linksdomain "github.com/sangmul/medikmu-backend/internal/links/domain"
	linksservice "github.com/sangmul/medikmu-backend/internal/links/service"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	privacydomain "github.com/sangmul/medikmu-backend/internal/privacy/domain"
)

// linkPatients adapts the patients service to the links module's Patients port.
type linkPatients struct{ svc *patientsservice.Service }

var _ linksdomain.Patients = linkPatients{}

func (p linkPatients) Exists(ctx context.Context, facilityID, id string) (bool, error) {
	return p.svc.Exists(ctx, facilityID, id)
}

func (p linkPatients) Create(ctx context.Context, who linksdomain.PrincipalRef, in linksdomain.PatientInput, consent bool) (string, error) {
	created, err := p.svc.Create(ctx, authctx.Principal{UserID: who.UserID, FacilityID: who.FacilityID, Role: who.Role}, patientsservice.CreateInput{
		Input: patientsservice.Input{FullName: in.FullName, Sex: in.Sex, BirthDate: in.BirthDate, BirthPlace: in.BirthPlace, NIK: in.NIK,
			GuardianName: in.GuardianName, GuardianRelation: in.GuardianRelation, Phone: in.Phone, Email: in.Email, Address: in.Address,
			PaymentType: in.PaymentType, BPJSNumber: in.BPJSNumber, Allergies: in.Allergies, Conditions: in.Conditions, Notes: in.Notes},
		Consent: consent})
	var ve *patientsdomain.ValidationError
	switch {
	case errors.As(err, &ve):
		fields := make(map[string]string, len(ve.Fields))
		for k, v := range ve.Fields {
			fields["create."+k] = v
		}
		return "", &linksdomain.ValidationError{Fields: fields}
	case errors.Is(err, patientsdomain.ErrForbidden):
		return "", linksdomain.ErrForbidden
	case err != nil:
		return "", err
	}
	return created.ID, nil
}

// linkAppointments adapts the appointments service to the links module's Appointments port.
type linkAppointments struct{ svc *appointmentsservice.Service }

var _ linksdomain.Appointments = linkAppointments{}

func (a linkAppointments) Facts(ctx context.Context, facilityID, id string) (linksdomain.VisitFacts, error) {
	f, err := a.svc.LinkFactsOf(ctx, facilityID, id)
	if errors.Is(err, appointmentsdomain.ErrNotFound) {
		return linksdomain.VisitFacts{}, linksdomain.ErrAppointmentNotFound
	}
	if err != nil {
		return linksdomain.VisitFacts{}, err
	}
	return linksdomain.VisitFacts{ID: f.ID, FamilyMemberID: f.FamilyMemberID, BookedByUserID: f.BookedByUserID, PatientID: f.PatientID}, nil
}

func (a linkAppointments) SetPatient(ctx context.Context, facilityID, id, patientID string) error {
	err := a.svc.SetPatient(ctx, facilityID, id, patientID)
	switch {
	case errors.Is(err, appointmentsdomain.ErrNotFound):
		return linksdomain.ErrAppointmentNotFound
	case errors.Is(err, appointmentsdomain.ErrPatientNotFound):
		return linksdomain.ErrPatientNotFound
	case errors.Is(err, appointmentsdomain.ErrPatientConflict):
		return linksdomain.ErrOtherPatient
	}
	return err
}

// patientLinkStatus answers the patients module's Links port from the links service, which is built after patients.
type patientLinkStatus struct{ svc *linksservice.Service }

var _ patientsdomain.Links = (*patientLinkStatus)(nil)

func (l *patientLinkStatus) Linked(ctx context.Context, facilityID, patientID string) (bool, error) {
	if l.svc == nil {
		return false, nil
	}
	return l.svc.Linked(ctx, facilityID, patientID)
}

// privacyMembers answers the privacy module's Members port from the links and family modules: the access rule decides
// ownership and which patient records a member has.
type privacyMembers struct {
	links  *linksservice.Service
	family *familyservice.Service
}

var _ privacydomain.Members = privacyMembers{}

func (p privacyMembers) PatientIDs(ctx context.Context, userID, memberID string) ([]string, error) {
	refs, err := p.links.PatientsFor(ctx, userID, memberID)
	if errors.Is(err, linksdomain.ErrFamilyMemberNotFound) {
		return nil, privacydomain.ErrFamilyMemberNotFound
	}
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(refs))
	for i, r := range refs {
		ids[i] = r.PatientID
	}
	return ids, nil
}

func (p privacyMembers) Owns(ctx context.Context, userID, memberID string) error {
	_, err := p.PatientIDs(ctx, userID, memberID)
	return err
}

func (p privacyMembers) Links(ctx context.Context, userID, memberID string) ([]privacydomain.LinkInfo, error) {
	views, err := p.links.List(ctx, authctx.Principal{UserID: userID}, memberID)
	if errors.Is(err, linksdomain.ErrFamilyMemberNotFound) {
		return nil, privacydomain.ErrFamilyMemberNotFound
	}
	if err != nil {
		return nil, err
	}
	out := make([]privacydomain.LinkInfo, len(views))
	for i, v := range views {
		out[i] = privacydomain.LinkInfo{FacilityID: v.FacilityID, FacilityName: v.FacilityName, LinkedAt: v.CreatedAt}
	}
	return out, nil
}

func (p privacyMembers) MemberIDsOf(ctx context.Context, userID string) ([]string, error) {
	ms, err := p.family.List(ctx, authctx.Principal{UserID: userID})
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(ms))
	for i, m := range ms {
		ids[i] = m.ID
	}
	return ids, nil
}
