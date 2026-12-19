package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

// WithStockPlanner connects the pharmacy module's stock (the stock check, the dispense plan and the verification snapshot).
func WithStockPlanner(p domain.StockPlanner) Option { return func(s *Service) { s.planner = p } }

// pharmacyChecker is the role rule of the checks: the pharmacist and the pharmacy's admin; staff read the queue but do not verify.
func (s *Service) pharmacyChecker(who authctx.Principal) error {
	if err := s.pharmacyReader(who); err != nil {
		return err
	}
	if who.Role == roleStaffRole {
		return domain.ErrForbidden
	}
	return nil
}

const roleStaffRole = "staff"

// computeChecks builds the checklist of a prescription at the pharmacy: allergy, age and duplicates from the safety engine of #23, stock from
// the pharmacy's batches. Nothing here is stored.
func (s *Service) computeChecks(ctx context.Context, pharmacyID string, p domain.PharmacyRx) (domain.RxChecks, error) {
	var out domain.RxChecks
	var issues []domain.SafetyIssue
	if s.safety != nil {
		res, err := s.safety.Check(ctx, domain.SafetyRequest{FacilityID: pharmacyID, Patient: domain.PatientProfile{FullName: p.Patient.FullName, Sex: p.Patient.Sex,
			BirthDate: p.Patient.BirthDate, Allergies: p.Patient.Allergies}, WeightKg: p.WeightKg, Items: p.Items})
		if err != nil {
			return out, fmt.Errorf("safety check: %w", err)
		}
		issues = res.Issues
	}
	messages := func(codes ...string) (stop bool, text string) {
		var parts []string
		for _, i := range issues {
			for _, c := range codes {
				if i.Code == c {
					parts = append(parts, i.Message)
					stop = stop || i.Level == domain.LevelStop
				}
			}
		}
		return stop, strings.Join(parts, " ")
	}
	name := p.Patient.FullName
	if stop, text := messages("penicillin_allergy"); stop {
		out.Checks = append(out.Checks, domain.RxCheck{ID: "allergy", Level: domain.CheckStop, Title: "Alergi bertentangan", Text: text + " Kembalikan ke dokter."})
	} else {
		out.Checks = append(out.Checks, domain.RxCheck{ID: "allergy", Level: domain.CheckOK, Title: "Tidak ada konflik alergi", Text: "Obat pada resep ini tidak bertentangan dengan alergi " + name + "."})
	}
	if stop, text := messages("min_age"); stop {
		out.Checks = append(out.Checks, domain.RxCheck{ID: "age", Level: domain.CheckStop, Title: "Tidak sesuai usia", Text: text})
	} else if p.Patient.BirthDate == "" {
		out.Checks = append(out.Checks, domain.RxCheck{ID: "age", Level: domain.CheckOK, Title: "Usia tidak diperiksa", Text: "Tanggal lahir pasien tidak ada, usia tidak diperiksa."})
	} else {
		out.Checks = append(out.Checks, domain.RxCheck{ID: "age", Level: domain.CheckOK, Title: "Sesuai usia", Text: "Semua obat sesuai untuk usia pasien."})
	}
	if _, text := messages("duplicate_therapy", "ingredient_also_prescribed"); text != "" {
		out.Checks = append(out.Checks, domain.RxCheck{ID: "duplicate", Level: domain.CheckWarn, Title: "Kemungkinan duplikasi", Text: text})
	} else {
		out.Checks = append(out.Checks, domain.RxCheck{ID: "duplicate", Level: domain.CheckOK, Title: "Tidak ada duplikasi", Text: "Tidak ada obat yang berulang pada resep."})
	}
	stock := domain.RxCheck{ID: "stock", Level: domain.CheckOK, Title: "Stok cukup", Text: "Semua obat tersedia."}
	if s.planner != nil {
		items := make([]domain.PlanItem, len(p.Items))
		for i, it := range p.Items {
			items[i] = domain.PlanItem{Name: it.Name, MedicineCode: it.MedicineCode, Qty: it.QuantityCount, Compound: it.Compound != nil}
		}
		plan, err := s.planner.Plan(ctx, pharmacyID, items)
		if err != nil {
			return out, fmt.Errorf("stock plan: %w", err)
		}
		out.Plan = plan
		switch {
		case len(plan.Shortages) > 0:
			var parts []string
			for _, sh := range plan.Shortages {
				parts = append(parts, fmt.Sprintf("%s: butuh %d, tersedia %d", sh.Name, sh.Need, sh.Have))
			}
			stock = domain.RxCheck{ID: "stock", Level: domain.CheckStop, Title: "Stok kurang", Text: strings.Join(parts, "; ") + ". Terima stok, ganti obat, atau kembalikan ke dokter."}
		case len(plan.Lows) > 0:
			l := plan.Lows[0]
			stock = domain.RxCheck{ID: "stock", Level: domain.CheckWarn, Title: "Stok menipis", Text: fmt.Sprintf("%s: sisa %d, minimum %d, pesanan ini mengambil %d. Disarankan memesan ulang.", l.Name, l.Sellable, l.Min, l.Qty)}
		}
	}
	out.Checks = append(out.Checks, stock, domain.RxCheck{ID: "signed", Level: domain.CheckOK, Title: "Ditandatangani dokter", Text: "Ditulis " + p.SentAt.Format("2006-01-02") + ". Pemeriksaan dosis sudah dilakukan dokter."})
	for _, c := range out.Checks {
		out.HasStop = out.HasStop || c.Level == domain.CheckStop
	}
	return out, nil
}

// PharmacyChecks is GET /pharmacy/prescriptions/{id}/checks. Reading the prescription is audited like any pharmacy read.
func (s *Service) PharmacyChecks(ctx context.Context, who authctx.Principal, id string) (domain.RxChecks, error) {
	if err := s.pharmacyChecker(who); err != nil {
		return domain.RxChecks{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.RxChecks{}, domain.ErrNotFound
	}
	p, err := s.pharmacyStore.PharmacyGet(ctx, who.FacilityID, id)
	if err != nil {
		return domain.RxChecks{}, err
	}
	res, err := s.computeChecks(ctx, who.FacilityID, p)
	if err != nil {
		return domain.RxChecks{}, err
	}
	return res, s.recordBoth(ctx, who, "rx.pharmacy_checks", p, map[string]any{"number": p.Number, "stops": countLevel(res.Checks, domain.CheckStop)})
}

func countLevel(cs []domain.RxCheck, level string) int {
	n := 0
	for _, c := range cs {
		if c.Level == level {
			n++
		}
	}
	return n
}

// verifyGuard is the hook of "verify": stop-level checks need a reason to go on, and the snapshot of the checks is stored with the verification.
func (s *Service) verifyGuard(who authctx.Principal, force string) func(ctx context.Context, p domain.PharmacyRx) error {
	return func(ctx context.Context, p domain.PharmacyRx) error {
		res, err := s.computeChecks(ctx, who.FacilityID, p)
		if err != nil {
			return err
		}
		if res.HasStop && runes(force) < domain.MinForceReasonRunes {
			var stops []domain.RxCheck
			for _, c := range res.Checks {
				if c.Level == domain.CheckStop {
					stops = append(stops, c)
				}
			}
			return &domain.ChecksStopError{Checks: stops}
		}
		if s.planner != nil {
			if err := s.planner.SaveChecks(ctx, who.FacilityID, p.ID, who.UserID, res.Checks, force); err != nil {
				return fmt.Errorf("save checks: %w", err)
			}
		}
		return nil
	}
}

// readyGuard re-plans the stock: a prescription whose medicines are no longer in stock is not marked ready.
func (s *Service) readyGuard(who authctx.Principal) func(ctx context.Context, p domain.PharmacyRx) error {
	return func(ctx context.Context, p domain.PharmacyRx) error {
		if s.planner == nil {
			return nil
		}
		res, err := s.computeChecks(ctx, who.FacilityID, p)
		if err != nil {
			return err
		}
		if len(res.Plan.Shortages) > 0 {
			return &domain.StockChangedError{Shortages: res.Plan.Shortages}
		}
		return nil
	}
}

// PharmacyLookup finds a prescription of this pharmacy by its number (the pickup desk). With ready it must be ready for pickup.
func (s *Service) PharmacyLookup(ctx context.Context, who authctx.Principal, number string, ready bool) (domain.PharmacyRx, error) {
	if err := s.pharmacyReader(who); err != nil {
		return domain.PharmacyRx{}, err
	}
	number = strings.TrimSpace(number)
	if number == "" {
		return domain.PharmacyRx{}, domain.ErrNumberRequired
	}
	rows, _, err := s.pharmacyStore.PharmacyList(ctx, domain.PharmacyFilter{PharmacyID: who.FacilityID, Statuses: domain.PharmacyStatuses, Q: number, Limit: 20, Now: s.now()})
	if err != nil {
		return domain.PharmacyRx{}, err
	}
	for _, p := range rows {
		if strings.EqualFold(p.Number, number) {
			if ready && p.Status != domain.StatusReadyForPickup {
				return domain.PharmacyRx{}, &domain.NotReadyError{Status: p.Status}
			}
			if err := s.recordBoth(ctx, who, "rx.pharmacy_read", p, map[string]any{"number": p.Number}); err != nil {
				return domain.PharmacyRx{}, err
			}
			return p, nil
		}
	}
	return domain.PharmacyRx{}, domain.ErrNotFound
}
