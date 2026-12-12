package main

import (
	"context"
	"errors"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	authdomain "github.com/sangmul/medikmu-backend/internal/auth/domain"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	rxdomain "github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	rxservice "github.com/sangmul/medikmu-backend/internal/prescriptions/service"
	recordsdomain "github.com/sangmul/medikmu-backend/internal/records/domain"
	recordsservice "github.com/sangmul/medikmu-backend/internal/records/service"
)

// The prescriptions module reads visits from appointments, patients from patients, the latest weight from records and
// checks the signing PIN with the auth module; records in turn shows the current medicines and the prescription ids of
// a visit. Neither module imports the other: these adapters implement each side's port. The safety engine and the
// formulary (#23) are wired in records.go; the pharmacy directory (#24) is an optional port that is not wired yet (see
// docs/design/prescriptions.md).

// rxVisits adapts the appointments service to the prescriptions module's Visits port.
type rxVisits struct{ svc *appointmentsservice.Service }

var _ rxdomain.Visits = rxVisits{}

func (v rxVisits) Visit(ctx context.Context, facilityID, id string) (rxdomain.VisitRef, error) {
	a, err := v.svc.Visit(ctx, facilityID, id)
	if err != nil {
		if errors.Is(err, appointmentsdomain.ErrNotFound) {
			return rxdomain.VisitRef{}, rxdomain.ErrNotFound
		}
		return rxdomain.VisitRef{}, err
	}
	if a.Kind == appointmentsdomain.KindOpen {
		return rxdomain.VisitRef{}, rxdomain.ErrNotFound // an open walk-in block is not a visit
	}
	ref := rxdomain.VisitRef{ID: a.ID, Status: a.Status, DoctorID: a.Doctor.ID}
	if a.Patient != nil {
		ref.PatientID = a.Patient.ID
	}
	return ref, nil
}

// Complete finishes the visit as the signing doctor (the appointments service applies its own own-visit rule). A visit
// that is already done counts as completed.
func (v rxVisits) Complete(ctx context.Context, facilityID, doctorID, visitID string) error {
	_, err := v.svc.Complete(ctx, authctx.Principal{UserID: doctorID, FacilityID: facilityID, Role: "doctor"}, visitID)
	var invalid *appointmentsdomain.InvalidTransitionError
	if errors.As(err, &invalid) && invalid.From == appointmentsdomain.StatusDone {
		return nil
	}
	return err
}

// rxPatients adapts the patients service to the prescriptions module's Patients port.
type rxPatients struct{ svc *patientsservice.Service }

var _ rxdomain.Patients = rxPatients{}

func (p rxPatients) Profile(ctx context.Context, facilityID, id string) (rxdomain.PatientProfile, error) {
	pt, err := p.svc.Profile(ctx, facilityID, id)
	if err != nil {
		if errors.Is(err, patientsdomain.ErrNotFound) {
			return rxdomain.PatientProfile{}, rxdomain.ErrNotFound
		}
		return rxdomain.PatientProfile{}, err
	}
	return rxdomain.PatientProfile{ID: pt.ID, FullName: pt.FullName, Sex: pt.Sex, BirthDate: pt.BirthDate.Format("2006-01-02"), Allergies: pt.Allergies}, nil
}

// rxWeights adapts the records service to the prescriptions module's Weights port.
type rxWeights struct{ svc *recordsservice.Service }

var _ rxdomain.Weights = rxWeights{}

func (w rxWeights) LatestWeightKg(ctx context.Context, facilityID, patientID string) (float64, bool, error) {
	return w.svc.LatestWeightKg(ctx, facilityID, patientID)
}

// rxSigner adapts the auth service's signing PIN and single-use signing tokens to the prescriptions module's Signer
// port. The auth service is set after construction (main builds it before the stack but the wiring tests do not need
// it); until then signing answers 503 signing_unavailable.
type rxSigner struct{ auth *authservice.Service }

var _ rxdomain.Signer = (*rxSigner)(nil)

func (s *rxSigner) Authorize(ctx context.Context, userID, pin, token string) error {
	if s.auth == nil {
		return rxdomain.ErrSigningDown
	}
	err := s.auth.AuthorizeSigning(ctx, userID, pin, token)
	var locked *authdomain.SigningLockedError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &locked):
		return &rxdomain.SigningLockedError{RetryAfter: locked.RetryAfter}
	case errors.Is(err, authdomain.ErrInvalidPin):
		return rxdomain.ErrInvalidPin
	case errors.Is(err, authdomain.ErrSigningPinNotSet):
		return rxdomain.ErrPinNotSet
	}
	return err
}

// rxHolder lets records call the prescriptions service although prescriptions is built after records (it needs the
// records service for the latest weight). The service is set once, before any request is served.
type rxHolder struct{ svc *rxservice.Service }

// rxMedicines answers the records module's Medicines port (chart summary) from the prescriptions service. Records
// audits its own chart read, so this call writes no prescriptions audit row.
type rxMedicines struct{ h *rxHolder }

var _ recordsdomain.Medicines = rxMedicines{}

func (m rxMedicines) CurrentMedicines(ctx context.Context, facilityID, patientID string) ([]recordsdomain.Medicine, error) {
	meds, err := m.h.svc.CurrentMedicines(ctx, facilityID, patientID)
	if err != nil {
		return nil, err
	}
	out := make([]recordsdomain.Medicine, len(meds))
	for i, x := range meds {
		out[i] = recordsdomain.Medicine{Name: x.Name, Strength: x.Strength, Detail: x.Detail, Since: x.Since, EndsOn: x.EndsOn, Badge: x.Badge, PrescriptionID: x.PrescriptionID}
	}
	return out, nil
}
