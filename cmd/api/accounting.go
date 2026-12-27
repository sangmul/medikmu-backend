package main

import (
	"context"
	"fmt"
	"time"

	accountingdomain "github.com/sangmul/medikmu-backend/internal/accounting/domain"
	accountinghttp "github.com/sangmul/medikmu-backend/internal/accounting/http"
	accountingservice "github.com/sangmul/medikmu-backend/internal/accounting/service"
	billingdomain "github.com/sangmul/medikmu-backend/internal/billing/domain"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	pharmacyservice "github.com/sangmul/medikmu-backend/internal/pharmacy/service"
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

// accountingInventory gives accounting the pharmacy's stock through the pharmacy service. Every facility gets it: one without
// stock or without a pharmacy answers with zeros and no differences, never an error.
type accountingInventory struct{ svc *pharmacyservice.Service }

var _ accountingdomain.Inventory = accountingInventory{}

func (a accountingInventory) Value(ctx context.Context, facilityID string, asOf time.Time) (accountingdomain.StockValue, error) {
	v, err := a.svc.BooksStockValue(ctx, facilityID, asOf)
	if err != nil {
		return accountingdomain.StockValue{}, err
	}
	out := accountingdomain.StockValue{Total: v.Total, Products: v.Products, Batches: v.Batches, WithoutCost: v.WithoutCost,
		ExpiringAmount: v.ExpiringAmount, ExpiringProducts: v.ExpiringProducts, Within30: v.ExpiringBatch30}
	for _, g := range v.ByGroup {
		out.ByGroup = append(out.ByGroup, accountingdomain.GroupValue{Group: g.Group, Amount: g.Amount})
	}
	return out, nil
}

func (a accountingInventory) CountDifferences(ctx context.Context, facilityID string, from, to time.Time) ([]accountingdomain.Movement, error) {
	ms, err := a.svc.CountMovements(ctx, facilityID, from, to)
	if err != nil {
		return nil, err
	}
	out := make([]accountingdomain.Movement, len(ms))
	for i, m := range ms {
		out[i] = accountingdomain.Movement{ID: m.ID, Date: m.At.In(wib).Format(accountingdomain.DateLayout), Product: m.Product, Batch: m.Batch, Qty: m.Qty, UnitCost: m.UnitCost}
	}
	return out, nil
}

// ControlledSigned: the controlled drugs book of a month counts as signed when the pharmacist and a witness counted the
// controlled stock in that month (the count is signed by both). A facility without controlled drugs has nothing to sign.
func (a accountingInventory) ControlledSigned(ctx context.Context, facilityID, month string) (bool, string, error) {
	start, err := time.ParseInLocation("2006-01", month, wib)
	if err != nil {
		return false, "", fmt.Errorf("month %q: %w", month, err)
	}
	has, last, err := a.svc.ControlledBook(ctx, facilityID, start, start.AddDate(0, 1, 0))
	if err != nil {
		return false, "", err
	}
	switch {
	case !has:
		return true, "No controlled drugs in this facility.", nil
	case last == nil:
		return false, "No witnessed count of the controlled drugs this month yet.", nil
	}
	return true, "Controlled drugs counted and signed by the pharmacist and a witness on " + last.In(wib).Format(accountingdomain.DateLayout) + ".", nil
}

var wib = time.FixedZone("WIB", 7*3600)

func accountingMount(svc *accountingservice.Service, verify httpx.TokenVerifier) httpx.Mount {
	return accountinghttp.New(svc, verify).Mount
}
