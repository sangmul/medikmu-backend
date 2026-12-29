package store

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
)

// Transition applies one status change in a single transaction: the guarded UPDATE, the status event and, for a call,
// the facility call sequence. The guard (status = ANY(from)) is what makes two simultaneous changes safe: the second
// finds the status already changed and reports an invalid transition.
//
// Everything that needs the pool (telling why the update matched nothing, reloading the row) happens after the
// transaction has ended: a transaction holds one connection, and asking the pool for a second one meanwhile deadlocks
// a small pool under concurrency.
func (s *Postgres) Transition(ctx context.Context, facilityID, id string, t domain.Transition) (domain.Appointment, error) {
	if !uuidRe.MatchString(id) {
		return domain.Appointment{}, domain.ErrNotFound
	}
	if t.PatientID != "" && !uuidRe.MatchString(t.PatientID) {
		return domain.Appointment{}, domain.ErrPatientNotFound
	}
	applied, err := s.applyTransition(ctx, facilityID, id, t)
	if err != nil {
		return domain.Appointment{}, err
	}
	if !applied {
		cur, gerr := s.Get(ctx, facilityID, id)
		switch {
		case gerr != nil:
			return domain.Appointment{}, gerr
		case !slices.Contains(t.From, cur.Status):
			return domain.Appointment{}, &domain.InvalidTransitionError{From: cur.Status, To: t.To}
		case cur.Patient == nil && t.PatientID == "" && !t.Unlinked:
			return domain.Appointment{}, domain.ErrPatientRequired
		default:
			return domain.Appointment{}, domain.ErrPatientNotFound
		}
	}
	return s.Get(ctx, facilityID, id)
}

// applyTransition runs the transaction and reports whether the guarded update matched a row. It only uses tx, never
// the pool.
func (s *Postgres) applyTransition(ctx context.Context, facilityID, id string, t domain.Transition) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var got string
	err = tx.QueryRow(ctx, `
		UPDATE appointments SET
			status        = $4,
			patient_id    = COALESCE(patient_id, $5::uuid),
			checked_in_at = CASE WHEN $4 = 'waiting' AND status = 'booked' THEN $6::timestamptz
			                     WHEN $4 = 'booked' THEN NULL ELSE checked_in_at END,
			in_room_at    = CASE WHEN $4 = 'in_room' AND in_room_at IS NULL THEN $6::timestamptz ELSE in_room_at END,
			called_at     = CASE WHEN $7::boolean THEN $6::timestamptz ELSE called_at END,
			call_count    = call_count + CASE WHEN $7::boolean THEN 1 ELSE 0 END,
			completed_at  = CASE WHEN $4 = 'done' THEN $6::timestamptz ELSE completed_at END,
			cancelled_at  = CASE WHEN $4 = 'cancelled' THEN $6::timestamptz ELSE cancelled_at END,
			cancel_reason = CASE WHEN $4 = 'cancelled' THEN $8::text ELSE cancel_reason END,
			updated_at    = now()
		WHERE facility_id = $1 AND id = $2 AND status = ANY($3::text[])
		  AND ($5::uuid IS NULL OR patient_id IS NOT NULL OR EXISTS (
		        SELECT 1 FROM patients WHERE id = $5::uuid AND facility_id = $1 AND archived_at IS NULL))
		  AND ($4 <> 'waiting' OR status <> 'booked' OR patient_id IS NOT NULL OR $5::uuid IS NOT NULL OR $9::boolean)
		RETURNING id::text`,
		facilityID, id, t.From, t.To, nullable(t.PatientID), t.At, t.Call, nullable(t.Reason), t.Unlinked).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("transition appointment: %w", err)
	}
	if t.Call {
		// The settings row doubles as the facility's call counter; the upsert creates it with the default templates.
		// Concurrent calls of one facility queue up on this row, always after their own appointment row (the same
		// lock order everywhere), so they cannot deadlock.
		var seq int64
		err := tx.QueryRow(ctx, `
			INSERT INTO facility_call_settings (facility_id, call_seq) VALUES ($1, 1)
			ON CONFLICT (facility_id) DO UPDATE SET call_seq = facility_call_settings.call_seq + 1
			RETURNING call_seq`, facilityID).Scan(&seq)
		if err != nil {
			return false, fmt.Errorf("next call sequence: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE appointments SET call_seq = $3 WHERE facility_id = $1 AND id = $2`, facilityID, id, seq); err != nil {
			return false, fmt.Errorf("store call sequence: %w", err)
		}
	}
	note := t.Reason
	if t.Call && note == "" {
		note = "call"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO appointment_events (facility_id, appointment_id, status, at, actor_id, note)
		VALUES ($1, $2, $3, $4, $5, $6)`, facilityID, id, t.To, t.At, nullable(t.ActorID), note); err != nil {
		return false, fmt.Errorf("insert appointment event: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

func (s *Postgres) CallSettings(ctx context.Context, facilityID string) (domain.CallSettings, error) {
	var c domain.CallSettings
	err := s.pool.QueryRow(ctx, `
		SELECT speech_template, screen_template, room, repeat::int FROM facility_call_settings WHERE facility_id = $1`,
		facilityID).Scan(&c.SpeechTemplate, &c.ScreenTemplate, &c.Room, &c.Repeat)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.DefaultCallSettings(), nil
	}
	if err != nil {
		return domain.CallSettings{}, fmt.Errorf("get call settings: %w", err)
	}
	return c, nil
}

func (s *Postgres) SaveCallSettings(ctx context.Context, facilityID, actorID string, c domain.CallSettings) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO facility_call_settings (facility_id, speech_template, screen_template, room, repeat, updated_by, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, now())
		ON CONFLICT (facility_id) DO UPDATE SET speech_template = EXCLUDED.speech_template,
			screen_template = EXCLUDED.screen_template, room = EXCLUDED.room, repeat = EXCLUDED.repeat,
			updated_by = EXCLUDED.updated_by, updated_at = now()`,
		facilityID, c.SpeechTemplate, c.ScreenTemplate, c.Room, c.Repeat, nullable(actorID))
	if err != nil {
		return fmt.Errorf("save call settings: %w", err)
	}
	return nil
}
