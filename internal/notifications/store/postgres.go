// Package store persists notifications, preferences and devices in Postgres. Notification queries are always scoped
// to the caller's user and, for staff, to a facility they still belong to.
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/notifications/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const cols = `n.id, n.user_id, COALESCE(n.facility_id::text, ''), n.kind, n.data, COALESCE(n.dedupe_key, ''),
	COALESCE(n.family_member_id::text, ''), n.target_type, n.target_id, n.read_at, n.created_at`

func scan(row pgx.Row) (domain.Notification, error) {
	var n domain.Notification
	var data map[string]any
	if err := row.Scan(&n.ID, &n.UserID, &n.FacilityID, &n.Kind, &data, &n.DedupeKey, &n.FamilyMemberID, &n.TargetType, &n.TargetID, &n.ReadAt, &n.CreatedAt); err != nil {
		return domain.Notification{}, fmt.Errorf("scan notification: %w", err)
	}
	if data == nil {
		data = map[string]any{}
	}
	n.Data = data
	n.CreatedAt = n.CreatedAt.UTC()
	return n, nil
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Upsert implements domain.Store.
func (p *Postgres) Upsert(ctx context.Context, n domain.Notification) (domain.Notification, error) {
	data, err := json.Marshal(n.Data)
	if err != nil || n.Data == nil {
		data = []byte("{}")
	}
	row := p.pool.QueryRow(ctx, `
		WITH n AS (
			INSERT INTO notifications AS n (user_id, facility_id, kind, data, dedupe_key, family_member_id, target_type, target_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (user_id, dedupe_key) WHERE dedupe_key IS NOT NULL DO UPDATE
			   SET data = EXCLUDED.data, facility_id = EXCLUDED.facility_id, kind = EXCLUDED.kind,
			       family_member_id = EXCLUDED.family_member_id, target_type = EXCLUDED.target_type, target_id = EXCLUDED.target_id,
			       read_at = NULL, created_at = now()
			RETURNING *
		) SELECT `+cols+` FROM n`,
		n.UserID, nilIfEmpty(n.FacilityID), n.Kind, data, nilIfEmpty(n.DedupeKey), nilIfEmpty(n.FamilyMemberID), n.TargetType, n.TargetID)
	return scan(row)
}

// visible restricts a query on notifications n to the scope. Arguments: $1 user, $2 facility (” = personal), $3 since.
// A staff user only sees a facility's notifications while still a member of it.
const visible = `n.user_id = $1 AND n.created_at >= $3 AND (
	($2 = '' AND n.facility_id IS NULL) OR
	($2 <> '' AND n.facility_id = NULLIF($2, '')::uuid AND EXISTS (
		SELECT 1 FROM memberships m WHERE m.user_id = n.user_id AND m.facility_id = n.facility_id)))`

// List implements domain.Store.
func (p *Postgres) List(ctx context.Context, sc domain.Scope, f domain.ListFilter, after *domain.Cursor, limit int) ([]domain.Notification, error) {
	sql := `SELECT ` + cols + ` FROM notifications n WHERE ` + visible
	args := []any{sc.UserID, sc.FacilityID, f.Since}
	if f.UnreadOnly {
		sql += ` AND n.read_at IS NULL`
	}
	if f.Kind != "" {
		args = append(args, f.Kind)
		sql += fmt.Sprintf(` AND n.kind = $%d`, len(args))
	}
	if after != nil {
		args = append(args, after.At, after.ID)
		sql += fmt.Sprintf(` AND (n.created_at, n.id) < ($%d, $%d::uuid)`, len(args)-1, len(args))
	}
	sql += fmt.Sprintf(` ORDER BY n.created_at DESC, n.id DESC LIMIT %d`, limit)
	rows, err := p.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("list notifications: %w", err)
	}
	defer rows.Close()
	out := []domain.Notification{}
	for rows.Next() {
		n, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// UnreadCount implements domain.Store.
func (p *Postgres) UnreadCount(ctx context.Context, sc domain.Scope, since time.Time) (int, error) {
	var c int
	err := p.pool.QueryRow(ctx, `SELECT count(*) FROM notifications n WHERE n.read_at IS NULL AND `+visible, sc.UserID, sc.FacilityID, since).Scan(&c)
	if err != nil {
		return 0, fmt.Errorf("count unread notifications: %w", err)
	}
	return c, nil
}

// MarkRead implements domain.Store. COALESCE keeps the first read time, so repeating a call changes nothing.
func (p *Postgres) MarkRead(ctx context.Context, sc domain.Scope, ids []string, all bool, since time.Time) (int, error) {
	sql := `UPDATE notifications n SET read_at = now() WHERE n.read_at IS NULL AND ` + visible
	args := []any{sc.UserID, sc.FacilityID, since}
	if !all {
		args = append(args, ids)
		sql += ` AND n.id = ANY($4::uuid[])`
	}
	tag, err := p.pool.Exec(ctx, sql, args...)
	if err != nil {
		return 0, fmt.Errorf("mark notifications read: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// Purge implements domain.Store.
func (p *Postgres) Purge(ctx context.Context, before time.Time) (int, error) {
	tag, err := p.pool.Exec(ctx, `DELETE FROM notifications WHERE created_at < $1`, before)
	if err != nil {
		return 0, fmt.Errorf("purge notifications: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// --- preferences ---

type staffJSON struct {
	AppointmentRequests bool `json:"appointment_requests"`
	AbnormalLabs        bool `json:"abnormal_labs"`
	Messages            bool `json:"messages"`
	DailySummary        bool `json:"daily_summary"`
}

type patientJSON struct {
	Push       bool                    `json:"push"`
	SMS        bool                    `json:"sms"`
	Email      bool                    `json:"email"`
	Categories map[string]categoryJSON `json:"categories"`
	QuietOn    bool                    `json:"quiet_enabled"`
	QuietFrom  string                  `json:"quiet_from"`
	QuietTo    string                  `json:"quiet_to"`
}

type categoryJSON struct {
	Push        bool `json:"push"`
	LeadMinutes int  `json:"lead_minutes"`
}

func (p *Postgres) loadPrefs(ctx context.Context, userID, column string, dst any) (bool, error) {
	var raw []byte
	err := p.pool.QueryRow(ctx, `SELECT `+column+` FROM notification_preferences WHERE user_id = $1`, userID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && raw == nil) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load notification preferences: %w", err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return false, fmt.Errorf("decode notification preferences: %w", err)
	}
	return true, nil
}

func (p *Postgres) savePrefs(ctx context.Context, userID, column string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = p.pool.Exec(ctx, `INSERT INTO notification_preferences (user_id, `+column+`) VALUES ($1, $2)
		ON CONFLICT (user_id) DO UPDATE SET `+column+` = EXCLUDED.`+column+`, updated_at = now()`, userID, raw)
	if err != nil {
		return fmt.Errorf("save notification preferences: %w", err)
	}
	return nil
}

// StaffPrefs implements domain.Store.
func (p *Postgres) StaffPrefs(ctx context.Context, userID string) (domain.StaffPrefs, bool, error) {
	var j staffJSON
	ok, err := p.loadPrefs(ctx, userID, "staff", &j)
	if err != nil || !ok {
		return domain.StaffPrefs{}, false, err
	}
	return domain.StaffPrefs(j), true, nil
}

// SaveStaffPrefs implements domain.Store.
func (p *Postgres) SaveStaffPrefs(ctx context.Context, userID string, s domain.StaffPrefs) error {
	return p.savePrefs(ctx, userID, "staff", staffJSON(s))
}

// PatientPrefs implements domain.Store.
func (p *Postgres) PatientPrefs(ctx context.Context, userID string) (domain.PatientPrefs, bool, error) {
	var j patientJSON
	ok, err := p.loadPrefs(ctx, userID, "patient", &j)
	if err != nil || !ok {
		return domain.PatientPrefs{}, false, err
	}
	out := domain.PatientPrefs{Push: j.Push, SMS: j.SMS, Email: j.Email, QuietEnabled: j.QuietOn, QuietFrom: j.QuietFrom, QuietTo: j.QuietTo,
		Categories: map[string]domain.CategoryPref{}}
	for k, v := range j.Categories {
		out.Categories[k] = domain.CategoryPref(v)
	}
	return out, true, nil
}

// SavePatientPrefs implements domain.Store.
func (p *Postgres) SavePatientPrefs(ctx context.Context, userID string, s domain.PatientPrefs) error {
	j := patientJSON{Push: s.Push, SMS: s.SMS, Email: s.Email, QuietOn: s.QuietEnabled, QuietFrom: s.QuietFrom, QuietTo: s.QuietTo,
		Categories: map[string]categoryJSON{}}
	for k, v := range s.Categories {
		j.Categories[k] = categoryJSON(v)
	}
	return p.savePrefs(ctx, userID, "patient", j)
}

// --- devices ---

func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

// UpsertDevice implements domain.Store. A token is unique across users: registering it for this user removes it from
// any other user or device first, so a shared phone never notifies the previous account.
func (p *Postgres) UpsertDevice(ctx context.Context, d domain.Device) (domain.Device, bool, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.Device{}, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	hash := hashToken(d.Token)
	if _, err := tx.Exec(ctx, `DELETE FROM devices WHERE token_hash = $1 AND NOT (user_id = $2 AND device_id IS NOT DISTINCT FROM $3)`,
		hash, d.UserID, nilIfEmpty(d.DeviceID)); err != nil {
		return domain.Device{}, false, fmt.Errorf("move device token: %w", err)
	}
	conflict := `ON CONFLICT (token_hash) DO UPDATE SET`
	if d.DeviceID != "" {
		conflict = `ON CONFLICT (user_id, device_id) WHERE device_id IS NOT NULL DO UPDATE SET fcm_token = EXCLUDED.fcm_token, token_hash = EXCLUDED.token_hash,`
	}
	var out domain.Device
	var devID *string
	var inserted bool
	err = tx.QueryRow(ctx, `
		INSERT INTO devices (user_id, device_id, platform, fcm_token, token_hash, device_name, app_version, locale, timezone)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) `+conflict+`
		       platform = EXCLUDED.platform, device_name = EXCLUDED.device_name, app_version = EXCLUDED.app_version,
		       locale = EXCLUDED.locale, timezone = EXCLUDED.timezone, last_seen_at = now()
		RETURNING id, device_id, created_at, last_seen_at, (xmax = 0)`,
		d.UserID, nilIfEmpty(d.DeviceID), d.Platform, d.Token, hash, d.DeviceName, d.AppVersion, d.Locale, d.Timezone).
		Scan(&out.ID, &devID, &out.CreatedAt, &out.UpdatedAt, &inserted)
	if err != nil {
		return domain.Device{}, false, fmt.Errorf("upsert device: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Device{}, false, fmt.Errorf("commit: %w", err)
	}
	out.UserID, out.Platform, out.Token, out.DeviceName = d.UserID, d.Platform, d.Token, d.DeviceName
	out.AppVersion, out.Locale, out.Timezone = d.AppVersion, d.Locale, d.Timezone
	if devID != nil {
		out.DeviceID = *devID
	}
	out.CreatedAt, out.UpdatedAt = out.CreatedAt.UTC(), out.UpdatedAt.UTC()
	return out, inserted, nil
}

// DeleteDevice implements domain.Store.
func (p *Postgres) DeleteDevice(ctx context.Context, userID, idOrDeviceID string) error {
	if _, err := p.pool.Exec(ctx, `DELETE FROM devices WHERE user_id = $1 AND (id::text = $2 OR device_id = $2)`, userID, idOrDeviceID); err != nil {
		return fmt.Errorf("delete device: %w", err)
	}
	return nil
}

// Devices implements domain.Store.
func (p *Postgres) Devices(ctx context.Context, userID string) ([]domain.Device, error) {
	rows, err := p.pool.Query(ctx, `SELECT id, COALESCE(device_id, ''), platform, fcm_token, device_name, app_version, locale, timezone, created_at, last_seen_at
		FROM devices WHERE user_id = $1 ORDER BY created_at`, userID)
	if err != nil {
		return nil, fmt.Errorf("list devices: %w", err)
	}
	defer rows.Close()
	var out []domain.Device
	for rows.Next() {
		d := domain.Device{UserID: userID}
		if err := rows.Scan(&d.ID, &d.DeviceID, &d.Platform, &d.Token, &d.DeviceName, &d.AppVersion, &d.Locale, &d.Timezone, &d.CreatedAt, &d.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan device: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RemoveToken implements domain.Store.
func (p *Postgres) RemoveToken(ctx context.Context, token string) error {
	if _, err := p.pool.Exec(ctx, `DELETE FROM devices WHERE token_hash = $1`, hashToken(token)); err != nil {
		return fmt.Errorf("remove device token: %w", err)
	}
	return nil
}

// RecipientEmail implements domain.Store.
func (p *Postgres) RecipientEmail(ctx context.Context, userID string) (string, error) {
	var email string
	err := p.pool.QueryRow(ctx, `SELECT COALESCE(email, '') FROM users WHERE id = $1`, userID).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("recipient email: %w", err)
	}
	return email, nil
}
