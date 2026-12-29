package main

import (
	"context"
	"errors"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	filesservice "github.com/sangmul/medikmu-backend/internal/files/service"
	labsdomain "github.com/sangmul/medikmu-backend/internal/labs/domain"
	labsservice "github.com/sangmul/medikmu-backend/internal/labs/service"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	recordsdomain "github.com/sangmul/medikmu-backend/internal/records/domain"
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

// BackFromLab moves at_lab to back_from_lab when the last held result is in, as the person who entered it. A visit
// that already left the lab (or never was there) is not an error.
func (v labsVisits) BackFromLab(ctx context.Context, facilityID, actorID, role, visitID string) error {
	_, err := v.svc.BackFromLab(ctx, authctx.Principal{UserID: actorID, FacilityID: facilityID, Role: role}, visitID)
	var invalid *appointmentsdomain.InvalidTransitionError
	if errors.As(err, &invalid) {
		return nil
	}
	return err
}

// labResultAttachedType is the files module's attached_to_type of an outside lab's result document (uploaded with the
// purpose lab_result).
const labResultAttachedType = "lab_result"

// labsFiles adapts the files service to the labs module's Files port.
type labsFiles struct{ svc *filesservice.Service }

var _ labsdomain.Files = labsFiles{}

func (f labsFiles) Uploaded(ctx context.Context, userID, fileID string) (labsdomain.FileInfo, error) {
	file, err := f.svc.Uploaded(ctx, authctx.Principal{UserID: userID}, fileID)
	if err != nil {
		if notFound(err) {
			return labsdomain.FileInfo{}, labsdomain.ErrNotFound
		}
		return labsdomain.FileInfo{}, err
	}
	return labsdomain.FileInfo{ID: file.ID, Purpose: file.Purpose, ContentType: file.ContentType, SizeBytes: file.SizeBytes}, nil
}

func (f labsFiles) Attach(ctx context.Context, userID, fileID, resultID string) error {
	if err := f.svc.Attach(ctx, userID, fileID, labResultAttachedType, resultID); err != nil {
		if notFound(err) {
			return labsdomain.ErrNotFound
		}
		return err
	}
	return nil
}

func (f labsFiles) Link(ctx context.Context, facilityID, userID, role, fileID string) (labsdomain.FileLink, error) {
	d, err := f.svc.Get(ctx, authctx.Principal{UserID: userID, FacilityID: facilityID, Role: role}, fileID, "inline")
	if err != nil {
		return labsdomain.FileLink{}, err
	}
	return labsdomain.FileLink{FileID: d.File.ID, Name: d.File.FileName, Size: d.File.SizeBytes, URL: d.URL, ExpiresAt: d.ExpiresAt}, nil
}

// recordsLabs answers the records module's LabSeries (trend charts) and LabChart (chart summary) ports from the labs
// service. Records audits its own reads, so these calls write no labs audit row.
type recordsLabs struct{ svc *labsservice.Service }

var (
	_ recordsdomain.LabSeries = recordsLabs{}
	_ recordsdomain.LabChart  = recordsLabs{}
)

func (l recordsLabs) LabResults(ctx context.Context, facilityID, patientID, analyteCode, from, to string, limit int) ([]recordsdomain.LabPoint, error) {
	pts, err := l.svc.AnalyteSeries(ctx, facilityID, patientID, analyteCode, from, to, limit)
	if err != nil {
		return nil, err
	}
	out := make([]recordsdomain.LabPoint, len(pts))
	for i, p := range pts {
		out[i] = recordsdomain.LabPoint{Date: p.Date, Value: p.Value, Unit: p.Unit}
	}
	return out, nil
}

func (l recordsLabs) RecentLabs(ctx context.Context, facilityID, patientID string, limit int) ([]recordsdomain.LabBrief, error) {
	rows, err := l.svc.RecentResults(ctx, facilityID, patientID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]recordsdomain.LabBrief, len(rows))
	for i, r := range rows {
		out[i] = recordsdomain.LabBrief{ResultID: r.ID, TestCode: r.TestCode, TestName: r.TestName, Date: r.Day, Flag: r.Flag, Reviewed: r.Reviewed()}
	}
	return out, nil
}

func (l recordsLabs) PendingLabs(ctx context.Context, facilityID, patientID string) (int, error) {
	return l.svc.PendingResults(ctx, facilityID, patientID)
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
