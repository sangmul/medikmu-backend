package idempotency

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Postgres stores keys in the idempotency_keys table.
type Postgres struct{ pool *pgxpool.Pool }

var _ Store = (*Postgres)(nil)

// NewPostgres returns a Postgres-backed store.
func NewPostgres(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// Begin first clears this key if it is expired (older than the retention) or abandoned (never finished, older than
// StaleAfter), then tries to claim it with an insert. The primary key makes the claim race-free: of two concurrent
// requests exactly one inserts and proceeds, the other reads what the first holds.
func (p *Postgres) Begin(ctx context.Context, k Key, hash string, now time.Time) (Outcome, Response, error) {
	if _, err := p.pool.Exec(ctx, `
		DELETE FROM idempotency_keys
		WHERE user_id = $1 AND method = $2 AND path = $3 AND key = $4
		  AND (created_at <= $5 OR (completed_at IS NULL AND created_at <= $6))`,
		k.UserID, k.Method, k.Path, k.Value, now.Add(-Retention), now.Add(-StaleAfter)); err != nil {
		return Proceed, Response{}, fmt.Errorf("clear expired idempotency key: %w", err)
	}
	var facility *string
	if k.FacilityID != "" {
		facility = &k.FacilityID
	}
	tag, err := p.pool.Exec(ctx, `
		INSERT INTO idempotency_keys (user_id, method, path, key, facility_id, request_hash, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (user_id, method, path, key) DO NOTHING`,
		k.UserID, k.Method, k.Path, k.Value, facility, hash, now)
	if err != nil {
		return Proceed, Response{}, fmt.Errorf("claim idempotency key: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return Proceed, Response{}, nil
	}

	var held string
	var status *int
	var contentType, location *string
	var body []byte
	err = p.pool.QueryRow(ctx, `
		SELECT request_hash, status_code, content_type, location, response_body FROM idempotency_keys
		WHERE user_id = $1 AND method = $2 AND path = $3 AND key = $4`,
		k.UserID, k.Method, k.Path, k.Value).Scan(&held, &status, &contentType, &location, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		return InProgress, Response{}, nil // released between our insert and read: let the client retry
	}
	if err != nil {
		return Proceed, Response{}, fmt.Errorf("read idempotency key: %w", err)
	}
	switch {
	case held != hash:
		return Conflict, Response{}, nil
	case status == nil:
		return InProgress, Response{}, nil
	}
	resp := Response{Status: *status, Body: body}
	if contentType != nil {
		resp.ContentType = *contentType
	}
	if location != nil {
		resp.Location = *location
	}
	return Replay, resp, nil
}

// Complete stores the response of the request that claimed the key.
func (p *Postgres) Complete(ctx context.Context, k Key, resp Response, now time.Time) error {
	tag, err := p.pool.Exec(ctx, `
		UPDATE idempotency_keys SET status_code = $5, content_type = $6, location = $7, response_body = $8, completed_at = $9
		WHERE user_id = $1 AND method = $2 AND path = $3 AND key = $4`,
		k.UserID, k.Method, k.Path, k.Value, resp.Status, nullable(resp.ContentType), nullable(resp.Location), resp.Body, now)
	if err != nil {
		return fmt.Errorf("complete idempotency key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errors.New("idempotency key was not claimed")
	}
	return nil
}

// Release forgets the key.
func (p *Postgres) Release(ctx context.Context, k Key) error {
	if _, err := p.pool.Exec(ctx, `DELETE FROM idempotency_keys WHERE user_id = $1 AND method = $2 AND path = $3 AND key = $4`,
		k.UserID, k.Method, k.Path, k.Value); err != nil {
		return fmt.Errorf("release idempotency key: %w", err)
	}
	return nil
}

// Purge deletes keys older than the retention.
func (p *Postgres) Purge(ctx context.Context, now time.Time) (int, error) {
	tag, err := p.pool.Exec(ctx, `DELETE FROM idempotency_keys WHERE created_at <= $1`, now.Add(-Retention))
	if err != nil {
		return 0, fmt.Errorf("purge idempotency keys: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
