// Package store reads the audit feed from Postgres. Every query is scoped to one facility.
package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/auditlog/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// feed is the facility's audit rows plus the sign-in events of its current staff (from the day they joined).
// $1 is the facility id.
const feed = `
WITH feed AS (
    SELECT a.public_id AS id, a.created_at AS at, a.actor_id, COALESCE(a.actor_role, '') AS role, a.action,
           a.resource AS resource_type, COALESCE(a.resource_id, '') AS resource_id, a.patient_id,
           a.metadata, COALESCE(a.ip, '') AS ip
      FROM audit_logs a
     WHERE a.facility_id = $1
    UNION ALL
    SELECT e.id, e.created_at, e.user_id, m.role, 'auth.' || e.kind, 'user', e.user_id::text, NULL::uuid,
           '{}'::jsonb, e.ip
      FROM auth_events e
      JOIN LATERAL (SELECT mx.role, mx.created_at FROM memberships mx WHERE mx.user_id = e.user_id AND mx.facility_id = $1
                     ORDER BY (mx.role = 'admin') LIMIT 1) m ON e.created_at >= m.created_at
     WHERE e.kind IN ('sign_in', 'sign_in_failed')
)
SELECT f.id, f.at, f.actor_id,
       CASE WHEN f.actor_id IS NULL THEN '' WHEN mm.user_id IS NULL THEN $2 ELSE COALESCE(u.full_name, '') END AS actor_name,
       f.role, f.action, f.resource_type, f.resource_id, f.patient_id, f.metadata, f.ip
  FROM feed f
  LEFT JOIN users u ON u.id = f.actor_id
  LEFT JOIN (SELECT DISTINCT user_id FROM memberships WHERE facility_id = $1) mm ON mm.user_id = f.actor_id`

// where builds the filter clause. Arguments start at $3 ($1 facility, $2 the former-member label).
func where(f domain.Filter, after *domain.Cursor) (string, []any) {
	var conds []string
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, fmt.Sprintf(cond, len(args)+2))
	}
	if f.From != nil {
		add("f.at >= $%d", *f.From)
	}
	if f.To != nil {
		add("f.at < $%d", *f.To)
	}
	if f.ActorID != "" {
		add("f.actor_id = $%d", f.ActorID)
	}
	if f.Role != "" {
		add("f.role = $%d", f.Role)
	}
	if f.Action != "" {
		if strings.HasSuffix(f.Action, ".") {
			add(`f.action LIKE $%d ESCAPE '\'`, likeEscape(f.Action)+"%")
		} else {
			add("f.action = $%d", f.Action)
		}
	}
	if f.PatientID != "" {
		add("f.patient_id = $%d", f.PatientID)
	}
	if f.ResourceType != "" {
		add("f.resource_type = $%d", f.ResourceType)
	}
	if f.Q != "" {
		args = append(args, "%"+likeEscape(f.Q)+"%")
		n := len(args) + 2
		conds = append(conds, fmt.Sprintf(`(f.action ILIKE $%d ESCAPE '\' OR COALESCE(u.full_name, '') ILIKE $%d ESCAPE '\')`, n, n))
	}
	if after != nil {
		args = append(args, after.At, after.ID)
		conds = append(conds, fmt.Sprintf("(f.at, f.id) < ($%d, $%d::uuid)", len(args)+1, len(args)+2))
	}
	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (p *Postgres) query(ctx context.Context, f domain.Filter, after *domain.Cursor, limit int) (pgx.Rows, error) {
	w, args := where(f, after)
	sql := feed + w + " ORDER BY f.at DESC, f.id DESC LIMIT " + fmt.Sprint(limit)
	rows, err := p.pool.Query(ctx, sql, append([]any{f.FacilityID, domain.FormerMember}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("query audit feed: %w", err)
	}
	return rows, nil
}

func scan(rows pgx.Rows) (domain.Entry, error) {
	var (
		e       domain.Entry
		actorID *string
		patient *string
		meta    map[string]any
		at      time.Time
	)
	if err := rows.Scan(&e.ID, &at, &actorID, &e.Actor.Name, &e.Actor.Role, &e.Action, &e.ResourceType, &e.ResourceID, &patient, &meta, &e.IP); err != nil {
		return domain.Entry{}, fmt.Errorf("scan audit entry: %w", err)
	}
	e.At = at.UTC()
	if actorID != nil {
		e.Actor.UserID = *actorID
	}
	if patient != nil {
		e.PatientID = *patient
	}
	if meta == nil {
		meta = map[string]any{}
	}
	e.Metadata = meta
	return e, nil
}

// List implements domain.Store.
func (p *Postgres) List(ctx context.Context, f domain.Filter, after *domain.Cursor, limit int) ([]domain.Entry, error) {
	rows, err := p.query(ctx, f, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Entry{}
	for rows.Next() {
		e, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Count implements domain.Store.
func (p *Postgres) Count(ctx context.Context, f domain.Filter, max int) (int, error) {
	w, args := where(f, nil)
	sql := "SELECT count(*) FROM (" + feed + w + fmt.Sprintf(" LIMIT %d) c", max+1)
	var n int
	if err := p.pool.QueryRow(ctx, sql, append([]any{f.FacilityID, domain.FormerMember}, args...)...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count audit feed: %w", err)
	}
	return n, nil
}

// Stream implements domain.Store.
func (p *Postgres) Stream(ctx context.Context, f domain.Filter, max int, fn func(domain.Entry) error) error {
	rows, err := p.query(ctx, f, nil, max)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scan(rows)
		if err != nil {
			return err
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Insert implements domain.Store.
func (p *Postgres) Insert(ctx context.Context, e domain.NewEvent) (string, error) {
	meta := []byte("{}")
	if len(e.Metadata) > 0 {
		var err error
		if meta, err = json.Marshal(e.Metadata); err != nil {
			return "", fmt.Errorf("encode audit metadata: %w", err)
		}
	}
	var patient, resourceID, ip *string
	if e.PatientID != "" {
		patient = &e.PatientID
	}
	if e.ResourceID != "" {
		resourceID = &e.ResourceID
	}
	if e.IP != "" {
		ip = &e.IP
	}
	var id string
	err := p.pool.QueryRow(ctx,
		`INSERT INTO audit_logs (facility_id, actor_id, actor_role, action, resource, resource_id, patient_id, metadata, ip)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING public_id`,
		e.FacilityID, e.ActorID, e.ActorRole, e.Action, e.ResourceType, resourceID, patient, meta, ip).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("insert audit event: %w", err)
	}
	return id, nil
}
