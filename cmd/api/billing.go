package main

import (
	"context"
	"errors"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	billingdomain "github.com/sangmul/medikmu-backend/internal/billing/domain"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	doctorsdomain "github.com/sangmul/medikmu-backend/internal/doctors/domain"
	doctorsservice "github.com/sangmul/medikmu-backend/internal/doctors/service"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	familydomain "github.com/sangmul/medikmu-backend/internal/family/domain"
	labsservice "github.com/sangmul/medikmu-backend/internal/labs/service"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	patientviewdomain "github.com/sangmul/medikmu-backend/internal/patientview/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/bpjs"
	recordsdomain "github.com/sangmul/medikmu-backend/internal/records/domain"
	recordsservice "github.com/sangmul/medikmu-backend/internal/records/service"
	subscriptiondomain "github.com/sangmul/medikmu-backend/internal/subscription/domain"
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

// billingDoctors lists the facility's doctors for the fee screens and the recap. Billing has authorized the caller already, so the
// directory is read as the facility's admin.
type billingDoctors struct{ svc *doctorsservice.Service }

var _ billingdomain.Doctors = billingDoctors{}

func (d billingDoctors) Doctors(ctx context.Context, who authctx.Principal) ([]billingdomain.DoctorRef, error) {
	admin := authctx.Principal{UserID: who.UserID, FacilityID: who.FacilityID, Role: billingdomain.RoleAdmin}
	var out []billingdomain.DoctorRef
	var cur *doctorsdomain.Cursor
	for {
		page, err := d.svc.List(ctx, admin, doctorsservice.ListInput{Cursor: cur, Limit: 100})
		if err != nil {
			return nil, err
		}
		for _, x := range page.Doctors {
			out = append(out, billingdomain.DoctorRef{UserID: x.UserID, Name: x.FullName})
		}
		if page.Next == nil {
			return out, nil
		}
		cur = page.Next
	}
}

// billingLabs reads the lab catalogue with its standard prices.
type billingLabs struct{ svc *labsservice.Service }

var _ billingdomain.LabCatalog = billingLabs{}

func (l billingLabs) Tests(ctx context.Context, facilityID string) ([]billingdomain.LabTest, error) {
	rows, err := l.svc.AllTests(ctx, facilityID)
	if err != nil {
		return nil, err
	}
	out := make([]billingdomain.LabTest, len(rows))
	for i, t := range rows {
		name := t.Name
		out[i] = billingdomain.LabTest{Code: t.Code, Name: name, StandardAmount: t.PriceIDR, BPJSCovered: t.BPJSCovered}
	}
	return out, nil
}

// subscriptionFacilities reads what the licence needs of a facility.
type subscriptionFacilities struct{ svc *facilitiesservice.Service }

var _ subscriptiondomain.Facilities = subscriptionFacilities{}

func (f subscriptionFacilities) Facts(ctx context.Context, facilityID string) (subscriptiondomain.Facts, error) {
	fac, err := f.svc.Current(ctx, authctx.Principal{FacilityID: facilityID, Role: billingdomain.RoleAdmin})
	if err != nil {
		return subscriptiondomain.Facts{}, err
	}
	return subscriptiondomain.Facts{Kind: fac.Kind, ClinicClass: fac.ClinicClass, CreatedAt: fac.CreatedAt}, nil
}

// viewInvoices is the patient app's port to billing (#38): the bills of one linked patient, as invoices in integer rupiah.
type viewInvoices struct{ svc *billingservice.Service }

func (v viewInvoices) Invoices(ctx context.Context, facilityID, patientID string, limit int) ([]patientviewdomain.Invoice, error) {
	bills, err := v.svc.PatientBills(ctx, facilityID, patientID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]patientviewdomain.Invoice, 0, len(bills))
	for _, b := range bills {
		in := patientviewdomain.Invoice{ID: b.ID, Number: b.Number, IssuedOn: b.Date, Paid: b.Status == billingdomain.StatusPaid, BPJS: b.BPJS, Lines: []patientviewdomain.InvoiceLine{}}
		for _, l := range b.Lines {
			in.Lines = append(in.Lines, patientviewdomain.InvoiceLine{Description: l.Label, Amount: l.Amount, Covered: l.Covered})
		}
		in.Total = b.Totals().Payable
		if b.Payment != nil {
			in.Payment = &patientviewdomain.InvoicePayment{ID: b.Payment.ID, Method: b.Payment.Method, Amount: b.Payment.Due, PaidAt: b.Payment.PaidAt}
		}
		out = append(out, in)
	}
	return out, nil
}

// bpjsChecker adapts the platform VClaim client to the family module's port: a number BPJS does not know is an inactive card.
type bpjsChecker struct{ c *bpjs.Client }

func (b bpjsChecker) Check(ctx context.Context, number string) (familydomain.BPJSResult, error) {
	r, err := b.c.Check(ctx, number)
	if err != nil {
		return familydomain.BPJSResult{}, err
	}
	return familydomain.BPJSResult{Active: r.Active, Text: r.Text}, nil
}
