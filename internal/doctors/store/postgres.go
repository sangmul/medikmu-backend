// Package store is the PostgreSQL implementation of doctors' domain.Store.
//
// Doctors are the memberships with role 'doctor' joined to the auth-owned `users` table (same deliberate shortcut
// as the facilities store) and left-joined to doctor_profiles, so a doctor without a profile row still appears with
// the profile defaults. The STR/SIP number and expiry read through to the person-level practitioner_credentials (written
// at invite acceptance and by /me/practitioner) whenever the facility profile has none of its own, so there is one
// source of truth for a doctor who has not typed them again. A removed member's profile row is kept but hidden, because every query starts at memberships.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/doctors/domain"
)

// Postgres implements domain.Store on a pgx pool.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a Postgres-backed store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// from joins a facility's doctor members to their (optional) profile. $1 is always the facility id.
const from = `
	FROM memberships m
	JOIN users u ON u.id = m.user_id
	LEFT JOIN doctor_profiles dp ON dp.facility_id = m.facility_id AND dp.user_id = m.user_id
	LEFT JOIN practitioner_credentials pc ON pc.user_id = m.user_id
	WHERE m.facility_id = $1 AND m.role = 'doctor'`

const cols = `m.user_id::text, u.full_name, COALESCE(u.email, ''), m.created_at,
	COALESCE(dp.phone, ''), COALESCE(dp.specialty, 'general_practice'), COALESCE(dp.title, ''), COALESCE(dp.bio, ''),
	COALESCE(NULLIF(dp.str_number, ''), pc.str_number, ''), COALESCE(to_char(COALESCE(dp.str_expiry, pc.str_expiry), 'YYYY-MM-DD'), ''),
	COALESCE(NULLIF(dp.sip_number, ''), pc.sip_number, ''), COALESCE(to_char(COALESCE(dp.sip_expiry, pc.sip_expiry), 'YYYY-MM-DD'), ''),
	COALESCE(dp.slot_minutes, 30)::int, COALESCE(dp.fee_in_person_idr, 0), COALESCE(dp.fee_video_idr, 0),
	COALESCE(dp.bookable, false), COALESCE(dp.listed_publicly, false), dp.updated_at`

func scan(row pgx.Row) (domain.Doctor, error) {
	var d domain.Doctor
	var updated *time.Time
	err := row.Scan(&d.UserID, &d.FullName, &d.Email, &d.JoinedAt,
		&d.Phone, &d.Specialty, &d.Title, &d.Bio, &d.STRNumber, &d.STRExpiry, &d.SIPNumber, &d.SIPExpiry,
		&d.SlotMinutes, &d.FeeInPersonIDR, &d.FeeVideoIDR, &d.Bookable, &d.ListedPublicly, &updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Doctor{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Doctor{}, fmt.Errorf("scan doctor: %w", err)
	}
	if updated != nil {
		d.UpdatedAt = *updated
	}
	return d, nil
}

var likeEscape = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// List is keyset-paginated (lower(full_name), user_id as text: ids are lower-case hex, so the order equals uuid order,
// and a malformed id or cursor simply matches nothing instead of failing the cast). Search matches the name (contains); LIKE wildcards in the
// query are escaped.
func (s *Postgres) List(ctx context.Context, facilityID string, f domain.ListFilter) ([]domain.Doctor, error) {
	var curName, curID *string
	if f.Cursor != nil {
		curName, curID = &f.Cursor.Name, &f.Cursor.ID
	}
	rows, err := s.pool.Query(ctx, `SELECT `+cols+from+`
		AND ($2 = '' OR u.full_name ILIKE '%' || $2 || '%' ESCAPE '\')
		AND ($3 = '' OR COALESCE(dp.specialty, 'general_practice') = $3)
		AND ($4::boolean IS NULL OR COALESCE(dp.bookable, false) = $4)
		AND ($5::text IS NULL OR (lower(u.full_name), m.user_id::text) > ($5::text, $6::text))
		ORDER BY lower(u.full_name), m.user_id::text
		LIMIT $7`, facilityID, likeEscape.Replace(f.Query), f.Specialty, f.Bookable, curName, curID, f.Limit+1)
	if err != nil {
		return nil, fmt.Errorf("list doctors: %w", err)
	}
	defer rows.Close()
	var out []domain.Doctor
	for rows.Next() {
		d, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Postgres) Get(ctx context.Context, facilityID, userID string) (domain.Doctor, error) {
	return scan(s.pool.QueryRow(ctx, `SELECT `+cols+from+` AND m.user_id::text = lower($2::text) LIMIT 1`, facilityID, userID))
}

// Save upserts the profile of a doctor member; the insert only happens when the membership exists.
func (s *Postgres) Save(ctx context.Context, facilityID, userID string, p domain.Profile, at time.Time) (domain.Doctor, error) {
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO doctor_profiles (facility_id, user_id, specialty, title, bio, phone, str_number, str_expiry,
			sip_number, sip_expiry, slot_minutes, fee_in_person_idr, fee_video_idr, bookable, listed_publicly,
			created_at, updated_at)
		SELECT m.facility_id, m.user_id, $3, $4, $5, $6, $7, $8::date, $9, $10::date, $11, $12, $13, $14, $15, $16, $16
		FROM memberships m
		WHERE m.facility_id = $1 AND m.user_id::text = lower($2::text) AND m.role = 'doctor'
		LIMIT 1
		ON CONFLICT (facility_id, user_id) DO UPDATE SET
			specialty = EXCLUDED.specialty, title = EXCLUDED.title, bio = EXCLUDED.bio, phone = EXCLUDED.phone,
			str_number = EXCLUDED.str_number, str_expiry = EXCLUDED.str_expiry,
			sip_number = EXCLUDED.sip_number, sip_expiry = EXCLUDED.sip_expiry,
			slot_minutes = EXCLUDED.slot_minutes, fee_in_person_idr = EXCLUDED.fee_in_person_idr,
			fee_video_idr = EXCLUDED.fee_video_idr, bookable = EXCLUDED.bookable,
			listed_publicly = EXCLUDED.listed_publicly, updated_at = EXCLUDED.updated_at`,
		facilityID, userID, p.Specialty, p.Title, p.Bio, p.Phone, p.STRNumber, nullable(p.STRExpiry),
		p.SIPNumber, nullable(p.SIPExpiry), p.SlotMinutes, p.FeeInPersonIDR, p.FeeVideoIDR, p.Bookable, p.ListedPublicly, at)
	if err != nil {
		return domain.Doctor{}, fmt.Errorf("save doctor profile: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.Doctor{}, domain.ErrNotFound
	}
	return s.Get(ctx, facilityID, userID)
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
