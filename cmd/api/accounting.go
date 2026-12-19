package main

import (
	"context"
	"time"

	accountingdomain "github.com/sangmul/medikmu-backend/internal/accounting/domain"
	accountinghttp "github.com/sangmul/medikmu-backend/internal/accounting/http"
	accountingservice "github.com/sangmul/medikmu-backend/internal/accounting/service"
	billingdomain "github.com/sangmul/medikmu-backend/internal/billing/domain"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// accountingBills reads paid bills for the books through the billing service.
type accountingBills struct{ svc *billingservice.Service }

var _ accountingdomain.Bills = accountingBills{}

func toPaidBills(in []billingdomain.Bill) []accountingdomain.PaidBill {
	out := make([]accountingdomain.PaidBill, 0, len(in))
	for _, b := range in {
		if b.Payment == nil {
			continue
		}
		pb := accountingdomain.PaidBill{ID: b.ID, Number: b.Number, PatientName: b.PatientName, PatientID: b.PatientID, VisitID: b.VisitID, Date: b.Date, DoctorID: b.DoctorID, PaidAt: b.Payment.PaidAt, Method: b.Payment.Method}
		for _, l := range b.Lines {
			pb.Lines = append(pb.Lines, accountingdomain.BillLine{Kind: l.Kind, Label: l.Label, Amount: l.Amount, Covered: l.Covered})
		}
		out = append(out, pb)
	}
	return out
}

func (a accountingBills) PaidBetween(ctx context.Context, facilityID string, from, to time.Time) ([]accountingdomain.PaidBill, error) {
	bs, err := a.svc.PaidBetween(ctx, facilityID, from, to)
	return toPaidBills(bs), err
}

func (a accountingBills) PaidByIDs(ctx context.Context, facilityID string, ids []string) ([]accountingdomain.PaidBill, error) {
	bs, err := a.svc.PaidByIDs(ctx, facilityID, ids)
	return toPaidBills(bs), err
}

func (a accountingBills) OpenCount(ctx context.Context, facilityID string) (int, error) {
	return a.svc.OpenCount(ctx, facilityID)
}

func (a accountingBills) Diagnoses(ctx context.Context, facilityID string, b accountingdomain.PaidBill) ([]accountingdomain.Dx, error) {
	ds, err := a.svc.VisitDiagnoses(ctx, facilityID, billingdomain.Bill{PatientID: b.PatientID, VisitID: b.VisitID})
	if err != nil {
		return nil, err
	}
	out := make([]accountingdomain.Dx, len(ds))
	for i, d := range ds {
		out[i] = accountingdomain.Dx{Code: d.Code, Title: d.Title, Primary: d.Primary}
	}
	return out, nil
}

func accountingMount(svc *accountingservice.Service, verify httpx.TokenVerifier) httpx.Mount {
	return accountinghttp.New(svc, verify).Mount
}
