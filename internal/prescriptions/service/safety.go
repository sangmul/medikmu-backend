package service

import (
	"context"
	"fmt"
	"time"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain/safety"
)

// Safety is the safety engine of #23 as a domain.SafetyChecker: it loads the reference data a request needs and runs
// the pure rules of domain/safety. Signing and the live check endpoint both call it, so a client cannot bypass it.
type Safety struct {
	ref domain.Reference
	now func() time.Time
}

var _ domain.SafetyChecker = (*Safety)(nil)

// NewSafety builds the engine on the reference data. A nil clock means time.Now.
func NewSafety(ref domain.Reference, now func() time.Time) *Safety {
	if now == nil {
		now = time.Now
	}
	return &Safety{ref: ref, now: now}
}

// Check implements domain.SafetyChecker.
func (s *Safety) Check(ctx context.Context, in domain.SafetyRequest) (domain.SafetyResult, error) {
	var codes []string
	seen := map[string]bool{}
	for _, it := range in.Items {
		if it.MedicineCode != "" && !seen[it.MedicineCode] {
			seen[it.MedicineCode] = true
			codes = append(codes, it.MedicineCode)
		}
	}
	meds, err := s.ref.Medicines(ctx, codes)
	if err != nil {
		return domain.SafetyResult{}, fmt.Errorf("load medicines: %w", err)
	}
	agents, err := s.ref.CompoundAgents(ctx)
	if err != nil {
		return domain.SafetyResult{}, fmt.Errorf("load compound agents: %w", err)
	}
	forms, err := s.ref.CompoundForms(ctx)
	if err != nil {
		return domain.SafetyResult{}, fmt.Errorf("load compound forms: %w", err)
	}
	ref := safety.Reference{Medicines: make(map[string]domain.FormularyMedicine, len(meds)), Agents: agents, Forms: make(map[string]domain.CompoundForm, len(forms))}
	for _, m := range meds {
		ref.Medicines[m.Code] = m
	}
	for _, f := range forms {
		ref.Forms[f.Code] = f
	}
	return safety.Check(safety.Input{
		Patient:  safety.Patient{AgeYears: safety.AgeYears(in.Patient.BirthDate, s.now()), Allergies: in.Patient.Allergies},
		WeightKg: in.WeightKg,
		Items:    in.Items,
	}, ref), nil
}
