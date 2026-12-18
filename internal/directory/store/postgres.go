// Package store is the PostgreSQL implementation of the directory's domain.Store.
//
// The directory is a deliberate read across facilities: a patient has no facility. The exposure is limited to rows the
// doctor opted into (listed_publicly AND bookable), to members who are still doctors of the facility, and to columns that
// are fit for the public (no email, phone, licence numbers or user ids reach the API). Like the doctors store it joins the
// auth-owned users, the facilities and the practitioner credentials (only to know whether the licence is verified).
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/directory/domain"
)

// Postgres implements domain.Store on a pgx pool.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a Postgres-backed store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const cols = `dp.id::text, m.user_id::text, u.full_name, dp.title, dp.specialty, dp.bio, dp.languages, dp.years_experience::int,
	dp.slot_minutes::int, dp.fee_in_person_idr, dp.fee_video_idr, (pc.licence_verified_at IS NOT NULL),
	f.id::text, f.name, COALESCE(NULLIF(f.city, ''), f.address), f.timezone, f.phone,
	rv.avg, COALESCE(rv.n, 0)::int`

const fromAny = `
	FROM doctor_profiles dp
	JOIN memberships m ON m.facility_id = dp.facility_id AND m.user_id = dp.user_id AND m.role = 'doctor'
	JOIN users u ON u.id = dp.user_id
	JOIN facilities f ON f.id = dp.facility_id AND f.kind <> 'pharmacy'
	LEFT JOIN practitioner_credentials pc ON pc.user_id = dp.user_id
	LEFT JOIN LATERAL (SELECT round(avg(r.rating), 1)::float8 AS avg, count(*) AS n FROM doctor_reviews r WHERE r.doctor_profile_id = dp.id) rv ON true`

const from = fromAny + `
	WHERE dp.listed_publicly AND dp.bookable`

func scan(row pgx.Row) (domain.Doctor, error) {
	var d domain.Doctor
	err := row.Scan(&d.ID, &d.UserID, &d.Name, &d.Title, &d.Specialty, &d.About, &d.Languages, &d.YearsExperience,
		&d.SlotMinutes, &d.FeeInPerson, &d.FeeVideo, &d.LicenceVerified,
		&d.Facility.ID, &d.Facility.Name, &d.Facility.Address, &d.Facility.Timezone, &d.Facility.Phone, &d.Rating, &d.ReviewCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Doctor{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Doctor{}, fmt.Errorf("scan listed doctor: %w", err)
	}
	return d, nil
}

var likeEscape = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// Candidates matches the name, the specialty label's code and the facility name (contains, case-insensitive; LIKE
// wildcards escaped). The id comparisons are text so a malformed facility id matches nothing instead of failing the cast.
func (s *Postgres) Candidates(ctx context.Context, f domain.Filter) ([]domain.Doctor, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+cols+from+`
		AND ($1 = '' OR u.full_name ILIKE '%' || $1 || '%' ESCAPE '\' OR f.name ILIKE '%' || $1 || '%' ESCAPE '\' OR dp.specialty = ANY($5::text[]))
		AND ($2 = '' OR dp.specialty = $2)
		AND ($3 = '' OR f.id::text = $3)
		AND (NOT $4 OR dp.fee_video_idr > 0)
		ORDER BY lower(u.full_name), dp.id::text
		LIMIT $6`, likeEscape.Replace(f.Query), f.Specialty, strings.ToLower(f.FacilityID), f.VideoOnly, specialtiesMatching(f.Query), f.Limit)
	if err != nil {
		return nil, fmt.Errorf("list listed doctors: %w", err)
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

// specialtiesMatching returns the specialty codes whose label or code contains the query, so "anak" finds pediatrics.
func specialtiesMatching(q string) []string {
	q = strings.ToLower(strings.TrimSpace(q))
	out := []string{}
	if q == "" {
		return out
	}
	for code, label := range domain.SpecialtyLabels {
		if strings.Contains(strings.ToLower(label), q) || strings.Contains(code, q) {
			out = append(out, code)
		}
	}
	return out
}

// Doctor returns one listed doctor. A malformed id is not found.
func (s *Postgres) Doctor(ctx context.Context, id string) (domain.Doctor, error) {
	return scan(s.pool.QueryRow(ctx, `SELECT `+cols+from+` AND dp.id::text = $1`, strings.ToLower(id)))
}

// Specialties lists the codes with at least one listed doctor.
func (s *Postgres) Specialties(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT dp.specialty`+from+` ORDER BY 1`)
	if err != nil {
		return nil, fmt.Errorf("list specialties: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, fmt.Errorf("scan specialty: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Reviews pages newest first by (created_at, id).
func (s *Postgres) Reviews(ctx context.Context, doctorID string, cur *domain.ReviewCursor, limit int) ([]domain.Review, error) {
	var at *time.Time
	var id *string
	if cur != nil {
		at, id = &cur.CreatedAt, &cur.ID
	}
	rows, err := s.pool.Query(ctx, `SELECT r.id::text, r.author_label, r.rating::int, r.text, r.created_at
		FROM doctor_reviews r WHERE r.doctor_profile_id::text = $1
		AND ($2::timestamptz IS NULL OR (r.created_at, r.id::text) < ($2::timestamptz, $3::text))
		ORDER BY r.created_at DESC, r.id::text DESC LIMIT $4`, strings.ToLower(doctorID), at, id, limit+1)
	if err != nil {
		return nil, fmt.Errorf("list reviews: %w", err)
	}
	defer rows.Close()
	var out []domain.Review
	for rows.Next() {
		var r domain.Review
		if err := rows.Scan(&r.ID, &r.Author, &r.Rating, &r.Text, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan review: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DoctorByUser returns a doctor of one facility whether or not they are still listed: a booking made earlier must stay
// readable. It is never used to list or search.
func (s *Postgres) DoctorByUser(ctx context.Context, facilityID, userID string) (domain.Doctor, error) {
	return scan(s.pool.QueryRow(ctx, `SELECT `+cols+fromAny+` WHERE dp.facility_id::text = $1 AND dp.user_id::text = $2`, strings.ToLower(facilityID), strings.ToLower(userID)))
}
