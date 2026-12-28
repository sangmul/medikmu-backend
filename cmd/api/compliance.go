package main

import (
	"context"
	"errors"

	compliancedomain "github.com/sangmul/medikmu-backend/internal/compliance/domain"
	complianceservice "github.com/sangmul/medikmu-backend/internal/compliance/service"
	consentdomain "github.com/sangmul/medikmu-backend/internal/consent/domain"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	filesdomain "github.com/sangmul/medikmu-backend/internal/files/domain"
	filesservice "github.com/sangmul/medikmu-backend/internal/files/service"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	qualitydomain "github.com/sangmul/medikmu-backend/internal/quality/domain"
	settingsdomain "github.com/sangmul/medikmu-backend/internal/settings/domain"
	settingsservice "github.com/sangmul/medikmu-backend/internal/settings/service"
)

// complianceFacilities tells the compliance module what kind of facility it serves.
type complianceFacilities struct{ svc *facilitiesservice.Service }

var _ compliancedomain.Facilities = complianceFacilities{}

func (f complianceFacilities) Kind(ctx context.Context, facilityID string) (string, error) {
	fac, err := f.svc.Current(ctx, authctx.Principal{FacilityID: facilityID, Role: "admin"})
	if err != nil {
		return "", err
	}
	return fac.Kind, nil
}

// complianceTeam lists a facility's members.
type complianceTeam struct{ svc *facilitiesservice.Service }

var _ compliancedomain.Team = complianceTeam{}

func (t complianceTeam) Members(ctx context.Context, facilityID string) ([]compliancedomain.Member, error) {
	ms, err := t.svc.MembersOf(ctx, facilityID)
	if err != nil {
		return nil, err
	}
	out := make([]compliancedomain.Member, len(ms))
	for i, m := range ms {
		role := m.Role
		for _, r := range m.Roles {
			if r == "doctor" {
				role = r // a solo owner is permit-checked as the doctor they are
			}
		}
		out[i] = compliancedomain.Member{UserID: m.UserID, FullName: m.FullName, Role: role}
	}
	return out, nil
}

// complianceCredentials keeps the permits in the practitioner profile's credentials (one store for both screens).
type complianceCredentials struct{ svc *settingsservice.Service }

var _ compliancedomain.Credentials = complianceCredentials{}

func (c complianceCredentials) Permits(ctx context.Context, userIDs []string) (map[string]map[string]compliancedomain.Permit, error) {
	out := make(map[string]map[string]compliancedomain.Permit, len(userIDs))
	for _, id := range userIDs {
		p, _, err := c.svc.PractitionerOf(ctx, id)
		if err != nil {
			return nil, err
		}
		cr := p.Credentials
		out[id] = map[string]compliancedomain.Permit{
			compliancedomain.PermitSTR:  {Number: cr.STRNumber, End: cr.STRExpiry},
			compliancedomain.PermitSIP:  {Number: cr.SIPNumber, End: cr.SIPExpiry},
			compliancedomain.PermitSTRA: {Number: cr.STRANumber, End: cr.STRAExpiry},
			compliancedomain.PermitSIPA: {Number: cr.SIPANumber, End: cr.SIPAExpiry},
		}
	}
	return out, nil
}

func (c complianceCredentials) SetPermits(ctx context.Context, userID string, permits map[string]compliancedomain.Permit) error {
	var patch settingsdomain.CredentialsPatch
	set := func(n, e *settingsdomain.Opt, p compliancedomain.Permit) {
		*n = settingsdomain.Opt{Set: true, Value: p.Number}
		*e = settingsdomain.Opt{Set: true, Value: p.End}
	}
	for kind, p := range permits {
		switch kind {
		case compliancedomain.PermitSTR:
			set(&patch.STRNumber, &patch.STRExpiry, p)
		case compliancedomain.PermitSIP:
			set(&patch.SIPNumber, &patch.SIPExpiry, p)
		case compliancedomain.PermitSTRA:
			set(&patch.STRANumber, &patch.STRAExpiry, p)
		case compliancedomain.PermitSIPA:
			set(&patch.SIPANumber, &patch.SIPAExpiry, p)
		}
	}
	return c.svc.SetCredentials(ctx, userID, patch)
}

// complianceFiles claims an uploaded permit document for the facility.
type complianceFiles struct{ svc *filesservice.Service }

var _ compliancedomain.Files = complianceFiles{}

func (f complianceFiles) AttachToFacility(ctx context.Context, ownerUserID, facilityID, purpose string, fileIDs []string) error {
	err := f.svc.AttachToFacility(ctx, ownerUserID, facilityID, purpose, fileIDs)
	if errors.Is(err, filesdomain.ErrNotFound) || errors.Is(err, filesdomain.ErrNotAttachableNow) || errors.Is(err, filesdomain.ErrAlreadyAttached) || errors.Is(err, filesdomain.ErrPurposeMismatch) {
		return complianceservice.ErrFileRejected
	}
	return err
}

// consentPatients gives the consent module the patient's name (to check who is giving the consent) and the facility scoping of
// the patient id, asking the patients module as the caller.
type consentPatients struct{ svc *patientsservice.Service }

var _ consentdomain.Patients = consentPatients{}

func (p consentPatients) Name(ctx context.Context, facilityID, role, userID, patientID string) (string, error) {
	pt, err := p.svc.Get(ctx, authctx.Principal{UserID: userID, FacilityID: facilityID, Role: role}, patientID)
	switch {
	case errors.Is(err, patientsdomain.ErrNotFound):
		return "", consentdomain.ErrPatientNotFound
	case errors.Is(err, patientsdomain.ErrForbidden):
		return "", consentdomain.ErrForbidden
	case err != nil:
		return "", err
	}
	return pt.FullName, nil
}

// qualityPatients checks that a patient named in an incident belongs to the facility.
type qualityPatients struct{ svc *patientsservice.Service }

var _ qualitydomain.Patients = qualityPatients{}

func (p qualityPatients) Exists(ctx context.Context, facilityID, patientID string) (bool, error) {
	return p.svc.Exists(ctx, facilityID, patientID)
}
