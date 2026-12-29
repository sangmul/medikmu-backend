package rxtest

import (
	"context"
	"sort"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

var (
	_ domain.Reference = (*Reference)(nil)
	_ domain.Stock     = (*Stock)(nil)
)

func ip(n int) *int         { return &n }
func fp(f float64) *float64 { return &f }

// Reference is an in-memory domain.Reference with a small seed (the same codes as migration 000028) and the same
// facility and doctor scoping of templates and frequent medicines as Postgres.
type Reference struct {
	Meds           []domain.FormularyMedicine
	Forms          []domain.CompoundForm
	Agents         []domain.CompoundAgent
	Global         []domain.Template
	Own            []OwnTemplate
	Signed         []SignedLine // lines of signed prescriptions, for Frequent
	Down           error        // returned by every method when set
	FormularyCalls int          // number of Formulary calls (tests)
}

// OwnTemplate is a doctor-owned template.
type OwnTemplate struct {
	FacilityID, OwnerID string
	domain.Template
}

// SignedLine is a line of a signed, not void prescription.
type SignedLine struct {
	FacilityID, DoctorID, Code, Name string
	Compound                         bool
}

// NewReference returns the seeded fake.
func NewReference() *Reference {
	return &Reference{
		Meds: []domain.FormularyMedicine{
			{Code: "PARACETAMOL_SYR_120", Name: "Paracetamol syrup", Strength: "120 mg / 5 mL", Group: "Pain and fever", Form: "syrup", ActiveIngredient: "paracetamol", DefaultDose: "5 mL", DefaultFrequency: "3 times a day, after meals", DefaultDosesPerDay: ip(3), DefaultDuration: "3 days", DefaultQuantity: "1 bottle (60 mL)"},
			{Code: "CETIRIZINE_SYR_5", Name: "Cetirizine syrup", Strength: "5 mg / 5 mL", Group: "Antihistamine", Form: "syrup", ActiveIngredient: "cetirizine", DefaultDose: "2.5 mL", DefaultFrequency: "Once a day, in the evening", DefaultDosesPerDay: ip(1), DefaultDuration: "5 days", DefaultQuantity: "1 bottle (60 mL)", MinAgeYears: ip(2)},
			{Code: "CETIRIZINE_TAB_10", Name: "Cetirizine tablet", Strength: "10 mg", Group: "Antihistamine", Form: "tablet", ActiveIngredient: "cetirizine", DefaultDose: "1 tablet", DefaultFrequency: "Once a day", DefaultDosesPerDay: ip(1), DefaultDuration: "5 days", DefaultQuantity: "5 tablets", MinAgeYears: ip(6)},
			{Code: "AMOXICILLIN_SYR_125", Name: "Amoxicillin syrup", Strength: "125 mg / 5 mL", Group: "Antibiotic", Form: "syrup", ActiveIngredient: "amoxicillin", DefaultDose: "5 mL", DefaultFrequency: "3 times a day", DefaultDosesPerDay: ip(3), DefaultDuration: "5 days", DefaultQuantity: "1 bottle (60 mL)", Penicillin: true},
		},
		Forms: []domain.CompoundForm{
			{Code: "powder_packets", Label: "Powder packets", Unit: "packet", Counted: true, Defaults: domain.CompoundDefaults{Dose: "1 packet", Frequency: "3 times a day, after meals", Duration: "3 days", Quantity: "10 packets", Instructions: "Mix one packet with a little water or milk. Give after meals."}},
			{Code: "ointment_or_cream", Label: "Ointment or cream", Unit: "application", Topical: true, Defaults: domain.CompoundDefaults{Dose: "Thin layer", Frequency: "Twice a day", Duration: "7 days", Quantity: "15 g", Instructions: "Apply a thin layer to the affected skin only. Wash hands after."}},
		},
		Agents: []domain.CompoundAgent{
			{Code: "PARACETAMOL", Name: "Paracetamol", Group: "Pain and fever", MaxMgPerKgDay: fp(60), TypicalAmount: "120"},
			{Code: "AMBROXOL", Name: "Ambroxol", Group: "Cough", MaxMgPerKgDay: fp(1.6), TypicalAmount: "5", MinAgeYears: ip(2)},
			{Code: "AMOXICILLIN", Name: "Amoxicillin", Group: "Antibiotic", MaxMgPerKgDay: fp(90), TypicalAmount: "150", Penicillin: true},
			{Code: "HYDROCORTISONE", Name: "Hydrocortisone", Group: "Steroid, skin", Topical: true, TypicalAmount: "1"},
		},
		Global: []domain.Template{
			{ID: "global:fever-children", Name: "Fever in children", Description: "Paracetamol, fluids advice", MedicineCodes: []string{"PARACETAMOL_SYR_120"}, Scope: "global"},
			{ID: "global:blank", Name: "Blank prescription", Description: "Add each medicine yourself", MedicineCodes: []string{}, Scope: "global"},
		},
	}
}

// Medicines implements domain.Reference.
func (r *Reference) Medicines(_ context.Context, codes []string) ([]domain.FormularyMedicine, error) {
	if r.Down != nil {
		return nil, r.Down
	}
	var out []domain.FormularyMedicine
	for _, m := range r.Meds {
		for _, c := range codes {
			if m.Code == c {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

// Formulary implements domain.Reference.
func (r *Reference) Formulary(_ context.Context, q domain.FormularyQuery) ([]domain.FormularyMedicine, error) {
	r.FormularyCalls++
	if r.Down != nil {
		return nil, r.Down
	}
	out := []domain.FormularyMedicine{}
	for _, m := range r.Meds {
		if q.Q != "" && !strings.Contains(strings.ToLower(m.Name), strings.ToLower(q.Q)) {
			continue
		}
		if q.Group != "" && !strings.EqualFold(m.Group, q.Group) {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	if len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

// CompoundForms implements domain.Reference.
func (r *Reference) CompoundForms(context.Context) ([]domain.CompoundForm, error) {
	return r.Forms, r.Down
}

// CompoundAgents implements domain.Reference.
func (r *Reference) CompoundAgents(context.Context) ([]domain.CompoundAgent, error) {
	return r.Agents, r.Down
}

// Templates implements domain.Reference.
func (r *Reference) Templates(_ context.Context, facilityID, doctorID string) ([]domain.Template, error) {
	if r.Down != nil {
		return nil, r.Down
	}
	out := append([]domain.Template{}, r.Global...)
	for _, o := range r.Own {
		if o.FacilityID == facilityID && o.OwnerID == doctorID {
			out = append(out, o.Template)
		}
	}
	return out, nil
}

// Frequent implements domain.Reference (the period is ignored: Signed holds only lines inside it).
func (r *Reference) Frequent(_ context.Context, facilityID, doctorID, _ string, limit int) ([]domain.FrequentMedicine, error) {
	if r.Down != nil {
		return nil, r.Down
	}
	counts := map[string]*domain.FrequentMedicine{}
	for _, l := range r.Signed {
		if l.FacilityID != facilityID || l.DoctorID != doctorID || l.Compound {
			continue
		}
		key := l.Code + "|" + strings.ToLower(l.Name)
		if l.Code != "" {
			key = l.Code
		}
		if counts[key] == nil {
			counts[key] = &domain.FrequentMedicine{Name: l.Name, MedicineCode: l.Code}
		}
		counts[key].Count++
	}
	out := []domain.FrequentMedicine{}
	for _, c := range counts {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Stock is a fake in-house pharmacy inventory: facility -> code -> display string.
type Stock struct{ ByFacility map[string]map[string]string }

// Stock implements domain.Stock.
func (s *Stock) Stock(_ context.Context, facilityID string, codes []string) (map[string]string, error) {
	out := map[string]string{}
	for _, c := range codes {
		if v, ok := s.ByFacility[facilityID][c]; ok {
			out[c] = v
		}
	}
	return out, nil
}
