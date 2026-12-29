// Package store persists the settings module in Postgres. Call settings and connections are always scoped to the
// caller's facility; the practitioner profile is person-level.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/settings/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

const dateFmt = `YYYY-MM-DD`

const credCols = `str_number, COALESCE(to_char(str_expiry, '` + dateFmt + `'), ''),
	sip_number, COALESCE(to_char(sip_expiry, '` + dateFmt + `'), ''),
	stra_number, COALESCE(to_char(stra_expiry, '` + dateFmt + `'), ''),
	sipa_number, COALESCE(to_char(sipa_expiry, '` + dateFmt + `'), '')`

func scanCreds(row pgx.Row, extra ...any) (domain.Credentials, error) {
	var c domain.Credentials
	dst := append([]any{&c.STRNumber, &c.STRExpiry, &c.SIPNumber, &c.SIPExpiry, &c.STRANumber, &c.STRAExpiry, &c.SIPANumber, &c.SIPAExpiry}, extra...)
	err := row.Scan(dst...)
	return c, err
}

// Practitioner implements domain.Store.
func (p *Postgres) Practitioner(ctx context.Context, userID string) (domain.Practitioner, error) {
	return practitioner(ctx, p.pool, userID)
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func practitioner(ctx context.Context, q querier, userID string) (domain.Practitioner, error) {
	var out domain.Practitioner
	err := q.QueryRow(ctx, `SELECT specialty, title, bio, COALESCE(photo_file_id::text, '') FROM practitioner_profiles WHERE user_id = $1`, userID).
		Scan(&out.Specialty, &out.Title, &out.Bio, &out.PhotoFileID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return domain.Practitioner{}, fmt.Errorf("practitioner profile: %w", err)
	}
	c, err := scanCreds(q.QueryRow(ctx, `SELECT `+credCols+`, licence_verified_at FROM practitioner_credentials WHERE user_id = $1`, userID), &out.LicenceVerifiedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return out, nil
		}
		return domain.Practitioner{}, fmt.Errorf("practitioner credentials: %w", err)
	}
	out.Credentials = c
	if out.LicenceVerifiedAt != nil {
		t := out.LicenceVerifiedAt.UTC()
		out.LicenceVerifiedAt = &t
	}
	return out, nil
}

// SavePractitioner implements domain.Store.
func (p *Postgres) SavePractitioner(ctx context.Context, userID string, u domain.ProfileUpdate) (domain.Practitioner, bool, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.Practitioner{}, false, fmt.Errorf("save practitioner: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `INSERT INTO practitioner_credentials (user_id) VALUES ($1) ON CONFLICT (user_id) DO NOTHING`, userID); err != nil {
		return domain.Practitioner{}, false, fmt.Errorf("save practitioner: %w", err)
	}
	cur, err := scanCreds(tx.QueryRow(ctx, `SELECT `+credCols+` FROM practitioner_credentials WHERE user_id = $1 FOR UPDATE`, userID))
	if err != nil {
		return domain.Practitioner{}, false, fmt.Errorf("save practitioner: read credentials: %w", err)
	}
	next := u.Credentials.Apply(cur)
	changed := domain.NumbersChanged(cur, next)
	if _, err := tx.Exec(ctx, `
		UPDATE practitioner_credentials SET
			str_number = $2, str_expiry = $3::date, sip_number = $4, sip_expiry = $5::date,
			stra_number = $6, stra_expiry = $7::date, sipa_number = $8, sipa_expiry = $9::date,
			licence_verified_at = CASE WHEN $10::boolean THEN NULL ELSE licence_verified_at END,
			licence_verified_by = CASE WHEN $10::boolean THEN NULL ELSE licence_verified_by END,
			updated_at = now()
		WHERE user_id = $1`,
		userID, next.STRNumber, nullable(next.STRExpiry), next.SIPNumber, nullable(next.SIPExpiry),
		next.STRANumber, nullable(next.STRAExpiry), next.SIPANumber, nullable(next.SIPAExpiry), changed); err != nil {
		return domain.Practitioner{}, false, fmt.Errorf("save practitioner: credentials: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO practitioner_profiles (user_id, specialty, title, bio, photo_file_id)
		VALUES ($1, $2, $3, $4, $5::uuid)
		ON CONFLICT (user_id) DO UPDATE SET specialty = EXCLUDED.specialty, title = EXCLUDED.title, bio = EXCLUDED.bio,
			photo_file_id = CASE WHEN $6::boolean THEN EXCLUDED.photo_file_id ELSE practitioner_profiles.photo_file_id END,
			updated_at = now()`,
		userID, u.Specialty, u.Title, u.Bio, nullable(u.Photo.Value), u.Photo.Set); err != nil {
		return domain.Practitioner{}, false, fmt.Errorf("save practitioner: profile: %w", err)
	}
	out, err := practitioner(ctx, tx, userID)
	if err != nil {
		return domain.Practitioner{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Practitioner{}, false, fmt.Errorf("save practitioner: %w", err)
	}
	return out, changed, nil
}

// CallSettings implements domain.Store.
func (p *Postgres) CallSettings(ctx context.Context, userID, facilityID string) (domain.CallSettings, bool, error) {
	var s domain.CallSettings
	err := p.pool.QueryRow(ctx, `SELECT speech, screen, room, repeat, rate::float8, voice FROM call_settings WHERE user_id = $1 AND facility_id = $2`,
		userID, facilityID).Scan(&s.Speech, &s.Screen, &s.Room, &s.Repeat, &s.Rate, &s.Voice)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.CallSettings{}, false, nil
	}
	if err != nil {
		return domain.CallSettings{}, false, fmt.Errorf("call settings: %w", err)
	}
	return s, true, nil
}

// SaveCallSettings implements domain.Store.
func (p *Postgres) SaveCallSettings(ctx context.Context, userID, facilityID string, s domain.CallSettings) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO call_settings (user_id, facility_id, speech, screen, room, repeat, rate, voice) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (user_id, facility_id) DO UPDATE SET speech = EXCLUDED.speech, screen = EXCLUDED.screen, room = EXCLUDED.room,
			repeat = EXCLUDED.repeat, rate = EXCLUDED.rate, voice = EXCLUDED.voice, updated_at = now()`,
		userID, facilityID, s.Speech, s.Screen, s.Room, s.Repeat, s.Rate, s.Voice)
	if err != nil {
		return fmt.Errorf("save call settings: %w", err)
	}
	return nil
}

// DeleteCallSettings implements domain.Store.
func (p *Postgres) DeleteCallSettings(ctx context.Context, userID, facilityID string) error {
	if _, err := p.pool.Exec(ctx, `DELETE FROM call_settings WHERE user_id = $1 AND facility_id = $2`, userID, facilityID); err != nil {
		return fmt.Errorf("delete call settings: %w", err)
	}
	return nil
}

// Connections implements domain.Store.
func (p *Postgres) Connections(ctx context.Context, facilityID, userID string) ([]domain.Connection, []domain.Connection, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT key, connected, connected_at, user_id IS NOT NULL
		  FROM integration_connections
		 WHERE facility_id = $1 AND (user_id IS NULL OR user_id = $2)`, facilityID, userID)
	if err != nil {
		return nil, nil, fmt.Errorf("connections: %w", err)
	}
	defer rows.Close()
	var facility, user []domain.Connection
	for rows.Next() {
		var c domain.Connection
		var isUser bool
		if err := rows.Scan(&c.Key, &c.Connected, &c.ConnectedAt, &isUser); err != nil {
			return nil, nil, fmt.Errorf("connections: %w", err)
		}
		if c.ConnectedAt != nil {
			t := c.ConnectedAt.UTC()
			c.ConnectedAt = &t
		}
		if isUser {
			user = append(user, c)
		} else {
			facility = append(facility, c)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("connections: %w", err)
	}
	return facility, user, nil
}

// SetConnection implements domain.Store. Connecting an app that is already connected keeps its original time.
func (p *Postgres) SetConnection(ctx context.Context, facilityID, userID, key string, connected bool, by string, at time.Time) (domain.Connection, error) {
	var c domain.Connection
	err := p.pool.QueryRow(ctx, `
		INSERT INTO integration_connections (facility_id, user_id, key, connected, connected_at, connected_by)
		VALUES ($1, $2::uuid, $3, $4::boolean, CASE WHEN $4::boolean THEN $5::timestamptz END, $6::uuid)
		ON CONFLICT (facility_id, key, (COALESCE(user_id, '00000000-0000-0000-0000-000000000000'::uuid))) DO UPDATE SET
			connected = EXCLUDED.connected,
			connected_at = CASE WHEN NOT EXCLUDED.connected THEN NULL
			                    WHEN integration_connections.connected THEN integration_connections.connected_at
			                    ELSE EXCLUDED.connected_at END,
			connected_by = EXCLUDED.connected_by, updated_at = now()
		RETURNING key, connected, connected_at`,
		facilityID, nullable(userID), key, connected, at, nullable(by)).Scan(&c.Key, &c.Connected, &c.ConnectedAt)
	if err != nil {
		return domain.Connection{}, fmt.Errorf("set connection: %w", err)
	}
	if c.ConnectedAt != nil {
		t := c.ConnectedAt.UTC()
		c.ConnectedAt = &t
	}
	return c, nil
}
