// Package store is the Postgres implementation of the privacy store.
//
// The access log reads audit_logs, users and facilities, and the redeem and enforcement queries read patient_links and
// family_members. These are narrow, deliberate cross-module reads: the log shows the patient who touched their record
// (display name, role and facility name only, never ids or emails), and the facility check asks one yes/no question.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/privacy/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// classified maps the audit actions the patient is shown to (action, resource). Anything not listed (sign-ins,
// listings of other people, administration) is not part of the patient's log.
var classified = map[string][2]string{
	"patient.read": {"view", "record"}, "patient.update": {"update", "record"}, "patient.create": {"create", "record"},
	"record.read": {"view", "record"}, "record.chart_read": {"view", "record"}, "record.trend_read": {"view", "record"}, "record.list": {"view", "record"},
	"record.create": {"create", "record"}, "record.update": {"update", "record"}, "record.addendum": {"update", "record"}, "record.sign": {"update", "record"},
	"record.print": {"export", "record"},
	"ecg.read":     {"view", "record"}, "ecg.create": {"create", "record"}, "ecg.update": {"update", "record"}, "ecg.review": {"update", "record"},
	"lab.result.read": {"view", "lab_result"}, "lab.result.list": {"view", "lab_result"}, "lab.value.read": {"view", "lab_result"},
	"lab.result.enter": {"create", "lab_result"}, "lab.result.review": {"update", "lab_result"},
	"lab.order.create": {"create", "lab_result"}, "lab.order.read": {"view", "lab_result"},
	"rx.read": {"view", "prescription"}, "rx.pharmacy_read": {"view", "prescription"}, "rx.create": {"create", "prescription"},
	"rx.ready": {"update", "prescription"}, "rx.collect": {"update", "prescription"}, "rx.return": {"update", "prescription"},
	"pdf.prescription": {"export", "prescription"}, "pdf.lab_result": {"export", "lab_result"}, "pdf.lab_requisition": {"export", "lab_result"},
	"pdf.patient_summary": {"export", "record"}, "pdf.ecg": {"export", "record"},
	"sharing_code.redeem": {"view", "kia_book"},
}

// logCase is the SQL CASE that turns an audit action into the two enums. Built from classified, never from input.
func logCase(idx int) string {
	var b strings.Builder
	b.WriteString("CASE a.action")
	for action, ar := range classified {
		fmt.Fprintf(&b, " WHEN '%s' THEN '%s'", action, ar[idx])
	}
	b.WriteString(" END")
	return b.String()
}

func actions() []string {
	out := make([]string, 0, len(classified))
	for a := range classified {
		out = append(out, a)
	}
	return out
}

// AccessLog returns the audit rows about the patient's linked records, and the redeems of their codes.
func (s *Postgres) AccessLog(ctx context.Context, f domain.LogFilter) (domain.LogPage, error) {
	patientIDs := make([]string, 0, len(f.PatientMembers))
	for id := range f.PatientMembers {
		patientIDs = append(patientIDs, id)
	}
	args := []any{patientIDs, f.MemberIDs, actions(), f.ExcludeActorID}
	cond := ""
	add := func(c string, v any) {
		args = append(args, v)
		cond += " AND " + fmt.Sprintf(c, len(args))
	}
	if f.From != nil {
		add("a.created_at >= $%d", *f.From)
	}
	if f.To != nil {
		add("a.created_at < $%d", *f.To)
	}
	if f.Cursor != nil {
		args = append(args, f.Cursor.At, f.Cursor.ID)
		cond += fmt.Sprintf(" AND (a.created_at, a.id) < ($%d, $%d)", len(args)-1, len(args))
	}
	args = append(args, f.Limit+1)
	rows, err := s.pool.Query(ctx, `
		SELECT a.id, a.public_id::text, a.created_at, COALESCE(a.patient_id::text, ''), COALESCE(a.resource_id, ''),
		       `+logCase(0)+`, `+logCase(1)+`, a.action,
		       COALESCE(u.full_name, ''), COALESCE(a.actor_role, ''), COALESCE(fa.name, '')
		FROM audit_logs a
		LEFT JOIN users u ON u.id = a.actor_id
		LEFT JOIN facilities fa ON fa.id = a.facility_id
		WHERE (a.patient_id = ANY($1::uuid[]) OR (a.action = 'sharing_code.redeem' AND a.resource_id = ANY($2::text[])))
		  AND a.action = ANY($3::text[])
		  AND COALESCE(a.actor_role, '') <> 'patient'
		  AND ($4 = '' OR a.actor_id::text IS DISTINCT FROM $4)`+cond+`
		ORDER BY a.created_at DESC, a.id DESC
		LIMIT $`+fmt.Sprint(len(args)), args...)
	if err != nil {
		return domain.LogPage{}, fmt.Errorf("access log: %w", err)
	}
	defer rows.Close()
	var page domain.LogPage
	var lastAt time.Time
	var lastID int64
	for rows.Next() {
		var id int64
		var e domain.LogEntry
		var patientID, resourceID, action string
		if err := rows.Scan(&id, &e.ID, &e.At, &patientID, &resourceID, &e.Action, &e.Resource, &action, &e.ActorName, &e.ActorRole, &e.FacilityName); err != nil {
			return domain.LogPage{}, fmt.Errorf("scan access log: %w", err)
		}
		e.FamilyMemberID = f.PatientMembers[patientID]
		if action == "sharing_code.redeem" {
			e.FamilyMemberID = resourceID
			e.Basis = domain.BasisPatientGrant
		} else {
			e.Basis = domain.BasisTreatment
		}
		if len(page.Entries) == f.Limit { // the extra row only tells there is a next page
			page.Next = &domain.LogCursor{At: lastAt, ID: lastID}
			break
		}
		page.Entries = append(page.Entries, e)
		lastAt, lastID = e.At, id
	}
	return page, rows.Err()
}

// Grants lists the stored grants of a member.
func (s *Postgres) Grants(ctx context.Context, memberID string) ([]domain.Grant, error) {
	rows, err := s.pool.Query(ctx, `SELECT g.id::text, g.grantee_facility_id::text, f.name, g.scope, g.access, g.allowed, g.updated_at
		FROM sharing_grants g JOIN facilities f ON f.id = g.grantee_facility_id
		WHERE g.family_member_id::text = $1 ORDER BY g.created_at, g.id`, strings.ToLower(memberID))
	if err != nil {
		return nil, fmt.Errorf("list grants: %w", err)
	}
	defer rows.Close()
	out := []domain.Grant{}
	for rows.Next() {
		var g domain.Grant
		if err := rows.Scan(&g.ID, &g.FacilityID, &g.FacilityName, &g.Scope, &g.Access, &g.Allowed, &g.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan grant: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// UpdateGrant sets allowed on a stored grant of a member the user owns. It returns the grant and its member id.
func (s *Postgres) UpdateGrant(ctx context.Context, userID, grantID string, allowed bool, now time.Time) (domain.Grant, string, error) {
	var g domain.Grant
	var memberID string
	err := s.pool.QueryRow(ctx, `
		WITH upd AS (
		    UPDATE sharing_grants g SET allowed = $3, updated_at = $4
		    WHERE g.id::text = $2 AND g.family_member_id IN (SELECT id FROM family_members WHERE user_id::text = $1)
		    RETURNING g.id, g.family_member_id, g.grantee_facility_id, g.scope, g.access, g.allowed, g.updated_at)
		SELECT upd.id::text, upd.family_member_id::text, upd.grantee_facility_id::text, f.name, upd.scope, upd.access, upd.allowed, upd.updated_at
		FROM upd JOIN facilities f ON f.id = upd.grantee_facility_id`,
		strings.ToLower(userID), strings.ToLower(grantID), allowed, now).
		Scan(&g.ID, &memberID, &g.FacilityID, &g.FacilityName, &g.Scope, &g.Access, &g.Allowed, &g.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Grant{}, "", domain.ErrGrantNotFound
	}
	if err != nil {
		return domain.Grant{}, "", fmt.Errorf("update grant: %w", err)
	}
	return g, memberID, nil
}

// HasLinkAt reports whether any member of the user has an active link at the facility.
func (s *Postgres) HasLinkAt(ctx context.Context, userID, facilityID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM patient_links WHERE user_id::text = $1 AND facility_id::text = $2 AND status = 'active')`,
		strings.ToLower(userID), strings.ToLower(facilityID)).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check link: %w", err)
	}
	return ok, nil
}

// CreateCode stores a code hash and retires the member's older unredeemed codes of the scope.
func (s *Postgres) CreateCode(ctx context.Context, memberID, userID, scope string, hash []byte, expiresAt, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE sharing_codes SET redeemed_at = $3 WHERE family_member_id::text = $1 AND scope = $2 AND redeemed_at IS NULL`,
		strings.ToLower(memberID), scope, now); err != nil {
		return fmt.Errorf("retire codes: %w", err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO sharing_codes (code_hash, family_member_id, user_id, scope, expires_at) VALUES ($1, $2::uuid, $3::uuid, $4, $5)`,
		hash, memberID, userID, scope, expiresAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return domain.ErrDuplicateCode
	}
	if err != nil {
		return fmt.Errorf("insert code: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// Redeem consumes a valid code and grants the facility access, atomically.
func (s *Postgres) Redeem(ctx context.Context, hash []byte, facilityID, byUserID string, now time.Time) (domain.Redeemed, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Redeemed{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var r domain.Redeemed
	err = tx.QueryRow(ctx, `
		WITH used AS (
		    UPDATE sharing_codes SET redeemed_at = $2, redeemed_by = $3::uuid
		    WHERE code_hash = $1 AND redeemed_at IS NULL AND expires_at > $2
		    RETURNING family_member_id, scope)
		SELECT m.id::text, m.full_name, m.birth_date, m.sex, used.scope
		FROM used JOIN family_members m ON m.id = used.family_member_id`, hash, now, byUserID).
		Scan(&r.MemberID, &r.FullName, &r.BirthDate, &r.Sex, &r.Scope)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Redeemed{}, domain.ErrCodeInvalid
	}
	if err != nil {
		return domain.Redeemed{}, fmt.Errorf("redeem code: %w", err)
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO sharing_grants (family_member_id, grantee_facility_id, scope, access, allowed, created_at, updated_at)
		VALUES ($1, $2, $3, 'read', true, $4, $4)
		ON CONFLICT (family_member_id, grantee_facility_id, scope) DO UPDATE SET allowed = true, updated_at = $4
		RETURNING id::text`, r.MemberID, facilityID, r.Scope, now).Scan(&r.GrantID)
	if err != nil {
		return domain.Redeemed{}, fmt.Errorf("grant access: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Redeemed{}, fmt.Errorf("commit: %w", err)
	}
	return r, nil
}

// Allowed reports whether the facility may open the scope of the member.
func (s *Postgres) Allowed(ctx context.Context, facilityID, memberID, scope string, _ time.Time) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM patient_links WHERE family_member_id::text = $2 AND facility_id::text = $1 AND status = 'active')
		    OR EXISTS (SELECT 1 FROM sharing_grants WHERE family_member_id::text = $2 AND grantee_facility_id::text = $1
		               AND allowed AND (scope = $3 OR scope = 'all'))`,
		strings.ToLower(facilityID), strings.ToLower(memberID), scope).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check access: %w", err)
	}
	return ok, nil
}
