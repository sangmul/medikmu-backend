package main

import (
	"context"
	"errors"
	"time"

	billingdomain "github.com/sangmul/medikmu-backend/internal/billing/domain"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	dashboarddomain "github.com/sangmul/medikmu-backend/internal/dashboard/domain"
	documentsservice "github.com/sangmul/medikmu-backend/internal/documents/service"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	inpatientdomain "github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	inpatientservice "github.com/sangmul/medikmu-backend/internal/inpatient/service"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	pharmacydomain "github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	pharmacyservice "github.com/sangmul/medikmu-backend/internal/pharmacy/service"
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

func (f inpatientFacilities) Profile(ctx context.Context, facilityID string) (inpatientdomain.Profile, error) {
	fac, err := f.svc.Current(ctx, authctx.Principal{FacilityID: facilityID, Role: "admin"})
	if err != nil {
		return inpatientdomain.Profile{}, err
	}
	return inpatientdomain.Profile{Name: fac.Name, Address: fac.Address, Phone: fac.Phone}, nil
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
	return inpatientdomain.Snapshot{PatientID: pt.ID, Name: pt.FullName, Age: documentsservice.AgeLabel(pt.BirthDate, time.Now()), Sex: pt.Sex, Allergies: pt.Allergies, MRN: pt.MRN, BPJS: pt.PaymentType == "bpjs"}, nil
}

// inpatientBilling is the inpatient module's port to billing: the bill of an admission is a bill of type admission, opened by the
// first charge and paid at the cashier like any other bill.
type inpatientBilling struct{ svc *billingservice.Service }

var _ inpatientdomain.Billing = inpatientBilling{}

func billInfo(b billingdomain.Bill) inpatientdomain.BillInfo {
	t := b.Totals()
	out := inpatientdomain.BillInfo{ID: b.ID, Number: b.Number, Status: b.Status, BPJS: b.BPJS, Total: t.Total, Covered: t.Covered, Payable: t.Payable,
		Lines: make([]inpatientdomain.BillLine, len(b.Lines))}
	for i, l := range b.Lines {
		out.Lines[i] = inpatientdomain.BillLine{ID: l.ID, Kind: l.Kind, Label: l.Label, Ref: l.Ref, Date: l.Date, Amount: l.Amount, Covered: l.Covered}
	}
	return out
}

func (b inpatientBilling) Bill(ctx context.Context, facilityID, admissionID string) (inpatientdomain.BillInfo, bool, error) {
	bill, err := b.svc.ByRef(ctx, facilityID, admissionID)
	if errors.Is(err, billingdomain.ErrBillNotFound) {
		return inpatientdomain.BillInfo{}, false, nil
	}
	if err != nil {
		return inpatientdomain.BillInfo{}, false, err
	}
	return billInfo(bill), true, nil
}

func (b inpatientBilling) Charge(ctx context.Context, a inpatientdomain.Actor, adm inpatientdomain.Admission, lines []inpatientdomain.ChargeLine) (inpatientdomain.BillInfo, int, error) {
	who := authctx.Principal{UserID: a.UserID, FacilityID: a.FacilityID, Role: a.Role}
	bill, err := b.svc.ByRef(ctx, a.FacilityID, adm.ID)
	if errors.Is(err, billingdomain.ErrBillNotFound) {
		doctor := adm.DoctorID
		if doctor == "" {
			doctor = adm.AdmittedByID
		}
		bill, err = b.svc.OpenRef(ctx, who, billingservice.RefBill{RefType: billingdomain.RefAdmission, RefID: adm.ID, PatientID: adm.PatientID, PatientName: adm.Name,
			AgeLabel: adm.Age, DoctorID: doctor, DoctorName: adm.DoctorName, Date: adm.AdmittedAt.In(jakarta()).Format("2006-01-02"), BPJS: adm.BPJS})
	}
	if err != nil {
		return inpatientdomain.BillInfo{}, 0, err
	}
	rl := make([]billingservice.RefLine, len(lines))
	for i, l := range lines {
		rl[i] = billingservice.RefLine{Kind: l.Kind, Label: l.Label, Ref: l.Ref, Date: l.Date, Amount: l.Amount, Covered: bill.BPJS}
		if l.SourceID != "" {
			rl[i].SourceModule, rl[i].SourceID = "inpatient", l.SourceID
		}
	}
	out, added, err := b.svc.ChargeRef(ctx, who, bill.ID, rl)
	if errors.Is(err, billingdomain.ErrAlreadyPaid) {
		return inpatientdomain.BillInfo{}, 0, inpatientdomain.ErrBillClosed
	}
	if err != nil {
		return inpatientdomain.BillInfo{}, 0, err
	}
	return billInfo(out), added, nil
}

func jakarta() *time.Location {
	if loc, err := time.LoadLocation("Asia/Jakarta"); err == nil {
		return loc
	}
	return time.FixedZone("WIB", 7*3600)
}

// inpatientPharmacy is the ward's port to the clinic pharmacy: the catalogue and the FEFO stock of the same facility (#66).
type inpatientPharmacy struct{ svc *pharmacyservice.Service }

var _ inpatientdomain.Pharmacy = inpatientPharmacy{}

func (p inpatientPharmacy) Product(ctx context.Context, facilityID, id string) (inpatientdomain.MedProduct, bool, error) {
	pr, err := p.svc.WardProduct(ctx, facilityID, id)
	if errors.Is(err, pharmacydomain.ErrProductNotFound) {
		return inpatientdomain.MedProduct{}, false, nil
	}
	if err != nil {
		return inpatientdomain.MedProduct{}, false, err
	}
	return inpatientdomain.MedProduct{ID: pr.ID, Name: pr.Name, Strength: pr.Strength, Group: pr.Group, Unit: pr.Unit, Price: pr.Price, Controlled: pr.Controlled, Active: pr.Active}, true, nil
}

func (p inpatientPharmacy) Deduct(ctx context.Context, a inpatientdomain.Actor, d inpatientdomain.WardDeduct) ([]inpatientdomain.DoseAlloc, error) {
	allocs, err := p.svc.WardDeduct(ctx, a.FacilityID, a.UserID, d.ProductID, d.Name, d.Qty, d.Ref, d.Reason, d.WitnessID)
	var short *pharmacydomain.ShortageError
	if errors.As(err, &short) {
		have := 0
		if len(short.Items) > 0 {
			have = short.Items[0].Have
		}
		return nil, &inpatientdomain.InsufficientStockError{Have: have}
	}
	if err != nil {
		return nil, err
	}
	out := make([]inpatientdomain.DoseAlloc, len(allocs))
	for i, al := range allocs {
		out[i] = inpatientdomain.DoseAlloc{BatchID: al.BatchID, BatchNo: al.BatchNo, Expiry: al.Expiry, Qty: al.Qty, UnitCost: al.UnitCost}
	}
	return out, nil
}

// inpatientDoseBilling books ward doses on the stay's bill. The bill is opened before the dose transaction starts; the line then joins that
// transaction (billing.Service.ChargeRefJoined) so the dose, the stock and the charge commit together.
type inpatientDoseBilling struct{ svc *billingservice.Service }

var _ inpatientdomain.DoseBilling = inpatientDoseBilling{}

func (b inpatientDoseBilling) Open(ctx context.Context, a inpatientdomain.Actor, adm inpatientdomain.Admission) (inpatientdomain.BillRef, error) {
	who := authctx.Principal{UserID: a.UserID, FacilityID: a.FacilityID, Role: a.Role}
	bill, err := b.svc.ByRef(ctx, a.FacilityID, adm.ID)
	if errors.Is(err, billingdomain.ErrBillNotFound) {
		doctor := adm.DoctorID
		if doctor == "" {
			doctor = adm.AdmittedByID
		}
		bill, err = b.svc.OpenRef(ctx, who, billingservice.RefBill{RefType: billingdomain.RefAdmission, RefID: adm.ID, PatientID: adm.PatientID, PatientName: adm.Name,
			AgeLabel: adm.Age, DoctorID: doctor, DoctorName: adm.DoctorName, Date: adm.AdmittedAt.In(jakarta()).Format("2006-01-02"), BPJS: adm.BPJS})
	}
	if err != nil {
		return inpatientdomain.BillRef{}, err
	}
	if bill.Status == billingdomain.StatusPaid {
		return inpatientdomain.BillRef{}, inpatientdomain.ErrBillClosed
	}
	return inpatientdomain.BillRef{ID: bill.ID, BPJS: bill.BPJS}, nil
}

func (b inpatientDoseBilling) Charge(ctx context.Context, a inpatientdomain.Actor, bill inpatientdomain.BillRef, l inpatientdomain.ChargeLine) (string, error) {
	who := authctx.Principal{UserID: a.UserID, FacilityID: a.FacilityID, Role: a.Role}
	id, err := b.svc.ChargeRefJoined(ctx, who, bill.ID, billingservice.RefLine{Kind: l.Kind, Label: l.Label, Ref: l.Ref, Date: l.Date, Amount: l.Amount, Covered: bill.BPJS,
		SourceModule: "inpatient", SourceID: l.SourceID})
	if errors.Is(err, billingdomain.ErrAlreadyPaid) {
		return "", inpatientdomain.ErrBillClosed
	}
	return id, err
}

// dashboardInpatient gives the hospital dashboard the admissions and discharges per day.
type dashboardInpatient struct{ svc *inpatientservice.Service }

var _ dashboarddomain.Inpatient = dashboardInpatient{}

func (d dashboardInpatient) Flow(ctx context.Context, facilityID string, from, to time.Time, loc *time.Location) ([]dashboarddomain.FlowDay, error) {
	days, err := d.svc.Flow(ctx, facilityID, from, to, loc)
	if err != nil {
		return nil, err
	}
	out := make([]dashboarddomain.FlowDay, len(days))
	for i, x := range days {
		out[i] = dashboarddomain.FlowDay{Date: x.Date, Admitted: x.Admitted, Discharged: x.Discharged}
	}
	return out, nil
}
