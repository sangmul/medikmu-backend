// Package store is the PostgreSQL implementation of files' domain.Store. All queries are parameterized.
package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/files/domain"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a Postgres-backed store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const cols = `id, owner_user_id, COALESCE(facility_id::text, ''), purpose, storage_key, file_name, content_type,
	size_bytes, sha256, status, COALESCE(attached_to_type, ''), COALESCE(attached_to_id, ''), created_at`

func scan(row pgx.Row) (domain.File, error) {
	var f domain.File
	err := row.Scan(&f.ID, &f.OwnerUserID, &f.FacilityID, &f.Purpose, &f.StorageKey, &f.FileName, &f.ContentType,
		&f.SizeBytes, &f.SHA256, &f.Status, &f.AttachedToType, &f.AttachedToID, &f.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.File{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.File{}, fmt.Errorf("scan file: %w", err)
	}
	return f, nil
}

func (p *Postgres) Insert(ctx context.Context, f domain.File) (domain.File, error) {
	return scan(p.pool.QueryRow(ctx, `
		INSERT INTO files (owner_user_id, purpose, storage_key, file_name, content_type, size_bytes, sha256, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+cols,
		f.OwnerUserID, f.Purpose, f.StorageKey, f.FileName, f.ContentType, f.SizeBytes, f.SHA256, f.Status))
}

func (p *Postgres) ByID(ctx context.Context, id string) (domain.File, error) {
	if !uuidRe.MatchString(id) {
		return domain.File{}, domain.ErrNotFound
	}
	return scan(p.pool.QueryRow(ctx, `SELECT `+cols+` FROM files WHERE id = $1`, id))
}

func (p *Postgres) MarkReady(ctx context.Context, id string) (bool, error) {
	tag, err := p.pool.Exec(ctx, `UPDATE files SET status = 'ready' WHERE id = $1 AND status = 'pending'`, id)
	if err != nil {
		return false, fmt.Errorf("mark ready: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (p *Postgres) MarkDeleted(ctx context.Context, id string) error {
	if _, err := p.pool.Exec(ctx, `UPDATE files SET status = 'deleted' WHERE id = $1`, id); err != nil {
		return fmt.Errorf("mark deleted: %w", err)
	}
	return nil
}

func (p *Postgres) Attach(ctx context.Context, id, ownerUserID, attachedType, attachedID string) error {
	tag, err := p.pool.Exec(ctx, `
		UPDATE files SET attached_to_type = $3, attached_to_id = $4
		WHERE id = $1 AND owner_user_id = $2 AND status = 'ready' AND attached_to_type IS NULL AND facility_id IS NULL`,
		id, ownerUserID, attachedType, attachedID)
	if err != nil {
		return fmt.Errorf("attach file: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrAlreadyAttached
	}
	return nil
}

func (p *Postgres) AttachToFacility(ctx context.Context, ownerUserID, facilityID, purpose string, fileIDs []string) error {
	for _, id := range fileIDs {
		if !uuidRe.MatchString(id) {
			return domain.ErrNotFound
		}
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `
		UPDATE files SET facility_id = $2
		WHERE id = ANY($4::uuid[]) AND owner_user_id = $1 AND purpose = $3 AND status = 'ready'
		  AND attached_to_type IS NULL AND (facility_id IS NULL OR facility_id = $2)`,
		ownerUserID, facilityID, purpose, fileIDs)
	if err != nil {
		return fmt.Errorf("attach to facility: %w", err)
	}
	if int(tag.RowsAffected()) != distinct(fileIDs) {
		return domain.ErrNotFound // some file is not the owner's, not ready, of another purpose or facility: nothing changes
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func (p *Postgres) CheckAttachable(ctx context.Context, ownerUserID, facilityID, purpose string, fileIDs []string) error {
	for _, id := range fileIDs {
		if !uuidRe.MatchString(id) {
			return domain.ErrNotFound
		}
	}
	var n int
	err := p.pool.QueryRow(ctx, `
		SELECT count(*) FROM files
		WHERE id = ANY($4::uuid[]) AND owner_user_id = $1 AND purpose = $3 AND status = 'ready'
		  AND attached_to_type IS NULL AND (facility_id IS NULL OR facility_id::text = $2)`,
		ownerUserID, facilityID, purpose, fileIDs).Scan(&n)
	if err != nil {
		return fmt.Errorf("check attachable: %w", err)
	}
	if n != distinct(fileIDs) {
		return domain.ErrNotFound
	}
	return nil
}

// distinct counts unique ids: a repeated id in a request must not make the count look short.
func distinct(ids []string) int {
	seen := map[string]bool{}
	for _, id := range ids {
		seen[strings.ToLower(id)] = true
	}
	return len(seen)
}

func (p *Postgres) Stale(ctx context.Context, pendingBefore, readyBefore time.Time, limit int) ([]domain.File, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT `+cols+` FROM files
		WHERE (status = 'pending' AND created_at < $1)
		   OR (status = 'ready' AND created_at < $2 AND attached_to_type IS NULL AND facility_id IS NULL AND purpose <> 'avatar')
		ORDER BY created_at LIMIT $3`, pendingBefore, readyBefore, limit)
	if err != nil {
		return nil, fmt.Errorf("query stale files: %w", err)
	}
	defer rows.Close()
	var out []domain.File
	for rows.Next() {
		f, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
