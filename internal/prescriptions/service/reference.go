package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain/safety"
)

// FormularyFilter is the query of the formulary.
type FormularyFilter struct {
	Q         string
	Group     string
	PatientID string
	Limit     int
}

func clampLimit(n, def, max int) int {
	switch {
	case n <= 0:
		return def
	case n > max:
		return max
	}
	return n
}

// Formulary lists medicines with their prescribing defaults. With a patient each item is annotated: blocked (penicillin
// allergy, hidden by the client) and unsuitable (age, shown disabled). Reading a patient's annotations is audited
// (rx.formulary_read, patient id only: no query text, no medicine names). The patient must belong to the caller's
// facility, otherwise 404, so nothing of another facility's patients leaks.
func (s *Service) Formulary(ctx context.Context, who authctx.Principal, f FormularyFilter) ([]domain.FormularyItem, error) {
	if !who.HasFacility() || !domain.CanCheck(who.Role) {
		return nil, domain.ErrForbidden
	}
	if s.reference == nil {
		return nil, domain.ErrReferenceDown
	}
	f.Q, f.Group, f.PatientID = strings.TrimSpace(f.Q), strings.TrimSpace(f.Group), strings.TrimSpace(f.PatientID)
	fields := map[string]string{}
	if runes(f.Q) > domain.MaxQueryRunes {
		fields["q"] = fmt.Sprintf("must be at most %d characters", domain.MaxQueryRunes)
	}
	if runes(f.Group) > domain.MaxQueryRunes {
		fields["group"] = fmt.Sprintf("must be at most %d characters", domain.MaxQueryRunes)
	}
	if f.PatientID != "" && !uuidRe.MatchString(f.PatientID) {
		fields["patient_id"] = "must be a valid id"
	}
	if len(fields) > 0 {
		return nil, invalid(fields)
	}
	var patient *safety.Patient
	if f.PatientID != "" {
		profile, err := s.patients.Profile(ctx, who.FacilityID, f.PatientID)
		if err != nil {
			return nil, err
		}
		patient = &safety.Patient{AgeYears: safety.AgeYears(profile.BirthDate, s.now()), Allergies: profile.Allergies}
	}
	meds, err := s.reference.Formulary(ctx, domain.FormularyQuery{Q: f.Q, Group: f.Group, Limit: clampLimit(f.Limit, domain.DefaultFormularyLimit, domain.MaxFormularyLimit)})
	if err != nil {
		return nil, fmt.Errorf("formulary: %w", err)
	}
	var stock map[string]string
	if s.stock != nil && len(meds) > 0 {
		codes := make([]string, len(meds))
		for i, m := range meds {
			codes[i] = m.Code
		}
		if stock, err = s.stock.Stock(ctx, who.FacilityID, codes); err != nil {
			return nil, fmt.Errorf("formulary stock: %w", err)
		}
	}
	out := make([]domain.FormularyItem, len(meds))
	for i, m := range meds {
		it := domain.FormularyItem{FormularyMedicine: m, Stock: stock[m.Code]}
		if patient != nil {
			if code, msg, ok := safety.MedicineBlocked(m, *patient); ok {
				it.Blocked = &domain.Annotation{Code: code, Message: msg}
			}
			if code, msg, ok := safety.MedicineUnsuitable(m, *patient); ok {
				it.Unsuitable = &domain.Annotation{Code: code, Message: msg}
			}
		}
		out[i] = it
	}
	if patient != nil {
		if err := s.record(ctx, who, "rx.formulary_read", "formulary", "", f.PatientID, map[string]any{"results": len(out)}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// CompoundReference is the compound forms and agents (global reference data).
type CompoundReference struct {
	Forms  []domain.CompoundForm
	Agents []domain.CompoundAgent
}

// CompoundAgents returns the compound forms and agents (doctors and pharmacists). No audit: global reference data.
func (s *Service) CompoundAgents(ctx context.Context, who authctx.Principal) (CompoundReference, error) {
	if !who.HasFacility() || !domain.CanReadAgents(who.Role) {
		return CompoundReference{}, domain.ErrForbidden
	}
	if s.reference == nil {
		return CompoundReference{}, domain.ErrReferenceDown
	}
	forms, err := s.reference.CompoundForms(ctx)
	if err != nil {
		return CompoundReference{}, fmt.Errorf("compound forms: %w", err)
	}
	agents, err := s.reference.CompoundAgents(ctx)
	if err != nil {
		return CompoundReference{}, fmt.Errorf("compound agents: %w", err)
	}
	return CompoundReference{Forms: forms, Agents: agents}, nil
}

// Templates lists the global prescription templates and the doctor's own.
func (s *Service) Templates(ctx context.Context, who authctx.Principal) ([]domain.Template, error) {
	if !who.HasFacility() || !domain.CanCheck(who.Role) {
		return nil, domain.ErrForbidden
	}
	if s.reference == nil {
		return nil, domain.ErrReferenceDown
	}
	out, err := s.reference.Templates(ctx, who.FacilityID, who.UserID)
	if err != nil {
		return nil, fmt.Errorf("templates: %w", err)
	}
	return out, nil
}

// Frequent lists the medicines the calling doctor signs most. Only the doctor's own prescriptions are counted.
func (s *Service) Frequent(ctx context.Context, who authctx.Principal, period string, limit int) ([]domain.FrequentMedicine, error) {
	if !who.HasFacility() || !domain.CanCheck(who.Role) {
		return nil, domain.ErrForbidden
	}
	if s.reference == nil {
		return nil, domain.ErrReferenceDown
	}
	if period == "" {
		period = domain.PeriodMonth
	}
	if !contains([]string{domain.PeriodWeek, domain.PeriodMonth, domain.PeriodYear}, period) {
		return nil, invalid(map[string]string{"period": "must be week, month or year"})
	}
	out, err := s.reference.Frequent(ctx, who.FacilityID, who.UserID, period, clampLimit(limit, domain.DefaultFrequentLimit, domain.MaxFrequentLimit))
	if err != nil {
		return nil, fmt.Errorf("frequent medicines: %w", err)
	}
	return out, nil
}

// Check is the stateless live safety check of the compose screen: nothing is saved, and it runs the same engine as
// signing. The audit row (rx.check) carries the patient id and counts, never the lines.
func (s *Service) Check(ctx context.Context, who authctx.Principal, in domain.CheckInput) (domain.CheckResult, error) {
	if !who.HasFacility() || !domain.CanCheck(who.Role) {
		return domain.CheckResult{}, domain.ErrForbidden
	}
	if s.safety == nil {
		return domain.CheckResult{}, domain.ErrReferenceDown
	}
	in.PatientID = strings.TrimSpace(in.PatientID)
	if err := validateCheck(&in); err != nil {
		return domain.CheckResult{}, err
	}
	profile, err := s.patients.Profile(ctx, who.FacilityID, in.PatientID)
	if err != nil {
		return domain.CheckResult{}, err
	}
	weight := in.WeightKg
	if weight == nil && s.weights != nil {
		kg, ok, err := s.weights.LatestWeightKg(ctx, who.FacilityID, in.PatientID)
		if err != nil {
			return domain.CheckResult{}, fmt.Errorf("latest weight: %w", err)
		}
		if ok {
			weight = &kg
		}
	}
	res, err := s.safety.Check(ctx, domain.SafetyRequest{FacilityID: who.FacilityID, Patient: profile, WeightKg: weight, Items: in.Items})
	if err != nil {
		return domain.CheckResult{}, fmt.Errorf("safety check: %w", err)
	}
	out := domain.CheckResult{OK: len(domain.Blocking(res.Issues)) == 0, Issues: res.Issues, Passed: res.Passed, NotChecked: domain.NotChecked}
	if out.Issues == nil {
		out.Issues = []domain.SafetyIssue{}
	}
	if out.Passed == nil {
		out.Passed = []string{}
	}
	meta := map[string]any{"items": len(in.Items), "stops": len(domain.Blocking(res.Issues)), "warnings": len(res.Issues) - len(domain.Blocking(res.Issues))}
	if err := s.record(ctx, who, "rx.check", "prescription", "", in.PatientID, meta); err != nil {
		return domain.CheckResult{}, err
	}
	return out, nil
}
