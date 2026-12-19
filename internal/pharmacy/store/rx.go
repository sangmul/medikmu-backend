package store

import (
	"context"
	"fmt"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

// MatchProducts finds the active products a prescription line can mean: by formulary code, else by name.
func (s *Postgres) MatchProducts(ctx context.Context, facilityID, today string, codes, names []string) ([]domain.Product, error) {
	rows, err := s.pool.Query(ctx, productSelect+` WHERE p.facility_id = $1::uuid AND p.active AND (p.medicine_id = ANY($3::text[]) OR lower(p.name) = ANY($4::text[]))
		ORDER BY lower(p.name), lower(p.strength), p.id`, facilityID, today, codes, names)
	if err != nil {
		return nil, fmt.Errorf("match products: %w", err)
	}
	defer rows.Close()
	var out []domain.Product
	for rows.Next() {
		p, err := scanProduct(rows)
		if err != nil {
			return nil, fmt.Errorf("scan product: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SaveRxChecks stores the snapshot of the checks shown to the pharmacist when verifying.
func (s *Postgres) SaveRxChecks(ctx context.Context, facilityID, prescriptionID, userID string, snapshot []byte, forced string) error {
	if _, err := s.pool.Exec(ctx, `INSERT INTO rx_verification_checks (facility_id, prescription_id, checks, forced_reason, by_user_id) VALUES ($1::uuid, $2::uuid, $3::jsonb, $4, $5::uuid)`,
		facilityID, prescriptionID, snapshot, nullIfEmpty(forced), nullUUID(userID)); err != nil {
		return fmt.Errorf("save rx checks: %w", err)
	}
	return nil
}
