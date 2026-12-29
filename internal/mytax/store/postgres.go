// Package store persists MyTax worksheets in Postgres. Every statement is keyed by the owner's user id and nothing else: there is no
// facility column and no query that lists or reads rows of other users.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/mytax/domain"
)

// Postgres is the Postgres store.
type Postgres struct{ pool *pgxpool.Pool }

// New returns a Postgres store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

var _ domain.Store = (*Postgres)(nil)

// Get returns the user's record for the year.
func (s *Postgres) Get(ctx context.Context, userID string, year int) (domain.Record, bool, error) {
	var r domain.Record
	err := s.pool.QueryRow(ctx, `SELECT data, version, handed_over_at, updated_at FROM mytax_returns WHERE user_id = $1::uuid AND year = $2`, userID, year).
		Scan(&r.Sealed, &r.Version, &r.HandedOverAt, &r.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Record{}, false, nil
	}
	if err != nil {
		return domain.Record{}, false, fmt.Errorf("mytax get: %w", err)
	}
	return r, true, nil
}

// Save stores the sealed worksheet when the stored version is the expected one.
func (s *Postgres) Save(ctx context.Context, userID string, year, expected int, sealed []byte, at time.Time) (domain.Record, error) {
	var r domain.Record
	var err error
	if expected == 0 {
		err = s.pool.QueryRow(ctx, `INSERT INTO mytax_returns (user_id, year, data, version, updated_at) VALUES ($1::uuid, $2, $3, 1, $4)
			RETURNING data, version, handed_over_at, updated_at`, userID, year, sealed, at).Scan(&r.Sealed, &r.Version, &r.HandedOverAt, &r.UpdatedAt)
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			return domain.Record{}, domain.ErrVersionConflict
		}
	} else {
		err = s.pool.QueryRow(ctx, `UPDATE mytax_returns SET data = $3, version = version + 1, updated_at = $5 WHERE user_id = $1::uuid AND year = $2 AND version = $4
			RETURNING data, version, handed_over_at, updated_at`, userID, year, sealed, expected, at).Scan(&r.Sealed, &r.Version, &r.HandedOverAt, &r.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Record{}, domain.ErrVersionConflict
		}
	}
	if err != nil {
		return domain.Record{}, fmt.Errorf("mytax save: %w", err)
	}
	return r, nil
}

// Handover records the handover date.
func (s *Postgres) Handover(ctx context.Context, userID string, year int, on time.Time) error {
	tag, err := s.pool.Exec(ctx, `UPDATE mytax_returns SET handed_over_at = $3::date WHERE user_id = $1::uuid AND year = $2`, userID, year, on)
	if err != nil {
		return fmt.Errorf("mytax handover: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}
