package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

// SaveTOTPSetup implements domain.TwoFactorStore.
func (p *Postgres) SaveTOTPSetup(ctx context.Context, userID string, secret []byte, at time.Time) error {
	tag, err := p.pool.Exec(ctx, `
		INSERT INTO user_totp (user_id, secret_encrypted, pending, created_at) VALUES ($1, $2, true, $3)
		ON CONFLICT (user_id) DO UPDATE SET secret_encrypted = EXCLUDED.secret_encrypted, created_at = EXCLUDED.created_at
		 WHERE user_totp.pending`, userID, secret, at)
	if err != nil {
		return fmt.Errorf("save totp setup: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrTwoStepAlreadyEnabled
	}
	return nil
}

// TOTP implements domain.TwoFactorStore.
func (p *Postgres) TOTP(ctx context.Context, userID string) (domain.TOTPRecord, error) {
	var r domain.TOTPRecord
	err := p.pool.QueryRow(ctx, `SELECT secret_encrypted, pending, created_at, enabled_at, last_used_step FROM user_totp WHERE user_id = $1`, userID).
		Scan(&r.Secret, &r.Pending, &r.CreatedAt, &r.EnabledAt, &r.LastUsedStep)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.TOTPRecord{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.TOTPRecord{}, fmt.Errorf("totp: %w", err)
	}
	return r, nil
}

func (p *Postgres) insertBackupCodes(ctx context.Context, tx pgx.Tx, userID string, hashes []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM user_backup_codes WHERE user_id = $1`, userID); err != nil {
		return err
	}
	for _, h := range hashes {
		if _, err := tx.Exec(ctx, `INSERT INTO user_backup_codes (user_id, code_hash) VALUES ($1, $2)`, userID, h); err != nil {
			return err
		}
	}
	return nil
}

// EnableTOTP implements domain.TwoFactorStore.
func (p *Postgres) EnableTOTP(ctx context.Context, userID string, step int64, hashes []string, at time.Time) (bool, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("enable totp: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE user_totp SET pending = false, enabled_at = $2, last_used_step = $3 WHERE user_id = $1 AND pending`, userID, at, step)
	if err != nil {
		return false, fmt.Errorf("enable totp: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if err := p.insertBackupCodes(ctx, tx, userID, hashes); err != nil {
		return false, fmt.Errorf("enable totp: backup codes: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO user_security (user_id, two_step_enabled) VALUES ($1, true)
		ON CONFLICT (user_id) DO UPDATE SET two_step_enabled = true`, userID); err != nil {
		return false, fmt.Errorf("enable totp: flag: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("enable totp: %w", err)
	}
	return true, nil
}

// DisableTOTP implements domain.TwoFactorStore.
func (p *Postgres) DisableTOTP(ctx context.Context, userID string) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("disable totp: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range []string{
		`DELETE FROM user_totp WHERE user_id = $1`,
		`DELETE FROM user_backup_codes WHERE user_id = $1`,
		`DELETE FROM trusted_devices WHERE user_id = $1`,
		`DELETE FROM login_challenges WHERE user_id = $1`,
		`UPDATE user_security SET two_step_enabled = false, sms_backup = false WHERE user_id = $1`,
	} {
		if _, err := tx.Exec(ctx, q, userID); err != nil {
			return fmt.Errorf("disable totp: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("disable totp: %w", err)
	}
	return nil
}

// UseTOTPStep implements domain.TwoFactorStore.
func (p *Postgres) UseTOTPStep(ctx context.Context, userID string, step int64) (bool, error) {
	tag, err := p.pool.Exec(ctx, `UPDATE user_totp SET last_used_step = $2 WHERE user_id = $1 AND NOT pending AND last_used_step < $2`, userID, step)
	if err != nil {
		return false, fmt.Errorf("use totp step: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ReplaceBackupCodes implements domain.TwoFactorStore.
func (p *Postgres) ReplaceBackupCodes(ctx context.Context, userID string, hashes []string) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("replace backup codes: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := p.insertBackupCodes(ctx, tx, userID, hashes); err != nil {
		return fmt.Errorf("replace backup codes: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("replace backup codes: %w", err)
	}
	return nil
}

// BackupCodesRemaining implements domain.TwoFactorStore.
func (p *Postgres) BackupCodesRemaining(ctx context.Context, userID string) (int, error) {
	var n int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM user_backup_codes WHERE user_id = $1 AND used_at IS NULL`, userID).Scan(&n); err != nil {
		return 0, fmt.Errorf("backup codes remaining: %w", err)
	}
	return n, nil
}

// ConsumeBackupCode implements domain.TwoFactorStore.
func (p *Postgres) ConsumeBackupCode(ctx context.Context, userID, hash string) (bool, error) {
	tag, err := p.pool.Exec(ctx, `UPDATE user_backup_codes SET used_at = now() WHERE user_id = $1 AND code_hash = $2 AND used_at IS NULL`, userID, hash)
	if err != nil {
		return false, fmt.Errorf("consume backup code: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// CreateChallenge implements domain.TwoFactorStore.
func (p *Postgres) CreateChallenge(ctx context.Context, userID, tokenHash string, expires time.Time) error {
	if _, err := p.pool.Exec(ctx, `INSERT INTO login_challenges (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`, tokenHash, userID, expires); err != nil {
		return fmt.Errorf("create challenge: %w", err)
	}
	return nil
}

// ChallengeByHash implements domain.TwoFactorStore.
func (p *Postgres) ChallengeByHash(ctx context.Context, tokenHash string, now time.Time) (domain.Challenge, error) {
	var c domain.Challenge
	err := p.pool.QueryRow(ctx, `SELECT user_id, attempts FROM login_challenges WHERE token_hash = $1 AND used_at IS NULL AND expires_at > $2`, tokenHash, now).
		Scan(&c.UserID, &c.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Challenge{}, domain.ErrChallengeExpired
	}
	if err != nil {
		return domain.Challenge{}, fmt.Errorf("challenge: %w", err)
	}
	return c, nil
}

// AddChallengeAttempt implements domain.TwoFactorStore.
func (p *Postgres) AddChallengeAttempt(ctx context.Context, tokenHash string) (int, error) {
	var n int
	err := p.pool.QueryRow(ctx, `UPDATE login_challenges SET attempts = attempts + 1 WHERE token_hash = $1 RETURNING attempts`, tokenHash).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("challenge attempt: %w", err)
	}
	return n, nil
}

// ConsumeChallenge implements domain.TwoFactorStore.
func (p *Postgres) ConsumeChallenge(ctx context.Context, tokenHash string, now time.Time) (bool, error) {
	tag, err := p.pool.Exec(ctx, `UPDATE login_challenges SET used_at = $2 WHERE token_hash = $1 AND used_at IS NULL AND expires_at > $2`, tokenHash, now)
	if err != nil {
		return false, fmt.Errorf("consume challenge: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// CreateTrustedDevice implements domain.TwoFactorStore.
func (p *Postgres) CreateTrustedDevice(ctx context.Context, userID, tokenHash string, expires time.Time) error {
	if _, err := p.pool.Exec(ctx, `INSERT INTO trusted_devices (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`, tokenHash, userID, expires); err != nil {
		return fmt.Errorf("create trusted device: %w", err)
	}
	return nil
}

// IsTrustedDevice implements domain.TwoFactorStore.
func (p *Postgres) IsTrustedDevice(ctx context.Context, userID, tokenHash string, now time.Time) (bool, error) {
	var ok bool
	err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM trusted_devices WHERE token_hash = $1 AND user_id = $2 AND expires_at > $3)`, tokenHash, userID, now).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("trusted device: %w", err)
	}
	return ok, nil
}

// PurgeTwoFactor implements domain.TwoFactorStore.
func (p *Postgres) PurgeTwoFactor(ctx context.Context, now time.Time) (int, error) {
	total := 0
	for _, q := range []string{
		`DELETE FROM login_challenges WHERE expires_at < $1::timestamptz - interval '1 day'`,
		`DELETE FROM trusted_devices WHERE expires_at < $1`,
	} {
		tag, err := p.pool.Exec(ctx, q, now)
		if err != nil {
			return total, fmt.Errorf("purge two-factor: %w", err)
		}
		total += int(tag.RowsAffected())
	}
	return total, nil
}
