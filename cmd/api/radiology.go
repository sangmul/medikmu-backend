package main

import (
	"context"
	"errors"

	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	inpatientdomain "github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	inpatientservice "github.com/sangmul/medikmu-backend/internal/inpatient/service"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	radiologydomain "github.com/sangmul/medikmu-backend/internal/radiology/domain"
)

// radiologyStays is the radiology module's port to the inpatient module: read a stay, bill it, write to its timeline.
type radiologyStays struct{ svc *inpatientservice.Service }

var _ radiologydomain.Stays = radiologyStays{}

func mapStayErr(err error) error {
	switch {
	case errors.Is(err, inpatientdomain.ErrAdmissionNotFound):
		return radiologydomain.ErrAdmissionNotFound
	case errors.Is(err, inpatientdomain.ErrBillClosed):
		return radiologydomain.ErrBillClosed
	case errors.Is(err, inpatientdomain.ErrNotAdmitted):
		return radiologydomain.ErrNotAdmitted
	}
	return err
}

func (r radiologyStays) Stay(ctx context.Context, facilityID, id string) (radiologydomain.Stay, error) {
	a, err := r.svc.Stay(ctx, facilityID, id)
	if err != nil {
		return radiologydomain.Stay{}, mapStayErr(err)
	}
	return radiologydomain.Stay{ID: a.ID, Number: a.Number, PatientID: a.PatientID, Name: a.Name, Bed: a.BedName, Active: a.Status == inpatientdomain.Admitted}, nil
}

func (r radiologyStays) Charge(ctx context.Context, a radiologydomain.Actor, stayID string, c radiologydomain.Charge) error {
	who := authctx.Principal{UserID: a.UserID, FacilityID: a.FacilityID, Role: a.Role}
	return mapStayErr(r.svc.ChargeStay(ctx, who, stayID, inpatientdomain.ChargeLine{Kind: c.Kind, Label: c.Label, Amount: c.Amount, SourceID: c.SourceID}))
}

func (r radiologyStays) Note(ctx context.Context, facilityID, stayID, by, text string) error {
	return mapStayErr(r.svc.NoteStay(ctx, facilityID, stayID, by, text))
}

// radiologyStaff names the members of a facility.
type radiologyStaff struct{ svc *facilitiesservice.Service }

var _ radiologydomain.Staff = radiologyStaff{}

func (s radiologyStaff) Name(ctx context.Context, facilityID, userID string) (string, bool, error) {
	team, err := s.svc.Team(ctx, authctx.Principal{FacilityID: facilityID, Role: "admin"})
	if err != nil {
		return "", false, err
	}
	for _, m := range team {
		if m.UserID == userID {
			return m.FullName, true, nil
		}
	}
	return "", false, nil
}

// radiologyPatients names a registered patient (the patients service audits the read).
type radiologyPatients struct{ svc *patientsservice.Service }

var _ radiologydomain.Patients = radiologyPatients{}

func (p radiologyPatients) Name(ctx context.Context, a radiologydomain.Actor, patientID string) (string, error) {
	pt, err := p.svc.Get(ctx, authctx.Principal{UserID: a.UserID, FacilityID: a.FacilityID, Role: a.Role}, patientID)
	if errors.Is(err, patientsdomain.ErrNotFound) {
		return "", radiologydomain.ErrPatientNotFound
	}
	if err != nil {
		return "", err
	}
	return pt.FullName, nil
}
