package main

import (
	"context"
	"errors"
	"time"

	documentsservice "github.com/sangmul/medikmu-backend/internal/documents/service"
	emergencydomain "github.com/sangmul/medikmu-backend/internal/emergency/domain"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// emergencyStaff names the people who write ER notes.
type emergencyStaff struct{ svc *facilitiesservice.Service }

var _ emergencydomain.Staff = emergencyStaff{}

func (s emergencyStaff) Name(ctx context.Context, facilityID, userID string) (string, error) {
	team, err := s.svc.Team(ctx, authctx.Principal{FacilityID: facilityID, Role: "admin"})
	if err != nil {
		return "", err
	}
	for _, m := range team {
		if m.UserID == userID {
			return m.FullName, nil
		}
	}
	return "", nil
}

// emergencyPatients copies a registered patient's identity onto a case (the patients service audits the read).
type emergencyPatients struct{ svc *patientsservice.Service }

var _ emergencydomain.Patients = emergencyPatients{}

func (p emergencyPatients) Snapshot(ctx context.Context, facilityID, userID, role, patientID string) (emergencydomain.Snapshot, error) {
	pt, err := p.svc.Get(ctx, authctx.Principal{UserID: userID, FacilityID: facilityID, Role: role}, patientID)
	if errors.Is(err, patientsdomain.ErrNotFound) {
		return emergencydomain.Snapshot{}, emergencydomain.ErrPatientNotFound
	}
	if err != nil {
		return emergencydomain.Snapshot{}, err
	}
	return emergencydomain.Snapshot{PatientID: pt.ID, Name: pt.FullName, Age: documentsservice.AgeLabel(pt.BirthDate, time.Now()), Sex: pt.Sex}, nil
}
