package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

// liveToken is the SQL condition (on alias t) for the refresh token a session holds between refreshes: not yet used and
// not revoked. Callers add the expiry check. A session is active while it has one.
const liveToken = `t.used_at IS NULL AND t.revoked_at IS NULL` //nolint:gosec // false positive: an SQL predicate, not a credential

// CreateSession implements domain.SecurityStore.
func (p *Postgres) CreateSession(ctx context.Context, s domain.Session) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO sessions (id, user_id, device_name, platform, ip, user_agent, created_at, last_active_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7)
		ON CONFLICT (id) DO NOTHING`,
		s.ID, s.UserID, s.DeviceName, s.Platform, s.IP, s.UserAgent, s.CreatedAt)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	return nil
}

// TouchSession implements domain.SecurityStore.
func (p *Postgres) TouchSession(ctx context.Context, id string, at time.Time) error {
	_, err := p.pool.Exec(ctx, `UPDATE sessions SET last_active_at = $2::timestamptz WHERE id = $1 AND last_active_at < $2::timestamptz - interval '1 minute'`, id, at)
	if err != nil {
		return fmt.Errorf("touch session: %w", err)
	}
	return nil
}

// ActiveSessions implements domain.SecurityStore.
func (p *Postgres) ActiveSessions(ctx context.Context, userID string, now time.Time) ([]domain.Session, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT s.id, s.device_name, s.platform, s.ip, COALESCE(f.facility_id::text, ''), s.created_at, s.last_active_at
		  FROM sessions s
		  LEFT JOIN LATERAL (SELECT facility_id FROM refresh_tokens t WHERE t.family_id = s.id ORDER BY t.created_at DESC LIMIT 1) f ON true
		 WHERE s.user_id = $1
		   AND EXISTS (SELECT 1 FROM refresh_tokens t WHERE t.family_id = s.id AND `+liveToken+` AND t.expires_at > $2)
		 ORDER BY s.last_active_at DESC, s.id`, userID, now)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()
	var out []domain.Session
	for rows.Next() {
		s := domain.Session{UserID: userID}
		if err := rows.Scan(&s.ID, &s.DeviceName, &s.Platform, &s.IP, &s.FacilityID, &s.CreatedAt, &s.LastActiveAt); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		s.CreatedAt, s.LastActiveAt = s.CreatedAt.UTC(), s.LastActiveAt.UTC()
		out = append(out, s)
	}
	return out, rows.Err()
}

// RevokeSession implements domain.SecurityStore.
func (p *Postgres) RevokeSession(ctx context.Context, userID, id string, at time.Time) (bool, error) {
	tag, err := p.pool.Exec(ctx, `
		UPDATE refresh_tokens r SET revoked_at = $3
		 WHERE r.family_id = $2::uuid AND r.user_id = $1 AND r.revoked_at IS NULL
		   AND EXISTS (SELECT 1 FROM refresh_tokens t WHERE t.family_id = r.family_id AND `+liveToken+` AND t.expires_at > $3)`,
		userID, id, at)
	if err != nil {
		return false, fmt.Errorf("revoke session: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// RevokeOtherSessions implements domain.SecurityStore.
func (p *Postgres) RevokeOtherSessions(ctx context.Context, userID, keep string, at time.Time) (int, error) {
	var n int
	err := p.pool.QueryRow(ctx, `
		WITH revoked AS (
			UPDATE refresh_tokens r SET revoked_at = $3
			 WHERE r.user_id = $1 AND r.family_id <> $2::uuid AND r.revoked_at IS NULL
			   AND EXISTS (SELECT 1 FROM refresh_tokens t WHERE t.family_id = r.family_id AND `+liveToken+` AND t.expires_at > $3)
			RETURNING r.family_id
		) SELECT count(DISTINCT family_id) FROM revoked`, userID, keep, at).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("revoke other sessions: %w", err)
	}
	return n, nil
}

// AuthEvents implements domain.SecurityStore.
func (p *Postgres) AuthEvents(ctx context.Context, userID string, kinds []string, after *domain.EventCursor, limit int) ([]domain.ActivityEvent, error) {
	sql := `SELECT id, kind, user_agent, created_at FROM auth_events WHERE user_id = $1 AND kind = ANY($2)`
	args := []any{userID, kinds}
	if after != nil {
		sql += ` AND (created_at, id) < ($3, $4::uuid)`
		args = append(args, after.At, after.ID)
	}
	sql += fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT %d`, limit)
	rows, err := p.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("list auth events: %w", err)
	}
	defer rows.Close()
	out := []domain.ActivityEvent{}
	for rows.Next() {
		var e domain.ActivityEvent
		if err := rows.Scan(&e.ID, &e.Kind, &e.UserAgent, &e.At); err != nil {
			return nil, fmt.Errorf("scan auth event: %w", err)
		}
		e.At = e.At.UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// LatestFailedSignIn implements domain.SecurityStore.
func (p *Postgres) LatestFailedSignIn(ctx context.Context, userID string, since time.Time) (*domain.ActivityEvent, error) {
	var e domain.ActivityEvent
	err := p.pool.QueryRow(ctx, `SELECT id, kind, user_agent, created_at FROM auth_events
		WHERE user_id = $1 AND kind = 'sign_in_failed' AND created_at >= $2 ORDER BY created_at DESC, id DESC LIMIT 1`, userID, since).
		Scan(&e.ID, &e.Kind, &e.UserAgent, &e.At)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("latest failed sign-in: %w", err)
	}
	e.At = e.At.UTC()
	return &e, nil
}

// PurgeSecurity implements domain.SecurityStore.
func (p *Postgres) PurgeSecurity(ctx context.Context, before, now time.Time) (int, error) {
	total := 0
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM auth_events WHERE created_at < $1`, []any{before}},
		{`DELETE FROM sessions s WHERE s.last_active_at < $1 AND NOT EXISTS (
			SELECT 1 FROM refresh_tokens t WHERE t.family_id = s.id AND ` + liveToken + ` AND t.expires_at > $2)`, []any{before, now}},
		{`DELETE FROM signing_tokens WHERE expires_at < $1`, []any{now.Add(-time.Hour)}},
	} {
		tag, err := p.pool.Exec(ctx, q.sql, q.args...)
		if err != nil {
			return total, fmt.Errorf("purge security data: %w", err)
		}
		total += int(tag.RowsAffected())
	}
	return total, nil
}

// Security implements domain.SecurityStore. Defaults apply when the user never saved anything.
func (p *Postgres) Security(ctx context.Context, userID string) (domain.SecurityState, error) {
	st := domain.SecurityState{SecurityPrefs: domain.DefaultSecurityPrefs()}
	err := p.pool.QueryRow(ctx, `SELECT password_changed_at FROM users WHERE id = $1`, userID).Scan(&st.PasswordChangedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.SecurityState{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.SecurityState{}, fmt.Errorf("load user: %w", err)
	}
	var hash *string
	err = p.pool.QueryRow(ctx, `SELECT auto_lock_minutes, pin_on_lab_review, failed_signin_alert, sms_backup, two_step_enabled, signing_pin_hash
		FROM user_security WHERE user_id = $1`, userID).
		Scan(&st.AutoLockMinutes, &st.PinOnLabReview, &st.FailedSigninAlert, &st.SMSBackup, &st.TwoStepEnabled, &hash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return domain.SecurityState{}, fmt.Errorf("load security settings: %w", err)
	}
	st.SigningPinSet = hash != nil && *hash != ""
	if st.PasswordChangedAt != nil {
		t := st.PasswordChangedAt.UTC()
		st.PasswordChangedAt = &t
	}
	return st, nil
}

// SaveSecurityPrefs implements domain.SecurityStore.
func (p *Postgres) SaveSecurityPrefs(ctx context.Context, userID string, s domain.SecurityPrefs) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO user_security (user_id, auto_lock_minutes, pin_on_lab_review, failed_signin_alert, sms_backup)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (user_id) DO UPDATE SET auto_lock_minutes = EXCLUDED.auto_lock_minutes, pin_on_lab_review = EXCLUDED.pin_on_lab_review,
			failed_signin_alert = EXCLUDED.failed_signin_alert, sms_backup = EXCLUDED.sms_backup, updated_at = now()`,
		userID, s.AutoLockMinutes, s.PinOnLabReview, s.FailedSigninAlert, s.SMSBackup)
	if err != nil {
		return fmt.Errorf("save security settings: %w", err)
	}
	return nil
}

// PinState implements domain.SecurityStore.
func (p *Postgres) PinState(ctx context.Context, userID string) (domain.PinState, error) {
	var hash *string
	var locked *time.Time
	err := p.pool.QueryRow(ctx, `SELECT signing_pin_hash, pin_locked_until FROM user_security WHERE user_id = $1`, userID).Scan(&hash, &locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.PinState{}, nil
	}
	if err != nil {
		return domain.PinState{}, fmt.Errorf("load signing pin: %w", err)
	}
	st := domain.PinState{}
	if hash != nil {
		st.Hash = *hash
	}
	if locked != nil {
		st.LockedUntil = locked.UTC()
	}
	return st, nil
}

// SetSigningPin implements domain.SecurityStore.
func (p *Postgres) SetSigningPin(ctx context.Context, userID, hash string, at time.Time) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO user_security (user_id, signing_pin_hash, signing_pin_changed_at) VALUES ($1, $2, $3)
		ON CONFLICT (user_id) DO UPDATE SET signing_pin_hash = EXCLUDED.signing_pin_hash, signing_pin_changed_at = EXCLUDED.signing_pin_changed_at,
			pin_failures = 0, pin_window_started = NULL, pin_locked_until = NULL, updated_at = now()`, userID, hash, at); err != nil {
		return fmt.Errorf("set signing pin: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM signing_tokens WHERE user_id = $1`, userID); err != nil {
		return fmt.Errorf("invalidate signing tokens: %w", err)
	}
	return tx.Commit(ctx)
}

// BeginPinAttempt implements domain.SecurityStore. The row is locked while counting so concurrent attempts
// are serialised and cannot slip past the limit.
func (p *Postgres) BeginPinAttempt(ctx context.Context, userID string, now time.Time) (time.Time, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO user_security (user_id) VALUES ($1) ON CONFLICT DO NOTHING`, userID); err != nil {
		return time.Time{}, fmt.Errorf("ensure security row: %w", err)
	}
	var failures int
	var window, locked *time.Time
	if err := tx.QueryRow(ctx, `SELECT pin_failures, pin_window_started, pin_locked_until FROM user_security WHERE user_id = $1 FOR UPDATE`, userID).
		Scan(&failures, &window, &locked); err != nil {
		return time.Time{}, fmt.Errorf("lock security row: %w", err)
	}
	if locked != nil && locked.After(now) {
		return locked.UTC(), nil
	}
	if window == nil || now.Sub(*window) > domain.PinFailureWindow {
		failures, window = 0, &now
	}
	var lockedUntil time.Time
	if failures >= domain.PinMaxFailures {
		lockedUntil = now.Add(domain.PinLockDuration)
		failures, window = 0, nil // the lock starts a fresh count when it ends
	} else {
		failures++
	}
	var lockArg *time.Time
	if !lockedUntil.IsZero() {
		lockArg = &lockedUntil
	}
	if _, err := tx.Exec(ctx, `UPDATE user_security SET pin_failures = $2, pin_window_started = $3, pin_locked_until = COALESCE($4, pin_locked_until) WHERE user_id = $1`,
		userID, failures, window, lockArg); err != nil {
		return time.Time{}, fmt.Errorf("record pin attempt: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, fmt.Errorf("commit: %w", err)
	}
	return lockedUntil, nil
}

// ResetPinFailures implements domain.SecurityStore.
func (p *Postgres) ResetPinFailures(ctx context.Context, userID string) error {
	_, err := p.pool.Exec(ctx, `UPDATE user_security SET pin_failures = 0, pin_window_started = NULL WHERE user_id = $1 AND pin_failures <> 0`, userID)
	if err != nil {
		return fmt.Errorf("reset pin failures: %w", err)
	}
	return nil
}

// CreateSigningToken implements domain.SecurityStore.
func (p *Postgres) CreateSigningToken(ctx context.Context, userID, tokenHash string, expires time.Time) error {
	_, err := p.pool.Exec(ctx, `INSERT INTO signing_tokens (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`, tokenHash, userID, expires)
	if err != nil {
		return fmt.Errorf("create signing token: %w", err)
	}
	return nil
}

// ConsumeSigningToken implements domain.SecurityStore.
func (p *Postgres) ConsumeSigningToken(ctx context.Context, userID, tokenHash string, now time.Time) (bool, error) {
	tag, err := p.pool.Exec(ctx, `UPDATE signing_tokens SET used_at = $3 WHERE token_hash = $1 AND user_id = $2 AND used_at IS NULL AND expires_at > $3`,
		tokenHash, userID, now)
	if err != nil {
		return false, fmt.Errorf("consume signing token: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
