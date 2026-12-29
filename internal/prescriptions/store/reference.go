package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

var _ domain.Reference = (*Postgres)(nil)

const medicineCols = `code, name, COALESCE(strength, ''), medicine_group, form, active_ingredient, default_dose, default_frequency,
	default_doses_per_day::int, default_duration, default_quantity, default_instructions, penicillin, min_age_years::int`

type rowScanner interface{ Scan(dest ...any) error }

func scanMedicine(r rowScanner) (domain.FormularyMedicine, error) {
	var m domain.FormularyMedicine
	err := r.Scan(&m.Code, &m.Name, &m.Strength, &m.Group, &m.Form, &m.ActiveIngredient, &m.DefaultDose, &m.DefaultFrequency,
		&m.DefaultDosesPerDay, &m.DefaultDuration, &m.DefaultQuantity, &m.DefaultInstruction, &m.Penicillin, &m.MinAgeYears)
	return m, err
}

// Medicines implements domain.Reference.
func (s *Postgres) Medicines(ctx context.Context, codes []string) ([]domain.FormularyMedicine, error) {
	if len(codes) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+medicineCols+` FROM medicines WHERE code = ANY($1) ORDER BY code`, codes)
	if err != nil {
		return nil, fmt.Errorf("medicines by code: %w", err)
	}
	defer rows.Close()
	var out []domain.FormularyMedicine
	for rows.Next() {
		m, err := scanMedicine(rows)
		if err != nil {
			return nil, fmt.Errorf("scan medicine: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// likeEscape escapes the LIKE wildcards of user input.
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// Formulary implements domain.Reference.
func (s *Postgres) Formulary(ctx context.Context, q domain.FormularyQuery) ([]domain.FormularyMedicine, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+medicineCols+` FROM medicines
		WHERE ($1 = '' OR lower(name) LIKE '%' || lower($1) || '%' ESCAPE '\')
		  AND ($2 = '' OR lower(medicine_group) = lower($2))
		ORDER BY lower(name), code LIMIT $3`, likeEscape(q.Q), q.Group, q.Limit)
	if err != nil {
		return nil, fmt.Errorf("formulary: %w", err)
	}
	defer rows.Close()
	out := []domain.FormularyMedicine{}
	for rows.Next() {
		m, err := scanMedicine(rows)
		if err != nil {
			return nil, fmt.Errorf("scan medicine: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CompoundForms implements domain.Reference.
func (s *Postgres) CompoundForms(ctx context.Context) ([]domain.CompoundForm, error) {
	rows, err := s.pool.Query(ctx, `SELECT code, label, unit, counted, topical, default_dose, default_frequency, default_duration,
		default_quantity, default_instructions FROM compound_forms ORDER BY sort_order`)
	if err != nil {
		return nil, fmt.Errorf("compound forms: %w", err)
	}
	defer rows.Close()
	out := []domain.CompoundForm{}
	for rows.Next() {
		var f domain.CompoundForm
		if err := rows.Scan(&f.Code, &f.Label, &f.Unit, &f.Counted, &f.Topical, &f.Defaults.Dose, &f.Defaults.Frequency, &f.Defaults.Duration,
			&f.Defaults.Quantity, &f.Defaults.Instructions); err != nil {
			return nil, fmt.Errorf("scan compound form: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// CompoundAgents implements domain.Reference.
func (s *Postgres) CompoundAgents(ctx context.Context) ([]domain.CompoundAgent, error) {
	rows, err := s.pool.Query(ctx, `SELECT code, name, agent_group, topical, max_mg_per_kg_day::float8, typical_amount, min_age_years::int, penicillin
		FROM compound_agents ORDER BY sort_order, code`)
	if err != nil {
		return nil, fmt.Errorf("compound agents: %w", err)
	}
	defer rows.Close()
	out := []domain.CompoundAgent{}
	for rows.Next() {
		var a domain.CompoundAgent
		if err := rows.Scan(&a.Code, &a.Name, &a.Group, &a.Topical, &a.MaxMgPerKgDay, &a.TypicalAmount, &a.MinAgeYears, &a.Penicillin); err != nil {
			return nil, fmt.Errorf("scan compound agent: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Templates implements domain.Reference: the global templates and the doctor's own ones of this facility.
func (s *Postgres) Templates(ctx context.Context, facilityID, doctorID string) ([]domain.Template, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name, description, medicine_codes, scope FROM prescription_templates
		WHERE scope = 'global' OR (facility_id = $1 AND owner_user_id = $2)
		ORDER BY (scope = 'global') DESC, sort_order, lower(name), id`, facilityID, doctorID)
	if err != nil {
		return nil, fmt.Errorf("templates: %w", err)
	}
	defer rows.Close()
	out := []domain.Template{}
	for rows.Next() {
		var t domain.Template
		if err := rows.Scan(&t.ID, &t.Name, &t.Description, &t.MedicineCodes, &t.Scope); err != nil {
			return nil, fmt.Errorf("scan template: %w", err)
		}
		if t.MedicineCodes == nil {
			t.MedicineCodes = []string{}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

var periodDays = map[string]int{domain.PeriodWeek: 7, domain.PeriodMonth: 30, domain.PeriodYear: 365}

// Frequent implements domain.Reference: lines of the doctor's own signed, not void prescriptions, scoped to the
// facility. Compound lines are not counted (they have no medicine to prescribe again with one click).
func (s *Postgres) Frequent(ctx context.Context, facilityID, doctorID, period string, limit int) ([]domain.FrequentMedicine, error) {
	days, ok := periodDays[period]
	if !ok {
		days = periodDays[domain.PeriodMonth]
	}
	rows, err := s.pool.Query(ctx, `SELECT COALESCE(i.medicine_code, ''), COALESCE(max(m.name), min(i.name)) AS label, count(*)::int AS n
		FROM prescription_items i
		JOIN prescriptions p ON p.id = i.prescription_id AND p.facility_id = i.facility_id
		LEFT JOIN medicines m ON m.code = i.medicine_code
		WHERE p.facility_id = $1 AND p.doctor_user_id = $2
		  AND p.signed_at IS NOT NULL AND p.status <> 'void'
		  AND p.signed_at >= now() - make_interval(days => $3)
		  AND i.compound IS NULL
		GROUP BY COALESCE(i.medicine_code, ''), CASE WHEN i.medicine_code IS NULL THEN lower(i.name) ELSE '' END
		ORDER BY n DESC, label
		LIMIT $4`, facilityID, doctorID, days, limit)
	if err != nil {
		return nil, fmt.Errorf("frequent medicines: %w", err)
	}
	defer rows.Close()
	out := []domain.FrequentMedicine{}
	for rows.Next() {
		var f domain.FrequentMedicine
		if err := rows.Scan(&f.MedicineCode, &f.Name, &f.Count); err != nil {
			return nil, fmt.Errorf("scan frequent medicine: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
