package main

import (
	"context"
	"errors"
	"time"

	billingdomain "github.com/sangmul/medikmu-backend/internal/billing/domain"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	documentsservice "github.com/sangmul/medikmu-backend/internal/documents/service"
	emergencydomain "github.com/sangmul/medikmu-backend/internal/emergency/domain"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	pharmacydomain "github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	pharmacyservice "github.com/sangmul/medikmu-backend/internal/pharmacy/service"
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

// emergencyPharmacy is the ER's port to the clinic's in-house pharmacy stock (#71).
type emergencyPharmacy struct{ svc *pharmacyservice.Service }

var _ emergencydomain.Pharmacy = emergencyPharmacy{}

func (p emergencyPharmacy) Enabled(ctx context.Context, facilityID string) (bool, error) {
	return p.svc.ClinicEnabled(ctx, facilityID)
}

func (p emergencyPharmacy) Product(ctx context.Context, facilityID, productID string) (emergencydomain.Product, error) {
	pr, err := p.svc.ClinicProduct(ctx, facilityID, productID)
	if errors.Is(err, pharmacydomain.ErrProductNotFound) {
		return emergencydomain.Product{}, emergencydomain.ErrProductNotFound
	}
	if err != nil {
		return emergencydomain.Product{}, err
	}
	return emergencydomain.Product{ID: pr.ID, Name: pr.Name, Strength: pr.Strength, Unit: pr.Unit, Price: pr.Price, Controlled: pr.Controlled}, nil
}

func (p emergencyPharmacy) CheckWitness(ctx context.Context, facilityID, giverID, witnessID string) error {
	err := p.svc.ClinicWitness(ctx, facilityID, giverID, witnessID)
	switch {
	case errors.Is(err, pharmacydomain.ErrWitnessRequired):
		return emergencydomain.ErrWitnessRequired
	case errors.Is(err, pharmacydomain.ErrWitnessInvalid):
		return emergencydomain.ErrWitnessInvalid
	}
	return err
}

func (p emergencyPharmacy) Use(ctx context.Context, facilityID, userID string, u emergencydomain.StockUse) ([]emergencydomain.Allocation, error) {
	allocs, err := p.svc.UseClinicStock(ctx, facilityID, userID, pharmacydomain.UseInput{ProductID: u.ProductID, Name: u.Name, Qty: u.Qty, Ref: u.Ref, Reason: u.Reason, WitnessID: u.WitnessID})
	var short *pharmacydomain.ShortageError
	if errors.As(err, &short) {
		have := 0
		for _, it := range short.Items {
			have = it.Have
		}
		return nil, &emergencydomain.StockError{Have: have, Unit: u.Unit}
	}
	if err != nil {
		return nil, err
	}
	out := make([]emergencydomain.Allocation, len(allocs))
	for i, a := range allocs {
		out[i] = emergencydomain.Allocation{BatchID: a.BatchID, BatchNo: a.BatchNo, Expiry: a.Expiry, Qty: a.Qty, UnitCost: a.UnitCost}
	}
	return out, nil
}

func (p emergencyPharmacy) Return(ctx context.Context, facilityID, userID string, r emergencydomain.StockReturn) error {
	items := make([]pharmacydomain.UseReturn, len(r.Items))
	for i, a := range r.Items {
		items[i] = pharmacydomain.UseReturn{BatchID: a.BatchID, Qty: a.Qty, UnitCost: a.UnitCost}
	}
	return p.svc.ReturnClinicStock(ctx, facilityID, userID, r.Ref, r.Reason, r.WitnessID, items)
}

func (p emergencyPharmacy) Stock(ctx context.Context, facilityID string) ([]emergencydomain.StockRow, error) {
	rows, err := p.svc.ClinicStock(ctx, facilityID)
	if err != nil {
		return nil, err
	}
	out := make([]emergencydomain.StockRow, len(rows))
	for i, r := range rows {
		pr := r.Product
		out[i] = emergencydomain.StockRow{Product: emergencydomain.Product{ID: pr.ID, Name: pr.Name, Strength: pr.Strength, Unit: pr.Unit, Price: pr.Price, Controlled: pr.Controlled},
			Qty: pr.SellableQty, Status: pr.Status(), MinStock: pr.MinStock, NearestExpiry: r.NearestExpiry, ExpiringSoon: r.ExpiringSoon, ExpiredQty: r.ExpiredQty}
	}
	return out, nil
}

// emergencyBilling is the ER's port to billing: the bill of a case is a bill of type er_case.
type emergencyBilling struct {
	svc      *billingservice.Service
	patients *patientsservice.Service
}

var _ emergencydomain.Billing = emergencyBilling{}

func erBillInfo(b billingdomain.Bill) emergencydomain.BillInfo {
	t := b.Totals()
	out := emergencydomain.BillInfo{ID: b.ID, Number: b.Number, Status: b.Status, BPJS: b.BPJS, Total: t.Total, Covered: t.Covered, Payable: t.Payable, Lines: make([]emergencydomain.BillLine, len(b.Lines))}
	for i, l := range b.Lines {
		out.Lines[i] = emergencydomain.BillLine{ID: l.ID, Kind: l.Kind, Label: l.Label, Ref: l.Ref, SourceID: l.SourceID, Amount: l.Amount, Covered: l.Covered}
	}
	return out
}

func (b emergencyBilling) Covered(ctx context.Context, a emergencydomain.Actor, patientID string) (bool, error) {
	pt, err := b.patients.Get(ctx, authctx.Principal{UserID: a.UserID, FacilityID: a.FacilityID, Role: a.Role}, patientID)
	if errors.Is(err, patientsdomain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return pt.PaymentType == "bpjs", nil
}

func (b emergencyBilling) Bill(ctx context.Context, facilityID, caseID string) (emergencydomain.BillInfo, bool, error) {
	bill, err := b.svc.ByRef(ctx, facilityID, caseID)
	if errors.Is(err, billingdomain.ErrBillNotFound) {
		return emergencydomain.BillInfo{}, false, nil
	}
	if err != nil {
		return emergencydomain.BillInfo{}, false, err
	}
	return erBillInfo(bill), true, nil
}

func (b emergencyBilling) Charge(ctx context.Context, a emergencydomain.Actor, c emergencydomain.BillCase, l emergencydomain.ChargeLine) (emergencydomain.BillInfo, error) {
	who := authctx.Principal{UserID: a.UserID, FacilityID: a.FacilityID, Role: a.Role}
	bill, err := b.svc.ByRef(ctx, a.FacilityID, c.ID)
	if errors.Is(err, billingdomain.ErrBillNotFound) {
		bill, err = b.svc.OpenRef(ctx, who, billingservice.RefBill{RefType: billingdomain.RefERCase, RefID: c.ID, PatientID: c.PatientID, PatientName: c.Name, AgeLabel: c.Age,
			DoctorID: c.DoctorID, DoctorName: c.DoctorName, Date: c.ArrivedAt.In(jakarta()).Format("2006-01-02"), BPJS: c.BPJS})
	}
	if err != nil {
		return emergencydomain.BillInfo{}, err
	}
	rl := billingservice.RefLine{Kind: l.Kind, Label: l.Label, Ref: l.Ref, Amount: l.Amount, Covered: bill.BPJS}
	if l.SourceID != "" {
		rl.SourceModule, rl.SourceID = "emergency", l.SourceID
	}
	out, _, err := b.svc.ChargeRef(ctx, who, bill.ID, []billingservice.RefLine{rl})
	if errors.Is(err, billingdomain.ErrAlreadyPaid) {
		return emergencydomain.BillInfo{}, emergencydomain.ErrBillClosed
	}
	if err != nil {
		return emergencydomain.BillInfo{}, err
	}
	return erBillInfo(out), nil
}

func (b emergencyBilling) RemoveLine(ctx context.Context, a emergencydomain.Actor, billID, lineID, _ string) error {
	_, err := b.svc.RemoveRefLine(ctx, authctx.Principal{UserID: a.UserID, FacilityID: a.FacilityID, Role: a.Role}, billID, lineID, "emergency")
	switch {
	case errors.Is(err, billingdomain.ErrAlreadyPaid):
		return emergencydomain.ErrBillPaid
	case errors.Is(err, billingdomain.ErrLineNotFound):
		return nil // the line is already gone
	}
	return err
}
