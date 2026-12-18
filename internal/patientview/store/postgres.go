// Package store holds the patientview module's one table: which lab results an account opened.
package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/patientview/domain"
)

// Postgres implements domain.Views.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Views = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// Viewed returns which of the lab results the account has opened.
func (s *Postgres) Viewed(ctx context.Context, userID string, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT lab_result_id::text FROM lab_result_views WHERE user_id::text = $1 AND lab_result_id::text = ANY($2::text[])`,
		strings.ToLower(userID), ids)
	if err != nil {
		return nil, fmt.Errorf("read lab result views: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan lab result view: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// MarkViewed records the first open; later opens change nothing.
func (s *Postgres) MarkViewed(ctx context.Context, userID, id string, at time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO lab_result_views (lab_result_id, user_id, viewed_at) VALUES ($1::uuid, $2::uuid, $3) ON CONFLICT DO NOTHING`, id, userID, at)
	if err != nil {
		return fmt.Errorf("mark lab result viewed: %w", err)
	}
	return nil
}
