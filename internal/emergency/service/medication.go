package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/emergency/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// WithMedication connects ER medication and charges (#71): the medicine store, the clinic pharmacy's stock and the billing module.
// Until it is called, those endpoints answer domain.ErrUnavailable.
func WithMedication(meds domain.MedStore, ph domain.Pharmacy, b domain.Billing) Option {
	return func(s *Service) { s.meds, s.pharm, s.bill = meds, ph, b }
}

var (
	chargers = []string{domain.RoleNurse, domain.RoleDoctor, domain.RoleFinance, domain.RoleAdmin}
	medRead  = []string{domain.RoleDoctor, domain.RoleNurse, domain.RoleAdmin}
	stockers = []string{domain.RoleDoctor, domain.RoleNurse, domain.RoleAdmin, domain.RolePharmacist, domain.RoleStaff}
)

func (s *Service) ready() error {
	if s.meds == nil || s.pharm == nil || s.bill == nil {
		return domain.ErrUnavailable
	}
	return nil
}

func actor(a authctx.Principal) domain.Actor {
	return domain.Actor{UserID: a.UserID, FacilityID: a.FacilityID, Role: a.Role}
}

func (s *Service) clinicPharmacy(ctx context.Context, a authctx.Principal) error {
	ok, err := s.pharm.Enabled(ctx, a.FacilityID)
	if err != nil {
		return fmt.Errorf("pharmacy: %w", err)
	}
	if !ok {
		return domain.ErrNoClinicPharmacy
	}
	return nil
}

func medLabel(name, strength string, qty int) string {
	l := strings.TrimSpace(name + " " + strength)
	r := []rune(l)
	if len(r) > 100 {
		l = string(r[:100])
	}
	return fmt.Sprintf("%s × %d", l, qty)
}

// BillView is the bill figures the endpoints show.
type BillView struct {
	ID, Number, Status      string
	Total, Covered, Payable int64
}

func billView(b domain.BillInfo) *BillView {
	return &BillView{ID: b.ID, Number: b.Number, Status: b.Status, Total: b.Total, Covered: b.Covered, Payable: b.Payable}
}

// GiveInput is POST /emergency/cases/{id}/medications.
type GiveInput struct {
	ProductID, Note, WitnessID string
	Qty                        int
	Charge                     bool
}

// GiveResult is the medicine given and, when charged, the bill.
type GiveResult struct {
	Medication domain.Medication
	Bill       *BillView
}

// GiveMedication gives a medicine from the clinic stock. The checks run in the order of the contract. The FEFO deduction, the movements, the
// medicine row, the bill line, the case note and the audit row are one transaction: a failure in any leaves no deduction.
func (s *Service) GiveMedication(ctx context.Context, a authctx.Principal, caseID string, in GiveInput) (GiveResult, error) {
	if err := gate(a, bedside); err != nil {
		return GiveResult{}, err
	}
	if err := s.ready(); err != nil {
		return GiveResult{}, err
	}
	if err := validID(caseID); err != nil {
		return GiveResult{}, err
	}
	c, err := s.store.Get(ctx, a.FacilityID, caseID)
	if err != nil {
		return GiveResult{}, err
	}
	if err := s.clinicPharmacy(ctx, a); err != nil {
		return GiveResult{}, err
	}
	if domain.Closed(c.Status) {
		return GiveResult{}, domain.ErrCaseClosed
	}
	if c.SeenAt == nil {
		return GiveResult{}, domain.ErrNotSeen
	}
	in.Note = strings.TrimSpace(in.Note)
	if in.Qty < 1 || in.Qty > domain.MaxMedQty {
		return GiveResult{}, fail("qty", "bilangan bulat 1 sampai 999")
	}
	if utf8.RuneCountInString(in.Note) > domain.MaxNote {
		return GiveResult{}, fail("note", "maksimal 200 karakter")
	}
	if !uuidRe.MatchString(in.ProductID) {
		return GiveResult{}, domain.ErrProductNotFound
	}
	p, err := s.pharm.Product(ctx, a.FacilityID, in.ProductID)
	if err != nil {
		return GiveResult{}, err
	}
	var witness *domain.Person
	if p.Controlled {
		switch {
		case in.WitnessID == "":
			return GiveResult{}, domain.ErrWitnessRequired
		case in.WitnessID == a.UserID:
			return GiveResult{}, domain.ErrWitnessSame
		case !uuidRe.MatchString(in.WitnessID):
			return GiveResult{}, domain.ErrWitnessInvalid
		}
		if err := s.pharm.CheckWitness(ctx, a.FacilityID, a.UserID, in.WitnessID); err != nil {
			return GiveResult{}, err
		}
		wn, err := s.staff.Name(ctx, a.FacilityID, in.WitnessID)
		if err != nil {
			return GiveResult{}, fmt.Errorf("staff: %w", err)
		}
		witness = &domain.Person{UserID: in.WitnessID, FullName: wn}
	}
	byName, err := s.name(ctx, a)
	if err != nil {
		return GiveResult{}, err
	}
	var bc domain.BillCase
	if in.Charge {
		if bc, err = s.billCase(ctx, a, c, byName); err != nil {
			return GiveResult{}, err
		}
	}
	var res GiveResult
	err = s.meds.InTx(ctx, a.FacilityID, caseID, func(ctx context.Context, tx domain.MedTx) error {
		cl := tx.Case()
		if domain.Closed(cl.Status) {
			return domain.ErrCaseClosed
		}
		if cl.SeenAt == nil {
			return domain.ErrNotSeen
		}
		reason := "Emergency use"
		if in.Note != "" {
			reason += ": " + in.Note
		}
		use := domain.StockUse{ProductID: p.ID, Name: p.Name, Unit: p.Unit, Qty: in.Qty, Ref: cl.Number, Reason: reason}
		if witness != nil {
			use.WitnessID = witness.UserID
		}
		allocs, err := s.pharm.Use(ctx, a.FacilityID, a.UserID, use)
		var short *domain.StockError
		if errors.As(err, &short) {
			return &domain.StockError{Have: short.Have, Unit: p.Unit}
		}
		if err != nil {
			return err
		}
		if in.Charge && p.Price <= 0 {
			return domain.ErrNoPrice
		}
		now := s.now()
		m, err := tx.Insert(ctx, domain.NewMedication{ProductID: p.ID, Name: p.Name, Strength: p.Strength, Unit: p.Unit, Qty: in.Qty, UnitPrice: p.Price, Allocations: allocs,
			At: now, By: domain.Person{UserID: a.UserID, FullName: byName}, Witness: witness, Note: in.Note})
		if err != nil {
			return err
		}
		if in.Charge {
			b, err := s.bill.Charge(ctx, actor(a), bc, domain.ChargeLine{Kind: "medicine", Label: medLabel(p.Name, p.Strength, in.Qty), Ref: cl.Number, SourceID: m.ID, Amount: p.Price * int64(in.Qty)})
			if err != nil {
				return err
			}
			for _, l := range b.Lines {
				if l.SourceID == m.ID {
					m.BillLineID = l.ID
				}
			}
			if m.BillLineID != "" {
				if err := tx.SetBillLine(ctx, m.ID, m.BillLineID); err != nil {
					return err
				}
			}
			res.Bill = billView(b)
		}
		text := "Medicine: " + strings.TrimSpace(p.Name+" "+p.Strength) + fmt.Sprintf(" × %d", in.Qty)
		if in.Note != "" {
			text += " (" + in.Note + ")"
		}
		if err := tx.AddNote(ctx, domain.Note{At: now, By: byName, Text: text + "."}); err != nil {
			return err
		}
		res.Medication = m
		return s.rec(ctx, a, "emergency.medication.given", cl.ID, cl.PatientID, map[string]any{"medication_id": m.ID, "product_id": p.ID, "qty": in.Qty, "charged": in.Charge})
	})
	if err != nil {
		return GiveResult{}, err
	}
	return res, nil
}

// billCase gathers what opening the case's bill needs (read before the transaction: it calls the patients module).
func (s *Service) billCase(ctx context.Context, a authctx.Principal, c domain.Case, actorName string) (domain.BillCase, error) {
	doctorID, err := s.meds.AttendedByID(ctx, a.FacilityID, c.ID)
	if err != nil {
		return domain.BillCase{}, err
	}
	name := c.AttendedBy
	if doctorID == "" {
		doctorID, name = a.UserID, actorName
	}
	bpjs := false
	if c.PatientID != "" {
		if bpjs, err = s.bill.Covered(ctx, actor(a), c.PatientID); err != nil {
			return domain.BillCase{}, fmt.Errorf("billing: %w", err)
		}
	}
	return domain.BillCase{ID: c.ID, Number: c.Number, PatientID: c.PatientID, Name: c.Name, Age: c.Age, DoctorID: doctorID, DoctorName: name, ArrivedAt: c.ArrivedAt, BPJS: bpjs}, nil
}

// ListMedications returns the medicines given to a case.
func (s *Service) ListMedications(ctx context.Context, a authctx.Principal, caseID string, includeVoided bool) ([]domain.Medication, error) {
	if err := gate(a, medRead); err != nil {
		return nil, err
	}
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := validID(caseID); err != nil {
		return nil, err
	}
	c, err := s.store.Get(ctx, a.FacilityID, caseID)
	if err != nil {
		return nil, err
	}
	out, err := s.meds.ListMedications(ctx, a.FacilityID, caseID, includeVoided)
	if err != nil {
		return nil, err
	}
	if err := s.rec(ctx, a, "emergency.medication.read", c.ID, c.PatientID, map[string]any{"count": len(out)}); err != nil {
		return nil, err
	}
	return out, nil
}

// VoidResult is the cancelled medicine and what went back to stock.
type VoidResult struct {
	Medication domain.Medication
	Restored   []domain.Allocation
}

// VoidMedication cancels a medicine given by mistake: the units go back to the batches they came from, the bill line leaves an open bill and
// the case notes it, in one transaction. A doctor may always void; a nurse only within 15 minutes of giving.
func (s *Service) VoidMedication(ctx context.Context, a authctx.Principal, caseID, medID, reason string) (VoidResult, error) {
	if err := gate(a, bedside); err != nil {
		return VoidResult{}, err
	}
	if err := s.ready(); err != nil {
		return VoidResult{}, err
	}
	if err := validID(caseID); err != nil {
		return VoidResult{}, err
	}
	if !uuidRe.MatchString(medID) {
		return VoidResult{}, domain.ErrMedicationNotFound
	}
	if _, err := s.store.Get(ctx, a.FacilityID, caseID); err != nil {
		return VoidResult{}, err
	}
	m, err := s.meds.GetMedication(ctx, a.FacilityID, caseID, medID)
	if err != nil {
		return VoidResult{}, err
	}
	if m.Voided != nil {
		return VoidResult{}, domain.ErrAlreadyVoided
	}
	reason = strings.TrimSpace(reason)
	if n := utf8.RuneCountInString(reason); n < 3 || n > domain.MaxNote {
		return VoidResult{}, fail("reason", "3 sampai 200 karakter")
	}
	if a.Role == domain.RoleNurse && s.now().Sub(m.At) > domain.VoidWindow {
		return VoidResult{}, domain.ErrVoidWindow
	}
	byName, err := s.name(ctx, a)
	if err != nil {
		return VoidResult{}, err
	}
	var res VoidResult
	err = s.meds.InTx(ctx, a.FacilityID, caseID, func(ctx context.Context, tx domain.MedTx) error {
		cl := tx.Case()
		m, err := tx.Lock(ctx, medID)
		if err != nil {
			return err
		}
		if m.Voided != nil {
			return domain.ErrAlreadyVoided
		}
		if m.BillLineID != "" {
			b, ok, err := s.bill.Bill(ctx, a.FacilityID, caseID)
			if err != nil {
				return fmt.Errorf("billing: %w", err)
			}
			if ok {
				if err := s.bill.RemoveLine(ctx, actor(a), b.ID, m.BillLineID, m.ID); err != nil {
					return err
				}
			}
		}
		ret := domain.StockReturn{Ref: cl.Number, Reason: "Emergency use voided: " + reason, Items: m.Allocations}
		if m.Witness != nil {
			ret.WitnessID = m.Witness.UserID
		}
		if err := s.pharm.Return(ctx, a.FacilityID, a.UserID, ret); err != nil {
			return err
		}
		now := s.now()
		v := domain.Voided{At: now, By: byName, Reason: reason}
		if err := tx.MarkVoided(ctx, m.ID, v); err != nil {
			return err
		}
		text := "Medicine voided: " + strings.TrimSpace(m.Name+" "+m.Strength) + fmt.Sprintf(" × %d (%s).", m.Qty, reason)
		if err := tx.AddNote(ctx, domain.Note{At: now, By: byName, Text: text}); err != nil {
			return err
		}
		m.Voided, m.BillLineID = &v, ""
		res = VoidResult{Medication: m, Restored: m.Allocations}
		return s.rec(ctx, a, "emergency.medication.voided", cl.ID, cl.PatientID, map[string]any{"medication_id": m.ID, "product_id": m.ProductID})
	})
	if err != nil {
		return VoidResult{}, err
	}
	return res, nil
}

// Stock is the emergency drug board.
func (s *Service) Stock(ctx context.Context, a authctx.Principal) ([]domain.StockRow, error) {
	if err := gate(a, stockers); err != nil {
		return nil, err
	}
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := s.clinicPharmacy(ctx, a); err != nil {
		return nil, err
	}
	return s.pharm.Stock(ctx, a.FacilityID)
}

// ServiceList is GET /emergency/services.
type ServiceList struct {
	Data          []domain.ErService
	ObservedHours int
}

// Services lists the ER services with their starting prices and the suggested quantity of the per-hour ones for a case (1 without one).
func (s *Service) Services(ctx context.Context, a authctx.Principal, caseID string) (ServiceList, error) {
	if err := gate(a, chargers); err != nil {
		return ServiceList{}, err
	}
	out := ServiceList{Data: domain.Services, ObservedHours: 1}
	if caseID != "" {
		if err := validID(caseID); err != nil {
			return ServiceList{}, err
		}
		c, err := s.store.Get(ctx, a.FacilityID, caseID)
		if err != nil {
			return ServiceList{}, err
		}
		out.ObservedHours = domain.ObservedHours(c, s.now())
	}
	return out, nil
}

// ChargeInput is POST /emergency/cases/{id}/charges.
type ChargeInput struct {
	Label, Kind string
	Amount      int64
	Qty         int
}

// ChargeResult is the bill and the line just added.
type ChargeResult struct {
	Bill *BillView
	Line domain.BillLine
}

// Charge adds an ER charge to the case's bill, opening the bill on the first one. Allowed after the case closed while the bill is open.
func (s *Service) Charge(ctx context.Context, a authctx.Principal, caseID string, in ChargeInput) (ChargeResult, error) {
	if err := gate(a, chargers); err != nil {
		return ChargeResult{}, err
	}
	if err := s.ready(); err != nil {
		return ChargeResult{}, err
	}
	if err := validID(caseID); err != nil {
		return ChargeResult{}, err
	}
	c, err := s.store.Get(ctx, a.FacilityID, caseID)
	if err != nil {
		return ChargeResult{}, err
	}
	if c.SeenAt == nil {
		return ChargeResult{}, domain.ErrNotSeen
	}
	in.Label = strings.TrimSpace(in.Label)
	if in.Kind == "" {
		in.Kind = "other"
	}
	f := map[string]string{}
	if n := utf8.RuneCountInString(in.Label); n < 2 || n > domain.MaxChargeLabel {
		f["label"] = "wajib diisi, 2 sampai 100 karakter"
	}
	if in.Amount < 1 || in.Amount > 100_000_000 {
		f["amount"] = "bilangan bulat lebih dari 0"
	}
	if in.Qty < 1 || in.Qty > domain.MaxChargeQty {
		f["qty"] = "bilangan bulat 1 sampai 99"
	}
	if !domain.ValidChargeKind(in.Kind) {
		f["kind"] = "consultation, lab atau other"
	}
	if len(f) == 0 && in.Amount*int64(in.Qty) > 100_000_000 {
		f["amount"] = "jumlah terlalu besar"
	}
	if len(f) > 0 {
		return ChargeResult{}, &domain.ValidationError{Fields: f}
	}
	byName, err := s.name(ctx, a)
	if err != nil {
		return ChargeResult{}, err
	}
	bc, err := s.billCase(ctx, a, c, byName)
	if err != nil {
		return ChargeResult{}, err
	}
	label := in.Label
	if in.Qty > 1 {
		label = fmt.Sprintf("%s × %d", in.Label, in.Qty)
	}
	total := in.Amount * int64(in.Qty)
	var res ChargeResult
	err = s.meds.InTx(ctx, a.FacilityID, caseID, func(ctx context.Context, tx domain.MedTx) error {
		cl := tx.Case()
		b, err := s.bill.Charge(ctx, actor(a), bc, domain.ChargeLine{Kind: in.Kind, Label: label, Ref: cl.Number, Amount: total})
		if err != nil {
			return err
		}
		for _, l := range b.Lines {
			if l.SourceID == "" && l.Label == label && l.Amount == total {
				res.Line = l // lines come oldest first: the last match is this one
			}
		}
		res.Bill = billView(b)
		return s.rec(ctx, a, "emergency.charge", cl.ID, cl.PatientID, map[string]any{"kind": in.Kind, "qty": in.Qty, "amount": total})
	})
	if err != nil {
		return ChargeResult{}, err
	}
	return res, nil
}

// BillResult is GET /emergency/cases/{id}/bill.
type BillResult struct {
	Bill        *BillView
	Lines       []domain.BillLine
	Total, Owed int64
}

// Bill returns the case's bill with its lines (no bill yet: nothing owed).
func (s *Service) Bill(ctx context.Context, a authctx.Principal, caseID string) (BillResult, error) {
	if err := gate(a, chargers); err != nil {
		return BillResult{}, err
	}
	if err := s.ready(); err != nil {
		return BillResult{}, err
	}
	if err := validID(caseID); err != nil {
		return BillResult{}, err
	}
	c, err := s.store.Get(ctx, a.FacilityID, caseID)
	if err != nil {
		return BillResult{}, err
	}
	b, ok, err := s.bill.Bill(ctx, a.FacilityID, caseID)
	if err != nil {
		return BillResult{}, fmt.Errorf("billing: %w", err)
	}
	if err := s.rec(ctx, a, "emergency.bill.read", c.ID, c.PatientID, nil); err != nil {
		return BillResult{}, err
	}
	if !ok {
		return BillResult{Lines: []domain.BillLine{}}, nil
	}
	owed := b.Payable
	if b.Status == "paid" {
		owed = 0
	}
	return BillResult{Bill: billView(b), Lines: b.Lines, Total: b.Total, Owed: owed}, nil
}
