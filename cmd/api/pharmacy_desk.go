package main

import (
	"context"
	"errors"

	billingdomain "github.com/sangmul/medikmu-backend/internal/billing/domain"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	pharmacydomain "github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	rxdomain "github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	rxservice "github.com/sangmul/medikmu-backend/internal/prescriptions/service"
)

// pharmacyDesk adapts the prescriptions service to the pharmacy module's RxDesk port (#61): the pickup desk reads the prescription
// and hands it over through the prescriptions module's own state machine, and the errors come back in the pharmacy's terms.
type pharmacyDesk struct{ rx *rxservice.Service }

var _ pharmacydomain.RxDesk = (*pharmacyDesk)(nil)

func deskErr(err error) error {
	var it *rxdomain.InvalidTransitionError
	var ve *rxdomain.ValidationError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &it):
		return &pharmacydomain.InvalidTransitionError{From: it.From, To: it.To}
	case errors.Is(err, rxdomain.ErrNotFound):
		return pharmacydomain.ErrRxNotFound
	case errors.Is(err, rxdomain.ErrPharmacistRequired):
		return pharmacydomain.ErrPharmacistRequired
	case errors.Is(err, rxdomain.ErrForbidden):
		return pharmacydomain.ErrForbidden
	case errors.Is(err, rxdomain.ErrIDNotChecked):
		return pharmacydomain.ErrCollectorIDUnchecked
	case errors.As(err, &ve):
		return &pharmacydomain.ValidationError{Fields: ve.Fields}
	}
	return err
}

func (d *pharmacyDesk) view(p rxdomain.PharmacyRx) pharmacydomain.RxView {
	v := pharmacydomain.RxView{ID: p.ID, Number: p.Number, Status: p.Status, PatientID: p.PatientID, PatientName: p.Patient.FullName, VisitID: p.VisitID,
		PrescriberFacilityID: p.PrescriberFacilityID, BPJS: p.Patient.PaymentType == "bpjs"}
	for _, it := range p.Items {
		v.Items = append(v.Items, pharmacydomain.RxItem{Name: it.Name, MedicineCode: it.MedicineCode, Qty: it.Count(), Compound: it.Compound != nil})
	}
	return v
}

func (d *pharmacyDesk) Get(ctx context.Context, who authctx.Principal, id string) (pharmacydomain.RxView, error) {
	p, err := d.rx.PharmacyGet(ctx, who, id)
	if err != nil {
		return pharmacydomain.RxView{}, deskErr(err)
	}
	return d.view(p), nil
}

func (d *pharmacyDesk) Collect(ctx context.Context, who authctx.Principal, id string, in pharmacydomain.RxCollect, hook func(ctx context.Context, rx pharmacydomain.RxView) error) (pharmacydomain.RxCollected, error) {
	p, err := d.rx.CollectWith(ctx, who, id, rxservice.ActionRequest{CollectedBy: in.Relation, CollectorName: in.Name, IDChecked: in.IDChecked},
		func(ctx context.Context, p rxdomain.PharmacyRx) error { return hook(ctx, d.view(p)) })
	if err != nil {
		return pharmacydomain.RxCollected{}, deskErr(err)
	}
	by := ""
	if in.Relation == pharmacydomain.RelationOther {
		by = in.Name
	}
	return pharmacydomain.RxCollected{ID: p.ID, Status: p.Status, CollectedBy: by}, nil
}

// pharmacyBilling adapts the billing service to the pharmacy module's VisitBilling port.
type pharmacyBilling struct{ svc *billingservice.Service }

var _ pharmacydomain.VisitBilling = (*pharmacyBilling)(nil)

func (b pharmacyBilling) Charge(ctx context.Context, facilityID, visitID, sourceID, label, ref, note string, amount int64, covered bool) (string, error) {
	got, err := b.svc.ChargeVisit(ctx, facilityID, visitID, billingservice.ModuleLine{Kind: billingdomain.KindMedicine, Label: label, Ref: ref, Note: note, Amount: amount,
		Covered: covered, Module: "pharmacy", SourceID: sourceID})
	switch {
	case errors.Is(err, billingdomain.ErrAlreadyPaid):
		return "", pharmacydomain.ErrVisitBillPaid
	case errors.Is(err, billingdomain.ErrBillNotFound), errors.Is(err, billingdomain.ErrVisitNotFound):
		return "", pharmacydomain.ErrVisitNotFound
	case err != nil:
		return "", err
	}
	return got.LineID, nil
}

func (b pharmacyBilling) Status(ctx context.Context, facilityID, visitID string) (string, error) {
	return b.svc.VisitBillStatus(ctx, facilityID, visitID)
}

// pharmacyIdentity answers the receipt's letterhead from the facilities module.
type pharmacyIdentity struct{ facilities *facilitiesservice.Service }

var _ pharmacydomain.Identity = pharmacyIdentity{}

func (p pharmacyIdentity) Letterhead(ctx context.Context, facilityID string) (pharmacydomain.Letterhead, error) {
	f, err := p.facilities.Current(ctx, authctx.Principal{FacilityID: facilityID, Role: "admin"})
	if err != nil {
		return pharmacydomain.Letterhead{}, err
	}
	return pharmacydomain.Letterhead{Name: f.Name, Address: f.Address, Phone: f.Phone, License: f.SIANumber}, nil
}
