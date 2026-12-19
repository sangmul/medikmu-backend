package main

import (
	"context"
	"errors"
	"time"

	documentsservice "github.com/sangmul/medikmu-backend/internal/documents/service"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	inpatientdomain "github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// inpatientFacilities is the inpatient module's port to facilities: what kind the caller's facility is.
type inpatientFacilities struct{ svc *facilitiesservice.Service }

var _ inpatientdomain.Facilities = inpatientFacilities{}

func (f inpatientFacilities) Kind(ctx context.Context, facilityID string) (string, error) {
	fac, err := f.svc.Current(ctx, authctx.Principal{FacilityID: facilityID, Role: "admin"})
	if err != nil {
		return "", err
	}
	return fac.Kind, nil
}

// inpatientStaff looks up the doctors and nurses of a facility by user id.
type inpatientStaff struct{ svc *facilitiesservice.Service }

var _ inpatientdomain.Staff = inpatientStaff{}

func (s inpatientStaff) Member(ctx context.Context, facilityID, userID string) (inpatientdomain.StaffMember, bool, error) {
	team, err := s.svc.Team(ctx, authctx.Principal{FacilityID: facilityID, Role: "admin"})
	if err != nil {
		return inpatientdomain.StaffMember{}, false, err
	}
	for _, m := range team {
		if m.UserID == userID {
			return inpatientdomain.StaffMember{ID: m.UserID, Name: m.FullName, Role: m.Role}, true, nil
		}
	}
	return inpatientdomain.StaffMember{}, false, nil
}

// inpatientPatients copies a registered patient's identity onto an admission (the patients service audits the read).
type inpatientPatients struct{ svc *patientsservice.Service }

var _ inpatientdomain.Patients = inpatientPatients{}

func (p inpatientPatients) Snapshot(ctx context.Context, facilityID, userID, role, patientID string) (inpatientdomain.Snapshot, error) {
	pt, err := p.svc.Get(ctx, authctx.Principal{UserID: userID, FacilityID: facilityID, Role: role}, patientID)
	if errors.Is(err, patientsdomain.ErrNotFound) {
		return inpatientdomain.Snapshot{}, inpatientdomain.ErrPatientNotFound
	}
	if err != nil {
		return inpatientdomain.Snapshot{}, err
	}
	return inpatientdomain.Snapshot{PatientID: pt.ID, Name: pt.FullName, Age: documentsservice.AgeLabel(pt.BirthDate, time.Now()), Sex: pt.Sex, Allergies: pt.Allergies}, nil
}
