// Package store persists consents. Every query filters by facility_id.
package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/consent/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// The register shows the patient's name: it is joined here at read time (a plain join on the patients table, like the
// records and billing stores do) and never copied into the consent.
const cols = `c.id::text, c.facility_id::text, c.patient_id::text, c.type, COALESCE(c.scope, ''), c.given_by, c.relation, c.statement, c.signature, c.witness,
	to_char(c.consent_date, 'YYYY-MM-DD'), COALESCE(to_char(c.until, 'YYYY-MM-DD'), ''), c.at, COALESCE(c.recorded_by::text, ''), COALESCE(ru.full_name, ''),
	c.withdrawn_at, COALESCE(wu.full_name, ''), COALESCE(c.withdrawn_reason, ''), p.full_name`

const from = ` FROM patient_consents c
	JOIN patients p ON p.id = c.patient_id AND p.facility_id = c.facility_id
	LEFT JOIN users ru ON ru.id = c.recorded_by
	LEFT JOIN users wu ON wu.id = c.withdrawn_by`

func scan(row pgx.Row) (domain.Consent, error) {
	var c domain.Consent
	var wAt *time.Time
	var wBy, wReason string
	if err := row.Scan(&c.ID, &c.FacilityID, &c.PatientID, &c.Type, &c.Scope, &c.GivenBy, &c.Relation, &c.Statement, &c.Signature, &c.Witness,
		&c.Date, &c.Until, &c.At, &c.RecordedBy.ID, &c.RecordedBy.Name, &wAt, &wBy, &wReason, &c.PatientName); err != nil {
		return domain.Consent{}, err
	}
	c.At = c.At.UTC()
	if wAt != nil {
		c.Withdrawn = &domain.Withdrawal{At: wAt.UTC(), By: wBy, Reason: wReason}
	}
	return c, nil
}

func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// Insert implements domain.Store.
func (s *Postgres) Insert(ctx context.Context, c domain.Consent) (domain.Consent, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO patient_consents (facility_id, patient_id, type, scope, given_by, relation, statement, signature, witness, consent_date, at, until, recorded_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::date, $11, $12::date, $13) RETURNING id::text`,
		c.FacilityID, c.PatientID, c.Type, nullable(c.Scope), c.GivenBy, c.Relation, c.Statement, c.Signature, c.Witness, c.Date, c.At, nullable(c.Until), c.RecordedBy.ID).Scan(&id)
	if err != nil {
		return domain.Consent{}, fmt.Errorf("insert consent: %w", err)
	}
	return s.ByID(ctx, c.FacilityID, id)
}

// ByID implements domain.Store.
func (s *Postgres) ByID(ctx context.Context, facilityID, id string) (domain.Consent, error) {
	c, err := scan(s.pool.QueryRow(ctx, `SELECT `+cols+from+` WHERE c.facility_id = $1 AND c.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Consent{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Consent{}, fmt.Errorf("consent by id: %w", err)
	}
	return c, nil
}

func encodeCursor(c domain.Consent) string {
	return base64.RawURLEncoding.EncodeToString([]byte(c.At.Format(time.RFC3339Nano) + "|" + c.ID))
}

func decodeCursor(s string) (time.Time, string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, "", false
	}
	at, id, ok := strings.Cut(string(raw), "|")
	if !ok {
		return time.Time{}, "", false
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	return t, id, err == nil && id != ""
}

// List implements domain.Store.
func (s *Postgres) List(ctx context.Context, facilityID string, f domain.Filter) (domain.Page, error) {
	where := []string{"c.facility_id = $1"}
	args := []any{facilityID}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}
	if f.PatientID != "" {
		add("c.patient_id = ?::uuid", f.PatientID)
	}
	if f.Type != "" {
		add("c.type = ?", f.Type)
	}
	switch f.Status {
	case domain.StatusActive:
		add("c.withdrawn_at IS NULL AND (c.until IS NULL OR c.until >= ?::date)", f.Today)
	case domain.StatusWithdrawn:
		where = append(where, "c.withdrawn_at IS NOT NULL")
	case domain.StatusInactive:
		add("(c.withdrawn_at IS NOT NULL OR c.until < ?::date)", f.Today)
	case domain.StatusExpired:
		add("c.withdrawn_at IS NULL AND c.until < ?::date", f.Today)
	}
	if f.From != "" {
		add("c.consent_date >= ?::date", f.From)
	}
	if f.To != "" {
		add("c.consent_date <= ?::date", f.To)
	}
	if f.Query != "" {
		add(`p.full_name ILIKE '%' || replace(replace(replace(?, '\', '\\'), '%', '\%'), '_', '\_') || '%'`, f.Query)
	}
	if f.Cursor != "" {
		at, id, ok := decodeCursor(f.Cursor)
		if !ok {
			return domain.Page{}, domain.ErrBadCursor
		}
		args = append(args, at, id)
		where = append(where, fmt.Sprintf("(c.at, c.id) < ($%d, $%d::uuid)", len(args)-1, len(args)))
	}
	limit := f.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	args = append(args, limit+1)
	rows, err := s.pool.Query(ctx, `SELECT `+cols+from+` WHERE `+strings.Join(where, " AND ")+fmt.Sprintf(` ORDER BY c.at DESC, c.id DESC LIMIT $%d`, len(args)), args...)
	if err != nil {
		return domain.Page{}, fmt.Errorf("list consents: %w", err)
	}
	defer rows.Close()
	var page domain.Page
	for rows.Next() {
		c, err := scan(rows)
		if err != nil {
			return domain.Page{}, fmt.Errorf("list consents: %w", err)
		}
		page.Consents = append(page.Consents, c)
	}
	if err := rows.Err(); err != nil {
		return domain.Page{}, fmt.Errorf("list consents: %w", err)
	}
	if len(page.Consents) > limit {
		page.Consents = page.Consents[:limit]
		page.Next = encodeCursor(page.Consents[limit-1])
	}
	return page, nil
}

// ActiveByType implements domain.Store.
func (s *Postgres) ActiveByType(ctx context.Context, facilityID, patientID, today string) (map[string]domain.Consent, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT ON (c.type) `+cols+from+`
		WHERE c.facility_id = $1 AND c.patient_id = $2 AND c.withdrawn_at IS NULL AND (c.until IS NULL OR c.until >= $3::date)
		ORDER BY c.type, c.at DESC, c.id DESC`, facilityID, patientID, today)
	if err != nil {
		return nil, fmt.Errorf("active consents: %w", err)
	}
	defer rows.Close()
	out := map[string]domain.Consent{}
	for rows.Next() {
		c, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("active consents: %w", err)
		}
		out[c.Type] = c
	}
	return out, rows.Err()
}

// Withdraw implements domain.Store.
func (s *Postgres) Withdraw(ctx context.Context, facilityID, id, userID, reason string, at time.Time) (domain.Consent, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE patient_consents SET withdrawn_at = $3, withdrawn_by = $4, withdrawn_reason = $5
		WHERE facility_id = $1 AND id = $2 AND withdrawn_at IS NULL`, facilityID, id, at, userID, reason)
	if err != nil {
		return domain.Consent{}, fmt.Errorf("withdraw consent: %w", err)
	}
	c, err := s.ByID(ctx, facilityID, id)
	if err != nil {
		return domain.Consent{}, err
	}
	if tag.RowsAffected() == 0 {
		return domain.Consent{}, domain.ErrAlreadyWithdrawn
	}
	return c, nil
}
