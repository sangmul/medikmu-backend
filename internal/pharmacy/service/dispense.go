package service

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// WithDesk connects the prescriptions module (the pickup desk).
func WithDesk(d domain.RxDesk) Option { return func(s *Service) { s.desk = d } }

// WithVisitBilling connects the billing module (medicines charged to the visit bill).
func WithVisitBilling(b domain.VisitBilling) Option { return func(s *Service) { s.billing = b } }

// WithIdentity connects the facilities module (the letterhead of a receipt).
func WithIdentity(i domain.Identity) Option { return func(s *Service) { s.identity = i } }

// ErrCollectorNoteRequired is a hand-over to someone else without writing who.
var ErrCollectorNoteRequired = errors.New("collector note required")

// ErrDeskDown is a hand-over before the prescriptions module is connected.
var ErrDeskDown = errors.New("pickup desk unavailable")

// DispenseInput is POST /pharmacy/prescriptions/{id}/dispense.
type DispenseInput struct {
	Relation      string // patient_or_guardian | other
	CollectorName string
	IDChecked     bool
	Covered       bool
	Billed        bool
	Method        string
	Paid          int64
	Fees          []domain.SaleFee
	BillingNote   string
	WitnessID     string
}

// DispenseResult is the hand-over.
type DispenseResult struct {
	Rx              domain.RxCollected
	Sale            *domain.Sale
	VisitBillLineID string
}

func (s *Service) desker(ctx context.Context, who authctx.Principal) error {
	if err := s.access(ctx, who, PH, AD, ST); err != nil {
		return err
	}
	if who.Role == ST {
		return s.RequirePharmacist(ctx, who)
	}
	return nil
}

// Dispense hands a ready prescription over: it takes the stock FEFO, writes the sale, books the visit bill line and marks the prescription
// collected, in one transaction. Nothing changes when any step fails.
func (s *Service) Dispense(ctx context.Context, who authctx.Principal, rxID string, in DispenseInput) (DispenseResult, error) {
	if s.desk == nil {
		return DispenseResult{}, ErrDeskDown
	}
	if err := s.desker(ctx, who); err != nil {
		return DispenseResult{}, err
	}
	if !uuidRe.MatchString(rxID) {
		return DispenseResult{}, domain.ErrRxNotFound
	}
	f := map[string]string{}
	in.CollectorName = strings.TrimSpace(in.CollectorName)
	switch in.Relation {
	case domain.RelationPatient:
		in.CollectorName = ""
	case domain.RelationOther:
		if n := utf8.RuneCountInString(in.CollectorName); n < domain.MinCollectorName {
			return DispenseResult{}, ErrCollectorNoteRequired
		} else if n > domain.MaxCollectorName {
			f["collector.name"] = "terlalu panjang"
		}
	default:
		f["collector.relation"] = "harus patient_or_guardian atau other"
	}
	if len(in.Fees) > domain.MaxFees {
		f["fees"] = "terlalu banyak"
	}
	fees := make([]domain.SaleFee, 0, len(in.Fees))
	for _, fe := range in.Fees {
		label := strings.TrimSpace(fe.Label)
		if n := utf8.RuneCountInString(label); n < 1 || n > domain.MaxFeeLabelRunes {
			f["fees"] = "label 1 sampai 120 karakter"
		}
		if fe.Amount < 1 || fe.Amount > domain.MaxFeeAmount {
			f["fees"] = "jumlah harus bilangan bulat lebih dari 0"
		}
		fees = append(fees, domain.SaleFee{Label: label, Amount: fe.Amount})
	}
	in.BillingNote = strings.TrimSpace(in.BillingNote)
	if utf8.RuneCountInString(in.BillingNote) > domain.MaxBillingNote {
		f["billing_note"] = "terlalu panjang"
	}
	if in.Covered && in.Billed {
		f["payment"] = "pilih ditanggung BPJS atau ditagihkan ke kunjungan, tidak keduanya"
	}
	if !in.Covered && !in.Billed && in.Method != domain.MethodCash && in.Method != domain.MethodQRIS && in.Method != domain.MethodDebit {
		f["payment.method"] = "harus cash, qris, atau debit"
	}
	if in.Paid < 0 || in.Paid > domain.MaxFeeAmount {
		f["payment.paid"] = "tidak valid"
	}
	if len(f) > 0 {
		return DispenseResult{}, &domain.ValidationError{Fields: f}
	}
	if !in.IDChecked {
		return DispenseResult{}, domain.ErrCollectorIDUnchecked
	}

	var sale domain.Sale
	var patientID string
	collected, err := s.desk.Collect(ctx, who, rxID, domain.RxCollect{Relation: in.Relation, Name: in.CollectorName, IDChecked: in.IDChecked}, func(ctx context.Context, rx domain.RxView) error {
		patientID = rx.PatientID
		plan, err := s.PlanRx(ctx, who.FacilityID, rx.Items)
		if err != nil {
			return err
		}
		lines := make([]domain.Line, len(plan.Lines))
		ids := make([]string, len(plan.Lines))
		for i, l := range plan.Lines {
			lines[i] = domain.Line{ProductID: l.ProductID, Name: l.Name, Qty: l.Qty}
			ids[i] = l.ProductID
		}
		witness := ""
		for _, l := range plan.Lines {
			if l.Controlled {
				if err := s.checkWitness(ctx, who, in.WitnessID); err != nil {
					return err
				}
				witness = in.WitnessID
				break
			}
		}
		if in.Billed && (rx.VisitID == "" || rx.PrescriberFacilityID != who.FacilityID) {
			return domain.ErrVisitNotFound // only an in-clinic pharmacy bills the visit
		}
		si := domain.SaleInput{Source: domain.SourcePrescription, PrescriptionID: rx.ID, RxNumber: rx.Number, Customer: rx.PatientName, PatientID: rx.PatientID, Method: in.Method,
			Lines: lines, Fees: fees, Paid: in.Paid, Covered: in.Covered, Billed: in.Billed, BillingNote: in.BillingNote, WitnessID: witness, Today: s.today(),
			NoSale: len(lines) == 0 && len(fees) == 0}
		if in.Billed {
			si.OnNumber = func(ctx context.Context, number string, value int64) (string, error) {
				return s.billing.Charge(ctx, who.FacilityID, rx.VisitID, rx.ID, "Obat "+rx.Number, number, in.BillingNote, value, rx.BPJS)
			}
			if s.billing == nil {
				return domain.ErrVisitNotFound
			}
		}
		out, _, err := s.store.CompleteSale(ctx, who.FacilityID, who.UserID, si)
		sale = out
		return err
	})
	if err != nil {
		return DispenseResult{}, err
	}
	res := DispenseResult{Rx: collected}
	meta := map[string]any{"prescription_id": rxID}
	if sale.ID != "" {
		res.Sale, res.VisitBillLineID = &sale, sale.VisitBillLineID
		meta["sale_id"] = sale.ID
	}
	// The audit row holds ids only: no name, no amount, no medicine.
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role, Action: "pharmacy.dispense", Resource: "prescription", ResourceID: rxID, PatientID: patientID, Metadata: meta}); err != nil {
		return res, err
	}
	return res, nil
}

// Preview is what the pickup panel shows before the hand-over. Nothing is changed.
type Preview struct {
	Plan         domain.RxPlan
	Allocations  []domain.Allocation
	NeedsWitness bool
	DefaultMode  string // here | bill
	Visit        *PreviewVisit
	BPJSPatient  bool
}

// PreviewVisit is the visit bill of the prescription's visit.
type PreviewVisit struct{ ID, BillStatus string }

// DispensePreview plans the hand-over: lines, FEFO batches, shortages, what is not matched, the catalogue value.
func (s *Service) DispensePreview(ctx context.Context, who authctx.Principal, rxID string) (Preview, error) {
	if s.desk == nil {
		return Preview{}, ErrDeskDown
	}
	if err := s.access(ctx, who, PH, AD, ST); err != nil {
		return Preview{}, err
	}
	if !uuidRe.MatchString(rxID) {
		return Preview{}, domain.ErrRxNotFound
	}
	rx, err := s.desk.Get(ctx, who, rxID)
	if err != nil {
		return Preview{}, err
	}
	plan, err := s.PlanRx(ctx, who.FacilityID, rx.Items)
	if err != nil {
		return Preview{}, err
	}
	out := Preview{Plan: plan, BPJSPatient: rx.BPJS, DefaultMode: "here"}
	for _, l := range plan.Lines {
		out.NeedsWitness = out.NeedsWitness || l.Controlled
	}
	if len(plan.Lines) > 0 && len(plan.Shortages) == 0 {
		lines := make([]domain.Line, len(plan.Lines))
		for i, l := range plan.Lines {
			lines[i] = domain.Line{ProductID: l.ProductID, Name: l.Name, Qty: l.Qty}
		}
		if out.Allocations, err = s.store.Allocate(ctx, who.FacilityID, lines, s.today()); err != nil {
			return Preview{}, err
		}
	}
	billing, _, _, found, err := s.store.GetSettings(ctx, who.FacilityID)
	if err != nil {
		return Preview{}, err
	}
	if found && billing == domain.BillingCombined {
		out.DefaultMode = "bill"
	}
	if s.billing != nil && rx.VisitID != "" && rx.PrescriberFacilityID == who.FacilityID {
		st, err := s.billing.Status(ctx, who.FacilityID, rx.VisitID)
		if err != nil {
			return Preview{}, err
		}
		if st != "" {
			out.Visit = &PreviewVisit{ID: rx.VisitID, BillStatus: st}
		}
	}
	return out, nil
}

// Receipt is GET /pharmacy/sales/{id}/receipt.
type Receipt struct {
	Pharmacy   domain.Letterhead
	Sale       domain.Sale
	FooterNote string
}

// SaleReceipt returns what a receipt prints. Printing is the client's.
func (s *Service) SaleReceipt(ctx context.Context, who authctx.Principal, id string) (Receipt, error) {
	if err := allow(who, PH, AD, ST, FI); err != nil {
		return Receipt{}, err
	}
	kind, err := s.enabled(ctx, who)
	if err != nil {
		return Receipt{}, err
	}
	if !uuidRe.MatchString(id) {
		return Receipt{}, domain.ErrSaleNotFound
	}
	sale, err := s.store.GetSale(ctx, who.FacilityID, id)
	if err != nil {
		return Receipt{}, err
	}
	out := Receipt{Sale: sale}
	if s.identity != nil {
		if out.Pharmacy, err = s.identity.Letterhead(ctx, who.FacilityID); err != nil {
			return Receipt{}, err
		}
	}
	billing, _, _, found, err := s.store.GetSettings(ctx, who.FacilityID)
	if err != nil {
		return Receipt{}, err
	}
	// Only a pharmacy that sits in a clinic or hospital has a cashier to point to; a standalone pharmacy never prints the note.
	if kind != domain.KindPharmacy && sale.Source == domain.SourcePrescription && sale.Method != domain.MethodVisitBill && (!found || billing == domain.BillingSeparate) {
		out.FooterNote = "Konsultasi dan laboratorium dibayar di kasir klinik."
	}
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role, Action: "pharmacy.receipt_read", Resource: "sale", ResourceID: sale.ID}); err != nil {
		return Receipt{}, err
	}
	return out, nil
}
