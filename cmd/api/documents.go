package main

import (
	"context"
	"errors"
	"time"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	authdomain "github.com/sangmul/medikmu-backend/internal/auth/domain"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	billingdomain "github.com/sangmul/medikmu-backend/internal/billing/domain"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	documentsdomain "github.com/sangmul/medikmu-backend/internal/documents/domain"
	documentsservice "github.com/sangmul/medikmu-backend/internal/documents/service"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	settingsservice "github.com/sangmul/medikmu-backend/internal/settings/service"
)

// docVisits reads visits from the appointments module.
type docVisits struct{ svc *appointmentsservice.Service }

var _ documentsdomain.Visits = docVisits{}

func (v docVisits) Visit(ctx context.Context, facilityID, id string) (documentsdomain.VisitFacts, error) {
	a, err := v.svc.Visit(ctx, facilityID, id)
	if errors.Is(err, appointmentsdomain.ErrNotFound) {
		return documentsdomain.VisitFacts{}, documentsdomain.ErrVisitNotFound
	}
	if err != nil {
		return documentsdomain.VisitFacts{}, err
	}
	out := documentsdomain.VisitFacts{ID: a.ID, DoctorUserID: a.Doctor.ID}
	if a.Patient != nil {
		out.PatientID = a.Patient.ID
	}
	return out, nil
}

// docPatients builds the patient snapshot of a letter, asking the patients module as the caller.
type docPatients struct{ svc *patientsservice.Service }

var _ documentsdomain.Patients = docPatients{}

func (p docPatients) Snapshot(ctx context.Context, facilityID, role, userID, patientID string) (documentsdomain.Snapshot, error) {
	pt, err := p.svc.Get(ctx, authctx.Principal{UserID: userID, FacilityID: facilityID, Role: role}, patientID)
	if errors.Is(err, patientsdomain.ErrNotFound) {
		return documentsdomain.Snapshot{}, documentsdomain.ErrPatientNotFound
	}
	if err != nil {
		return documentsdomain.Snapshot{}, err
	}
	guardian := pt.GuardianName
	if guardian != "" && pt.GuardianRelation != "" {
		guardian = pt.GuardianRelation + " " + pt.GuardianName
	}
	return documentsdomain.Snapshot{Name: pt.FullName, MRN: pt.MRN, DOB: pt.BirthDate.Format(documentsdomain.DateLayout), Age: documentsservice.AgeLabel(pt.BirthDate, time.Now()),
		Sex: pt.Sex, Guardian: guardian}, nil
}

// docSigner connects the signing PIN of the auth module and the signer's registrations from settings. Until main sets auth,
// signing answers 503 signing_unavailable.
type docSigner struct {
	auth     *authservice.Service
	settings *settingsservice.Service
}

var _ documentsdomain.Signer = (*docSigner)(nil)

func (s *docSigner) Authorize(ctx context.Context, userID, pin, token string) error {
	if s.auth == nil {
		return documentsdomain.ErrSigningDown
	}
	err := s.auth.AuthorizeSigning(ctx, userID, pin, token)
	var locked *authdomain.SigningLockedError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &locked):
		return &documentsdomain.SigningLockedError{RetryAfter: locked.RetryAfter}
	case errors.Is(err, authdomain.ErrInvalidPin):
		return documentsdomain.ErrInvalidPin
	case errors.Is(err, authdomain.ErrSigningPinNotSet):
		return documentsdomain.ErrPinNotSet
	}
	return err
}

func (s *docSigner) Credentials(ctx context.Context, userID string) (string, documentsdomain.Credentials, error) {
	if s.settings == nil {
		return "", documentsdomain.Credentials{}, nil
	}
	pr, name, err := s.settings.PractitionerOf(ctx, userID)
	if err != nil {
		return "", documentsdomain.Credentials{}, err
	}
	return name, documentsdomain.Credentials{STRNumber: pr.Credentials.STRNumber, SIPNumber: pr.Credentials.SIPNumber}, nil
}

// docFees reads the clinic's letter fees and adds the fee to the visit's open bill.
type docFees struct {
	tariffs *billingservice.Tariffs
	billing *billingservice.Service
}

var _ documentsdomain.Fees = docFees{}

func (f docFees) DocumentFee(ctx context.Context, facilityID, docType string) (int64, error) {
	return f.tariffs.DocumentFee(ctx, facilityID, docType)
}

func (f docFees) Charge(ctx context.Context, facilityID string, c documentsdomain.Charge) (string, string, string, error) {
	got, err := f.billing.ChargeVisit(ctx, facilityID, c.VisitID, billingservice.ModuleLine{Kind: billingdomain.KindDocument, Label: c.Label, Ref: c.Ref, Amount: c.Amount, Module: "documents", SourceID: c.DocumentID})
	switch {
	case errors.Is(err, billingdomain.ErrAlreadyPaid):
		return "", "", "bill_paid", nil
	case errors.Is(err, billingdomain.ErrBillNotFound):
		return "", "", "no_bill", nil
	case err != nil:
		return "", "", "", err
	}
	return got.BillID, got.LineID, "", nil
}

// docAppointments books the follow-up visit of a control letter with the signing doctor.
type docAppointments struct{ svc *appointmentsservice.Service }

var _ documentsdomain.Appointments = docAppointments{}

func (d docAppointments) BookFollowUp(ctx context.Context, facilityID string, f documentsdomain.FollowUp) (string, error) {
	zone, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		zone = time.FixedZone("WIB", 7*3600)
	}
	at, err := time.ParseInLocation("2006-01-02 15:04", f.Date+" "+f.Time, zone)
	if err != nil {
		return "", err
	}
	res, err := d.svc.Create(ctx, authctx.Principal{UserID: f.DoctorID, FacilityID: facilityID, Role: "doctor"}, appointmentsservice.CreateInput{
		DoctorID: f.DoctorID, PatientID: f.PatientID, StartsAt: at.UTC(), Minutes: 15, Kind: appointmentsdomain.KindInPerson, VisitType: appointmentsdomain.VisitInPerson, Reason: f.Reason})
	if err != nil {
		return "", err
	}
	return res.Appointment.ID, nil
}
