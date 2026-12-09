package main

import (
	"context"
	"errors"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	labsdomain "github.com/sangmul/medikmu-backend/internal/labs/domain"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// The labs module reads visits from appointments and patients from patients and moves a visit to and from the lab
// through the appointments service. Billing (no module yet) and the urgent-order notification are optional ports left
// unwired: see docs/design/labs.md. Neither module imports the other: these adapters implement labs' ports.

// labsVisits adapts the appointments service to the labs module's Visits port.
type labsVisits struct{ svc *appointmentsservice.Service }

var _ labsdomain.Visits = labsVisits{}

func (v labsVisits) Visit(ctx context.Context, facilityID, id string) (labsdomain.VisitRef, error) {
	a, err := v.svc.Visit(ctx, facilityID, id)
	if err != nil {
		if errors.Is(err, appointmentsdomain.ErrNotFound) {
			return labsdomain.VisitRef{}, labsdomain.ErrNotFound
		}
		return labsdomain.VisitRef{}, err
	}
	if a.Kind == appointmentsdomain.KindOpen {
		return labsdomain.VisitRef{}, labsdomain.ErrNotFound // an open walk-in block is not a visit
	}
	ref := labsdomain.VisitRef{ID: a.ID, Status: a.Status, DoctorID: a.Doctor.ID}
	if a.Patient != nil {
		ref.PatientID = a.Patient.ID
	}
	return ref, nil
}

// Hold moves in_room to at_lab as the ordering doctor (the appointments service applies its own-visit rule).
func (v labsVisits) Hold(ctx context.Context, facilityID, actorID, role, visitID string) error {
	_, err := v.svc.SetStatus(ctx, authctx.Principal{UserID: actorID, FacilityID: facilityID, Role: role}, visitID, appointmentsdomain.StatusAtLab, "")
	var invalid *appointmentsdomain.InvalidTransitionError
	if errors.As(err, &invalid) {
		return labsdomain.ErrNotInRoom
	}
	return err
}

// Release moves at_lab back to in_room. A visit that already left the lab is not an error.
func (v labsVisits) Release(ctx context.Context, facilityID, actorID, role, visitID string) error {
	_, err := v.svc.SetStatus(ctx, authctx.Principal{UserID: actorID, FacilityID: facilityID, Role: role}, visitID, appointmentsdomain.StatusInRoom, "")
	var invalid *appointmentsdomain.InvalidTransitionError
	if errors.As(err, &invalid) {
		return nil
	}
	return err
}

// labsPatients adapts the patients service to the labs module's Patients port.
type labsPatients struct{ svc *patientsservice.Service }

var _ labsdomain.Patients = labsPatients{}

func (p labsPatients) Profile(ctx context.Context, facilityID, id string) (labsdomain.PatientProfile, error) {
	pt, err := p.svc.Profile(ctx, facilityID, id)
	if err != nil {
		if errors.Is(err, patientsdomain.ErrNotFound) {
			return labsdomain.PatientProfile{}, labsdomain.ErrNotFound
		}
		return labsdomain.PatientProfile{}, err
	}
	return labsdomain.PatientProfile{ID: pt.ID, PaymentType: pt.PaymentType}, nil
}
