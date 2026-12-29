package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

var _ domain.PatientReader = (*Postgres)(nil)

// PatientPrescriptions returns the patient's non-draft prescriptions of the facility, newest first, with their items.
func (s *Postgres) PatientPrescriptions(ctx context.Context, facilityID, patientID string, limit int) ([]domain.Prescription, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(patientID) {
		return []domain.Prescription{}, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT p.id::text FROM prescriptions p WHERE p.facility_id = $1 AND p.patient_id = $2 AND p.status <> 'draft'
		ORDER BY p.signed_at DESC NULLS LAST, p.id LIMIT $3`, facilityID, patientID, limit)
	if err != nil {
		return nil, fmt.Errorf("list patient prescriptions: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan prescription id: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]domain.Prescription, 0, len(ids))
	for _, id := range ids {
		p, err := s.Get(ctx, facilityID, id)
		if err != nil {
			return nil, err
		}
		if err := s.markControlled(ctx, p.Items); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func (s *Postgres) markControlled(ctx context.Context, items []domain.Item) error {
	var codes []string
	for _, it := range items {
		if it.MedicineCode != "" {
			codes = append(codes, it.MedicineCode)
		}
	}
	if len(codes) == 0 {
		return nil
	}
	rows, err := s.pool.Query(ctx, `SELECT code FROM medicines WHERE controlled AND code = ANY($1::text[])`, codes)
	if err != nil {
		return fmt.Errorf("read controlled medicines: %w", err)
	}
	defer rows.Close()
	controlled := map[string]bool{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return fmt.Errorf("scan controlled medicine: %w", err)
		}
		controlled[c] = true
	}
	for i := range items {
		items[i].Controlled = controlled[items[i].MedicineCode]
	}
	return rows.Err()
}

// PharmacyContact returns the pharmacy facility's name, address and phone.
func (s *Postgres) PharmacyContact(ctx context.Context, pharmacyFacilityID string) (domain.PharmacyContact, error) {
	if !uuidRe.MatchString(pharmacyFacilityID) {
		return domain.PharmacyContact{}, domain.ErrNotFound
	}
	var c domain.PharmacyContact
	err := s.pool.QueryRow(ctx, `SELECT name, address, phone FROM facilities WHERE id = $1`, pharmacyFacilityID).Scan(&c.Name, &c.Address, &c.Phone)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.PharmacyContact{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.PharmacyContact{}, fmt.Errorf("read pharmacy contact: %w", err)
	}
	return c, nil
}
