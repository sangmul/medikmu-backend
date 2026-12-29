// Package store persists the compliance data. Every query filters by facility_id.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/compliance/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const day = `'YYYY-MM-DD'`

// Profile implements domain.Store.
func (s *Postgres) Profile(ctx context.Context, facilityID string) (domain.Profile, bool, error) {
	var p domain.Profile
	var confirmed []byte
	err := s.pool.QueryRow(ctx, `
		SELECT dental, inpatient, beds, delivery, lab, surgery, hours_24, on_duty_doctor, ops_lead,
		       COALESCE(to_char(waste_mou_until, `+day+`), ''), COALESCE(to_char(permit_date, `+day+`), ''),
		       nutritionists, lab_techs, midwives, confirmed
		FROM clinic_compliance_profile WHERE facility_id = $1`, facilityID).
		Scan(&p.Dental, &p.Inpatient, &p.Beds, &p.Delivery, &p.Lab, &p.Surgery, &p.Hours24, &p.OnDutyDoctor, &p.OpsLead,
			&p.WasteMOUUntil, &p.PermitDate, &p.Nutritionists, &p.LabTechs, &p.Midwives, &confirmed)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Profile{}, false, nil
	}
	if err != nil {
		return domain.Profile{}, false, fmt.Errorf("compliance profile: %w", err)
	}
	p.Confirmed = map[string]bool{}
	if err := json.Unmarshal(confirmed, &p.Confirmed); err != nil {
		return domain.Profile{}, false, fmt.Errorf("compliance profile confirmed: %w", err)
	}
	return p, true, nil
}

func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// SaveProfile implements domain.Store.
func (s *Postgres) SaveProfile(ctx context.Context, facilityID, userID string, p domain.Profile) error {
	confirmed, err := json.Marshal(p.Confirmed)
	if err != nil {
		return fmt.Errorf("save compliance profile: %w", err)
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO clinic_compliance_profile (facility_id, dental, inpatient, beds, delivery, lab, surgery, hours_24, on_duty_doctor, ops_lead,
			waste_mou_until, permit_date, nutritionists, lab_techs, midwives, confirmed, updated_by, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::date, $12::date, $13, $14, $15, $16, $17, now())
		ON CONFLICT (facility_id) DO UPDATE SET dental = EXCLUDED.dental, inpatient = EXCLUDED.inpatient, beds = EXCLUDED.beds,
			delivery = EXCLUDED.delivery, lab = EXCLUDED.lab, surgery = EXCLUDED.surgery, hours_24 = EXCLUDED.hours_24,
			on_duty_doctor = EXCLUDED.on_duty_doctor, ops_lead = EXCLUDED.ops_lead, waste_mou_until = EXCLUDED.waste_mou_until,
			permit_date = EXCLUDED.permit_date, nutritionists = EXCLUDED.nutritionists, lab_techs = EXCLUDED.lab_techs,
			midwives = EXCLUDED.midwives, confirmed = EXCLUDED.confirmed, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		facilityID, p.Dental, p.Inpatient, p.Beds, p.Delivery, p.Lab, p.Surgery, p.Hours24, p.OnDutyDoctor, p.OpsLead,
		nullable(p.WasteMOUUntil), nullable(p.PermitDate), p.Nutritionists, p.LabTechs, p.Midwives, confirmed, userID)
	if err != nil {
		return fmt.Errorf("save compliance profile: %w", err)
	}
	return nil
}

// Docs implements domain.Store.
func (s *Postgres) Docs(ctx context.Context, facilityID string) ([]domain.Doc, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT kind, reference, COALESCE(to_char(doc_date, `+day+`), ''), COALESCE(to_char(until, `+day+`), ''), COALESCE(note, ''), COALESCE(file_id::text, '')
		FROM clinic_documents WHERE facility_id = $1`, facilityID)
	if err != nil {
		return nil, fmt.Errorf("compliance docs: %w", err)
	}
	defer rows.Close()
	var out []domain.Doc
	for rows.Next() {
		var d domain.Doc
		if err := rows.Scan(&d.Kind, &d.Reference, &d.Date, &d.Until, &d.Note, &d.FileID); err != nil {
			return nil, fmt.Errorf("compliance docs: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SaveDoc implements domain.Store.
func (s *Postgres) SaveDoc(ctx context.Context, facilityID, userID string, d domain.Doc) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO clinic_documents (facility_id, kind, reference, doc_date, until, note, file_id, updated_by, updated_at)
		VALUES ($1, $2, $3, $4::date, $5::date, $6, $7::uuid, $8, now())
		ON CONFLICT (facility_id, kind) DO UPDATE SET reference = EXCLUDED.reference, doc_date = EXCLUDED.doc_date, until = EXCLUDED.until,
			note = EXCLUDED.note, file_id = EXCLUDED.file_id, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		facilityID, d.Kind, d.Reference, nullable(d.Date), nullable(d.Until), nullable(d.Note), nullable(d.FileID), userID)
	if err != nil {
		return fmt.Errorf("save compliance doc: %w", err)
	}
	return nil
}

// DeleteDoc implements domain.Store.
func (s *Postgres) DeleteDoc(ctx context.Context, facilityID, kind string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM clinic_documents WHERE facility_id = $1 AND kind = $2`, facilityID, kind); err != nil {
		return fmt.Errorf("delete compliance doc: %w", err)
	}
	return nil
}
