// Package store persists what the mother enters in her digital Buku KIA.
package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/kiabook/domain"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// PlanStates returns the ticked state of the items the member has touched.
func (s *Postgres) PlanStates(ctx context.Context, memberID string) (map[string]domain.PlanState, error) {
	out := map[string]domain.PlanState{}
	if !uuidRe.MatchString(memberID) {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT item_id, done, updated_at FROM birth_plan_items WHERE family_member_id = $1`, memberID)
	if err != nil {
		return nil, fmt.Errorf("list birth plan: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var st domain.PlanState
		if err := rows.Scan(&id, &st.Done, &st.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan birth plan: %w", err)
		}
		out[id] = st
	}
	return out, rows.Err()
}

// SetPlanItem ticks or unticks an item.
func (s *Postgres) SetPlanItem(ctx context.Context, memberID, itemID string, done bool, at time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO birth_plan_items (family_member_id, item_id, done, updated_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (family_member_id, item_id) DO UPDATE SET done = EXCLUDED.done, updated_at = EXCLUDED.updated_at`, memberID, itemID, done, at)
	if err != nil {
		return fmt.Errorf("set birth plan item: %w", err)
	}
	return nil
}

// Movement returns the day's count, or nil when none was taken.
func (s *Postgres) Movement(ctx context.Context, memberID, day string) (*domain.Movement, error) {
	var m domain.Movement
	err := s.pool.QueryRow(ctx, `SELECT to_char(day, 'YYYY-MM-DD'), count, first_at, last_at, completed_at FROM movement_counts WHERE family_member_id = $1 AND day = $2::date`,
		memberID, day).Scan(&m.Day, &m.Count, &m.FirstAt, &m.LastAt, &m.CompletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // no row is a normal answer
	}
	if err != nil {
		return nil, fmt.Errorf("get movement count: %w", err)
	}
	return &m, nil
}

// AddMovement counts one movement in a single statement, so two taps never lose one or pass the goal.
func (s *Postgres) AddMovement(ctx context.Context, memberID, day string, at time.Time) (domain.Movement, error) {
	var m domain.Movement
	err := s.pool.QueryRow(ctx, `INSERT INTO movement_counts (family_member_id, day, count, first_at, last_at, completed_at)
		VALUES ($1, $2::date, 1, $3, $3, NULL)
		ON CONFLICT (family_member_id, day) DO UPDATE SET
			count = LEAST(movement_counts.count + 1, $4),
			last_at = CASE WHEN movement_counts.count >= $4 THEN movement_counts.last_at ELSE EXCLUDED.last_at END,
			completed_at = CASE WHEN movement_counts.completed_at IS NULL AND movement_counts.count + 1 >= $4 THEN EXCLUDED.last_at ELSE movement_counts.completed_at END
		RETURNING to_char(day, 'YYYY-MM-DD'), count, first_at, last_at, completed_at`, memberID, day, at, domain.MovementGoal).Scan(&m.Day, &m.Count, &m.FirstAt, &m.LastAt, &m.CompletedAt)
	if err != nil {
		return domain.Movement{}, fmt.Errorf("add movement: %w", err)
	}
	return m, nil
}

// Answers returns the member's milestone answers by question id.
func (s *Postgres) Answers(ctx context.Context, memberID string) (map[string]bool, error) {
	out := map[string]bool{}
	if !uuidRe.MatchString(memberID) {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT question_id, answer FROM milestone_answers WHERE family_member_id = $1`, memberID)
	if err != nil {
		return nil, fmt.Errorf("list milestone answers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var a bool
		if err := rows.Scan(&id, &a); err != nil {
			return nil, fmt.Errorf("scan milestone answer: %w", err)
		}
		out[id] = a
	}
	return out, rows.Err()
}

// SetAnswer stores an answer, or removes it when answer is nil.
func (s *Postgres) SetAnswer(ctx context.Context, memberID, questionID string, band int, answer *bool, at time.Time) error {
	if answer == nil {
		if _, err := s.pool.Exec(ctx, `DELETE FROM milestone_answers WHERE family_member_id = $1 AND question_id = $2`, memberID, questionID); err != nil {
			return fmt.Errorf("clear milestone answer: %w", err)
		}
		return nil
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO milestone_answers (family_member_id, question_id, age_band, answer, answered_at) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (family_member_id, question_id) DO UPDATE SET answer = EXCLUDED.answer, age_band = EXCLUDED.age_band, answered_at = EXCLUDED.answered_at`,
		memberID, questionID, domain.BandCode(band), *answer, at)
	if err != nil {
		return fmt.Errorf("set milestone answer: %w", err)
	}
	return nil
}
