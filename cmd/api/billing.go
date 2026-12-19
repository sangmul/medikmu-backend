package main

import (
	"context"
	"errors"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	billingdomain "github.com/sangmul/medikmu-backend/internal/billing/domain"
	doctorsservice "github.com/sangmul/medikmu-backend/internal/doctors/service"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	recordsdomain "github.com/sangmul/medikmu-backend/internal/records/domain"
	recordsservice "github.com/sangmul/medikmu-backend/internal/records/service"
)

// billingVisits reads visits from the appointments module.
type billingVisits struct{ svc *appointmentsservice.Service }

var _ billingdomain.Visits = billingVisits{}

func (v billingVisits) Visit(ctx context.Context, facilityID, id string) (billingdomain.Visit, error) {
	a, err := v.svc.Visit(ctx, facilityID, id)
	if errors.Is(err, appointmentsdomain.ErrNotFound) {
		return billingdomain.Visit{}, billingdomain.ErrVisitNotFound
	}
	if err != nil {
		return billingdomain.Visit{}, err
	}
	out := billingdomain.Visit{ID: a.ID, DoctorUserID: a.Doctor.ID, DoctorName: a.Doctor.FullName, Date: a.Date, Status: a.Status, VisitType: a.VisitType, Kind: a.Kind}
	if a.Patient != nil {
		out.PatientID = a.Patient.ID
	}
	return out, nil
}

func (v billingVisits) VisitIDsOn(ctx context.Context, facilityID, date string) ([]string, error) {
	return v.svc.VisitIDsOn(ctx, facilityID, date)
}

// billingPatients reads the patient snapshot of a bill.
type billingPatients struct{ svc *patientsservice.Service }

var _ billingdomain.Patients = billingPatients{}

func (p billingPatients) Patient(ctx context.Context, who authctx.Principal, id string) (billingdomain.PatientFacts, error) {
	pt, err := p.svc.Get(ctx, who, id)
	if err != nil {
		return billingdomain.PatientFacts{}, err
	}
	return billingdomain.PatientFacts{Name: pt.FullName, BirthDate: pt.BirthDate, BPJS: pt.PaymentType == patientsdomain.PaymentBPJS}, nil
}

// billingFees is the doctor's fee list: the fee of the visit type from the doctor's profile.
type billingFees struct{ svc *doctorsservice.Service }

var _ billingdomain.Fees = billingFees{}

func (f billingFees) ConsultationFee(ctx context.Context, who authctx.Principal, doctorUserID, visitType string) (int64, error) {
	d, err := f.svc.Get(ctx, who, doctorUserID)
	if err != nil {
		return 0, err
	}
	if visitType == appointmentsdomain.VisitVideo {
		return d.FeeVideoIDR, nil
	}
	return d.FeeInPersonIDR, nil
}

// billingDiagnoses reads the diagnoses of a visit from records.
type billingDiagnoses struct{ svc *recordsservice.Service }

var _ billingdomain.Diagnoses = billingDiagnoses{}

func (d billingDiagnoses) VisitDiagnoses(ctx context.Context, facilityID, patientID, visitID string) ([]billingdomain.Diagnosis, error) {
	rows, err := d.svc.VisitDiagnoses(ctx, facilityID, patientID, visitID)
	if err != nil {
		return nil, err
	}
	var out []billingdomain.Diagnosis
	for _, r := range rows {
		if r.RemovedAt != nil {
			continue
		}
		out = append(out, billingdomain.Diagnosis{Code: r.Code, Title: r.Title, Primary: r.Kind == recordsdomain.KindPrimary})
	}
	return out, nil
}

// billingFacility reads the receipt header and the pharmacy billing mode.
type billingFacility struct{ svc *facilitiesservice.Service }

var _ billingdomain.Facility = billingFacility{}

func (f billingFacility) Info(ctx context.Context, who authctx.Principal) (billingdomain.FacilityInfo, error) {
	fac, err := f.svc.Current(ctx, who)
	if err != nil {
		return billingdomain.FacilityInfo{}, err
	}
	return billingdomain.FacilityInfo{Name: fac.Name, Address: fac.Address, Phone: fac.Phone}, nil
}

func (f billingFacility) PharmacyBilling(ctx context.Context, who authctx.Principal) (string, error) {
	st, err := f.svc.Settings(ctx, who)
	if err != nil {
		return "", err
	}
	return st.PharmacyBilling, nil
}
