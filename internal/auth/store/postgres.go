// Package store is the PostgreSQL implementation of auth's domain.Store.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

// Postgres implements domain.Store on a pgx pool. All queries are parameterized.
type Postgres struct {
	pool *pgxpool.Pool
}

var (
	_ domain.Store      = (*Postgres)(nil)
	_ domain.PhoneStore = (*Postgres)(nil)
)

// New returns a Postgres-backed store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const (
	pgUniqueViolation = "23505"
	emailConstraint   = "users_email_key"
	phoneConstraint   = "users_phone_key"
)

func (p *Postgres) CreateUser(ctx context.Context, u domain.User) (domain.User, error) {
	var phone *string
	if u.Phone != "" {
		phone = &u.Phone
	}
	err := p.pool.QueryRow(ctx, `
		INSERT INTO users (email, phone, password_hash, full_name)
		VALUES ($1, $2, $3, $4)
		RETURNING id, created_at`,
		u.Email, phone, u.PasswordHash, u.FullName,
	).Scan(&u.ID, &u.CreatedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
			switch pgErr.ConstraintName {
			case emailConstraint:
				return domain.User{}, domain.ErrEmailTaken
			case phoneConstraint:
				return domain.User{}, domain.ErrPhoneTaken
			}
		}
		return domain.User{}, fmt.Errorf("insert user: %w", err)
	}
	return u, nil
}

func (p *Postgres) UserByEmail(ctx context.Context, email string) (domain.User, error) {
	return p.scanUser(p.pool.QueryRow(ctx, userSelect+` WHERE email = $1`, email))
}

func (p *Postgres) UserByID(ctx context.Context, id string) (domain.User, error) {
	return p.scanUser(p.pool.QueryRow(ctx, userSelect+` WHERE id = $1`, id))
}

const userCols = `id, COALESCE(email, ''), COALESCE(phone, ''), (phone_verified_at IS NOT NULL), (email_verified_at IS NOT NULL),
	COALESCE(password_hash, ''), full_name, COALESCE(avatar_file_id::text, ''), locale, created_at`

const userSelect = `SELECT ` + userCols + ` FROM users`

// UpdateProfile changes the name and phone. Changing the phone clears its verification.
func (p *Postgres) UpdateProfile(ctx context.Context, userID, fullName, phone string) (domain.User, error) {
	var phoneArg *string
	if phone != "" {
		phoneArg = &phone
	}
	u, err := p.scanUser(p.pool.QueryRow(ctx, `
		UPDATE users SET full_name = $2,
			phone_verified_at = CASE WHEN phone IS DISTINCT FROM $3 THEN NULL ELSE phone_verified_at END,
			phone = $3
		WHERE id = $1
		RETURNING `+userCols,
		userID, fullName, phoneArg))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation && pgErr.ConstraintName == phoneConstraint {
		return domain.User{}, domain.ErrPhoneTaken
	}
	return u, err
}

func (p *Postgres) scanUser(row pgx.Row) (domain.User, error) {
	var u domain.User
	err := row.Scan(&u.ID, &u.Email, &u.Phone, &u.PhoneVerified, &u.EmailVerified, &u.PasswordHash, &u.FullName, &u.AvatarFileID, &u.Locale, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.User{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.User{}, fmt.Errorf("query user: %w", err)
	}
	return u, nil
}

func (p *Postgres) Memberships(ctx context.Context, userID string) ([]domain.Membership, error) {
	rows, err := p.pool.Query(ctx,
		`SELECT m.facility_id, m.role, f.name, f.kind, COALESCE(f.clinic_class, ''), f.verification_status, m.created_at
		   FROM memberships m JOIN facilities f ON f.id = m.facility_id
		  WHERE m.user_id = $1 ORDER BY m.created_at, (m.role <> 'admin'), m.role`, userID)
	if err != nil {
		return nil, fmt.Errorf("query memberships: %w", err)
	}
	defer rows.Close()

	var out []domain.Membership
	for rows.Next() {
		var m domain.Membership
		if err := rows.Scan(&m.FacilityID, &m.Role, &m.FacilityName, &m.FacilityKind, &m.ClinicClass, &m.VerificationStatus, &m.JoinedAt); err != nil {
			return nil, fmt.Errorf("scan membership: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (p *Postgres) InsertRefreshToken(ctx context.Context, t domain.RefreshToken) error {
	var facility *string
	if t.FacilityID != "" {
		facility = &t.FacilityID
	}
	var role *string
	if t.FacilityID != "" && t.Role != "" {
		role = &t.Role
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO refresh_tokens (user_id, family_id, token_hash, facility_id, role, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		t.UserID, t.FamilyID, t.TokenHash, facility, role, t.ExpiresAt)
	if err != nil {
		return fmt.Errorf("insert refresh token: %w", err)
	}
	return nil
}

func (p *Postgres) RefreshTokenByHash(ctx context.Context, hash string) (domain.RefreshToken, error) {
	var t domain.RefreshToken
	err := p.pool.QueryRow(ctx, `
		SELECT id, user_id, family_id, token_hash, COALESCE(facility_id::text, ''), COALESCE(role, ''), expires_at, used_at, revoked_at
		FROM refresh_tokens WHERE token_hash = $1`, hash,
	).Scan(&t.ID, &t.UserID, &t.FamilyID, &t.TokenHash, &t.FacilityID, &t.Role, &t.ExpiresAt, &t.UsedAt, &t.RevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.RefreshToken{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.RefreshToken{}, fmt.Errorf("query refresh token: %w", err)
	}
	return t, nil
}

// MarkRefreshTokenUsed is atomic: of two concurrent refreshes with the same token, exactly one wins.
func (p *Postgres) MarkRefreshTokenUsed(ctx context.Context, id string, at time.Time) (bool, error) {
	tag, err := p.pool.Exec(ctx,
		`UPDATE refresh_tokens SET used_at = $2 WHERE id = $1 AND used_at IS NULL`, id, at)
	if err != nil {
		return false, fmt.Errorf("mark refresh token used: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (p *Postgres) RevokeFamily(ctx context.Context, familyID string, at time.Time) error {
	_, err := p.pool.Exec(ctx,
		`UPDATE refresh_tokens SET revoked_at = $2 WHERE family_id = $1 AND revoked_at IS NULL`, familyID, at)
	if err != nil {
		return fmt.Errorf("revoke token family: %w", err)
	}
	return nil
}

func (p *Postgres) RevokeUserSessions(ctx context.Context, userID, exceptFamily string, at time.Time) error {
	var except *string
	if exceptFamily != "" {
		except = &exceptFamily
	}
	_, err := p.pool.Exec(ctx, `
		UPDATE refresh_tokens SET revoked_at = $2
		WHERE user_id = $1 AND revoked_at IS NULL AND ($3::uuid IS NULL OR family_id <> $3::uuid)`,
		userID, at, except)
	if err != nil {
		return fmt.Errorf("revoke user sessions: %w", err)
	}
	return nil
}

func (p *Postgres) SetPassword(ctx context.Context, userID, hash string) error {
	tag, err := p.pool.Exec(ctx, `UPDATE users SET password_hash = $2, password_changed_at = now() WHERE id = $1`, userID, hash)
	if err != nil {
		return fmt.Errorf("set password: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (p *Postgres) MarkEmailVerified(ctx context.Context, userID string, at time.Time) error {
	_, err := p.pool.Exec(ctx, `UPDATE users SET email_verified_at = COALESCE(email_verified_at, $2) WHERE id = $1`, userID, at)
	if err != nil {
		return fmt.Errorf("mark email verified: %w", err)
	}
	return nil
}

func (p *Postgres) ChangeEmail(ctx context.Context, userID, email string, at time.Time) error {
	tag, err := p.pool.Exec(ctx, `UPDATE users SET email = $2, email_verified_at = $3 WHERE id = $1`, userID, email, at)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation && pgErr.ConstraintName == emailConstraint {
		return domain.ErrEmailTaken
	}
	if err != nil {
		return fmt.Errorf("change email: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

const otpCols = `id, COALESCE(user_id::text, ''), purpose, target, code_hash, attempts, expires_at, consumed_at, created_at`

func scanOTP(row pgx.Row) (domain.OTP, error) {
	var o domain.OTP
	err := row.Scan(&o.ID, &o.UserID, &o.Purpose, &o.Target, &o.CodeHash, &o.Attempts, &o.ExpiresAt, &o.ConsumedAt, &o.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.OTP{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.OTP{}, fmt.Errorf("query otp: %w", err)
	}
	return o, nil
}

func (p *Postgres) CreateOTP(ctx context.Context, o domain.OTP, at time.Time) (domain.OTP, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.OTP{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var user *string
	if o.UserID != "" {
		user = &o.UserID
	}
	if _, err := tx.Exec(ctx, `
		UPDATE otp_codes SET consumed_at = $4
		WHERE consumed_at IS NULL AND purpose = $1 AND (target = $2 OR ($3::uuid IS NOT NULL AND user_id = $3::uuid))`,
		o.Purpose, o.Target, user, at); err != nil {
		return domain.OTP{}, fmt.Errorf("invalidate old otp: %w", err)
	}
	created, err := scanOTP(tx.QueryRow(ctx, `
		INSERT INTO otp_codes (user_id, purpose, target, code_hash, expires_at, created_at, ip)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+otpCols,
		user, o.Purpose, o.Target, o.CodeHash, o.ExpiresAt, at, o.IP))
	if err != nil {
		return domain.OTP{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.OTP{}, fmt.Errorf("commit: %w", err)
	}
	return created, nil
}

func (p *Postgres) ActiveOTPByTarget(ctx context.Context, purpose, target string) (domain.OTP, error) {
	return scanOTP(p.pool.QueryRow(ctx,
		`SELECT `+otpCols+` FROM otp_codes WHERE purpose = $1 AND target = $2 AND consumed_at IS NULL`, purpose, target))
}

func (p *Postgres) ActiveOTPByUser(ctx context.Context, userID, purpose string) (domain.OTP, error) {
	return scanOTP(p.pool.QueryRow(ctx,
		`SELECT `+otpCols+` FROM otp_codes WHERE user_id = $1 AND purpose = $2 AND consumed_at IS NULL`, userID, purpose))
}

func (p *Postgres) AddOTPAttempt(ctx context.Context, id string) (int, error) {
	var n int
	err := p.pool.QueryRow(ctx, `UPDATE otp_codes SET attempts = attempts + 1 WHERE id = $1 RETURNING attempts`, id).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("add otp attempt: %w", err)
	}
	return n, nil
}

func (p *Postgres) ConsumeOTP(ctx context.Context, id string, at time.Time) (bool, error) {
	tag, err := p.pool.Exec(ctx, `UPDATE otp_codes SET consumed_at = $2 WHERE id = $1 AND consumed_at IS NULL`, id, at)
	if err != nil {
		return false, fmt.Errorf("consume otp: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (p *Postgres) CountOTPsSince(ctx context.Context, purpose, target string, since time.Time) (int, error) {
	var n int
	err := p.pool.QueryRow(ctx,
		`SELECT count(*) FROM otp_codes WHERE purpose = $1 AND target = $2 AND created_at >= $3`, purpose, target, since).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count otps: %w", err)
	}
	return n, nil
}

func (p *Postgres) LastOTPAt(ctx context.Context, purpose, target string) (time.Time, error) {
	var t *time.Time
	err := p.pool.QueryRow(ctx,
		`SELECT max(created_at) FROM otp_codes WHERE purpose = $1 AND target = $2`, purpose, target).Scan(&t)
	if err != nil {
		return time.Time{}, fmt.Errorf("last otp: %w", err)
	}
	if t == nil {
		return time.Time{}, nil
	}
	return *t, nil
}

func (p *Postgres) Throttle(ctx context.Context, keyHash string) (time.Time, error) {
	var t *time.Time
	err := p.pool.QueryRow(ctx, `SELECT locked_until FROM login_throttle WHERE key_hash = $1`, keyHash).Scan(&t)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && t == nil) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("query throttle: %w", err)
	}
	return *t, nil
}

// RecordLoginFailure is a single atomic upsert; the backoff mirrors domain.LockDuration.
func (p *Postgres) RecordLoginFailure(ctx context.Context, keyHash string, now time.Time) (time.Time, error) {
	var t *time.Time
	err := p.pool.QueryRow(ctx, `
		INSERT INTO login_throttle (key_hash, failures, updated_at) VALUES ($1, 1, $2)
		ON CONFLICT (key_hash) DO UPDATE SET
			failures = login_throttle.failures + 1,
			updated_at = $2,
			locked_until = CASE WHEN login_throttle.failures + 1 >= $3
				THEN $2 + LEAST(15, power(2, LEAST(login_throttle.failures + 1 - $3, 10)))::int * interval '1 minute'
				ELSE NULL END
		RETURNING locked_until`, keyHash, now, domain.LockoutAfter).Scan(&t)
	if err != nil {
		return time.Time{}, fmt.Errorf("record login failure: %w", err)
	}
	if t == nil {
		return time.Time{}, nil
	}
	return *t, nil
}

func (p *Postgres) ResetThrottle(ctx context.Context, keyHash string) error {
	if _, err := p.pool.Exec(ctx, `DELETE FROM login_throttle WHERE key_hash = $1`, keyHash); err != nil {
		return fmt.Errorf("reset throttle: %w", err)
	}
	return nil
}

func (p *Postgres) InsertAuthEvent(ctx context.Context, e domain.AuthEvent) error {
	var user *string
	if e.UserID != "" {
		user = &e.UserID
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO auth_events (user_id, email_hash, kind, ip, user_agent, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, user, e.EmailHash, e.Kind, e.IP, e.UserAgent, e.At)
	if err != nil {
		return fmt.Errorf("insert auth event: %w", err)
	}
	return nil
}

// --- phone sign-in, registration and verification (domain.PhoneStore) ---

func (p *Postgres) UserByPhone(ctx context.Context, candidates []string) (domain.User, error) {
	return p.scanUser(p.pool.QueryRow(ctx, userSelect+` WHERE phone = ANY($1) ORDER BY (phone_verified_at IS NOT NULL) DESC LIMIT 1`, candidates))
}

func (p *Postgres) CreatePhoneUser(ctx context.Context, u domain.User, at time.Time) (domain.User, error) {
	err := p.pool.QueryRow(ctx, `
		INSERT INTO users (phone, phone_verified_at, full_name, locale, consent_at, email)
		VALUES ($1, $2, $3, 'id', $2, NULLIF($4, ''))
		RETURNING id, created_at`, u.Phone, at, u.FullName, u.Email).Scan(&u.ID, &u.CreatedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
		switch pgErr.ConstraintName {
		case phoneConstraint:
			return domain.User{}, domain.ErrPhoneTaken
		case emailConstraint:
			return domain.User{}, domain.ErrEmailTaken
		}
	}
	if err != nil {
		return domain.User{}, fmt.Errorf("insert phone user: %w", err)
	}
	u.PhoneVerified, u.Locale = true, "id"
	return u, nil
}

func (p *Postgres) ReleasePhone(ctx context.Context, candidates []string) (bool, error) {
	tag, err := p.pool.Exec(ctx, `UPDATE users SET phone = NULL WHERE phone = ANY($1) AND phone_verified_at IS NULL`, candidates)
	if err != nil {
		return false, fmt.Errorf("release phone: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

func (p *Postgres) MarkPhoneVerified(ctx context.Context, userID string, at time.Time) error {
	tag, err := p.pool.Exec(ctx, `UPDATE users SET phone_verified_at = COALESCE(phone_verified_at, $2) WHERE id = $1 AND phone IS NOT NULL`, userID, at)
	if err != nil {
		return fmt.Errorf("mark phone verified: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (p *Postgres) OTPByID(ctx context.Context, id string) (domain.OTP, error) {
	return scanOTP(p.pool.QueryRow(ctx, `SELECT `+otpCols+` FROM otp_codes WHERE id::text = $1 AND consumed_at IS NULL`, id))
}

func (p *Postgres) CountOTPsByIPSince(ctx context.Context, purposes []string, ip string, since time.Time) (int, error) {
	if ip == "" {
		return 0, nil
	}
	var n int
	err := p.pool.QueryRow(ctx,
		`SELECT count(*) FROM otp_codes WHERE ip = $1 AND purpose = ANY($2) AND created_at >= $3`, ip, purposes, since).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count otps by ip: %w", err)
	}
	return n, nil
}

func (p *Postgres) SetAvatar(ctx context.Context, userID, fileID string) error {
	var f *string
	if fileID != "" {
		f = &fileID
	}
	if _, err := p.pool.Exec(ctx, `UPDATE users SET avatar_file_id = $2 WHERE id = $1`, userID, f); err != nil {
		return fmt.Errorf("set avatar: %w", err)
	}
	return nil
}

func (p *Postgres) SetLocale(ctx context.Context, userID, locale string) error {
	if _, err := p.pool.Exec(ctx, `UPDATE users SET locale = $2 WHERE id = $1`, userID, locale); err != nil {
		return fmt.Errorf("set locale: %w", err)
	}
	return nil
}
