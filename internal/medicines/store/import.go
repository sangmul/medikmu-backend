package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/sangmul/medikmu-backend/internal/medicines/domain"
)

var _ domain.Importer = (*Postgres)(nil)

func nilIfBlank(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// Import upserts every item as pending in one transaction. Importing a code again replaces its text and drops any earlier
// review, so changed text is never shown under an old approval.
func (s *Postgres) Import(ctx context.Context, items []domain.InfoImport) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin import: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, it := range items {
		inter := it.Interactions
		if inter == nil {
			inter = []domain.Interaction{}
		}
		raw, err := json.Marshal(inter)
		if err != nil {
			return fmt.Errorf("encode interactions of %s: %w", it.Code, err)
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM medicines WHERE code = $1)`, it.Code).Scan(&exists); err != nil {
			return fmt.Errorf("check medicine %s: %w", it.Code, err)
		}
		if !exists {
			return fmt.Errorf("medicine %s: %w", it.Code, domain.ErrNotFound)
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO medicine_info (code, brand_examples, indications, how_to_take, warnings, side_effects, interactions, storage,
			                           pregnancy_category, prescription_only, source)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (code) DO UPDATE SET
			    brand_examples = EXCLUDED.brand_examples, indications = EXCLUDED.indications, how_to_take = EXCLUDED.how_to_take,
			    warnings = EXCLUDED.warnings, side_effects = EXCLUDED.side_effects, interactions = EXCLUDED.interactions,
			    storage = EXCLUDED.storage, pregnancy_category = EXCLUDED.pregnancy_category,
			    prescription_only = EXCLUDED.prescription_only, source = EXCLUDED.source,
			    review_status = 'pending', imported_at = now(), reviewed_by = NULL, reviewed_at = NULL`,
			it.Code, nonNil(it.BrandExamples), nilIfBlank(it.Indications), nilIfBlank(it.HowToTake), nonNil(it.Warnings),
			nonNil(it.SideEffects), raw, nilIfBlank(it.Storage), nilIfBlank(it.PregnancyCategory), it.PrescriptionOnly, it.Source)
		if err != nil {
			return fmt.Errorf("import %s: %w", it.Code, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit import: %w", err)
	}
	return nil
}

// Approve marks the imported text of a code reviewed.
func (s *Postgres) Approve(ctx context.Context, code, reviewer string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE medicine_info SET review_status = 'reviewed', reviewed_by = $2, reviewed_at = now() WHERE code = $1`, code, reviewer)
	if err != nil {
		return fmt.Errorf("approve %s: %w", code, err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// Pending lists codes waiting for review, in code order.
func (s *Postgres) Pending(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT code FROM medicine_info WHERE review_status = 'pending' ORDER BY code`)
	if err != nil {
		return nil, fmt.Errorf("list pending: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, fmt.Errorf("scan pending: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
