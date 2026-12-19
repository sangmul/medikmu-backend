package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

var _ domain.SurgeryStore = (*Postgres)(nil)

const surgeryCols = `id::text, COALESCE(admission_id::text, ''), patient_name, age, operation, surgeon_id::text, surgeon_name, COALESCE(anaesthetist_id::text, ''), anaesthetist_name,
	anaesthesia, asa, room, start_at, ends_at, minutes, status, refused_code, note, scrub, circulating, started_at, done_at`

func scanSurgery(r pgx.Row) (domain.Surgery, error) {
	var s domain.Surgery
	var asa, room int16
	err := r.Scan(&s.ID, &s.AdmissionID, &s.PatientName, &s.Age, &s.Operation, &s.SurgeonID, &s.Surgeon, &s.AnaesthetistID, &s.Anaesthetist,
		&s.Anaesthesia, &asa, &room, &s.Start, &s.End, &s.Minutes, &s.Status, &s.RefusedCode, &s.Note, &s.Scrub, &s.Circulating, &s.StartedAt, &s.DoneAt)
	s.ASA, s.Room = int(asa), int(room)
	s.Checks = map[string]domain.SurgeryCheck{}
	return s, err
}

func (s *Postgres) loadChecks(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, facilityID string, list []domain.Surgery) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]string, len(list))
	idx := map[string]int{}
	for i, c := range list {
		ids[i] = c.ID
		idx[c.ID] = i
	}
	rows, err := q.Query(ctx, `SELECT case_id::text, item, at, by_name, note FROM surgery_checks WHERE facility_id = $1::uuid AND case_id = ANY($2::uuid[])`, facilityID, ids)
	if err != nil {
		return fmt.Errorf("surgery checks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, item string
		var c domain.SurgeryCheck
		if err := rows.Scan(&id, &item, &c.At, &c.By, &c.Note); err != nil {
			return fmt.Errorf("scan surgery check: %w", err)
		}
		list[idx[id]].Checks[item] = c
	}
	return rows.Err()
}

func (s *Postgres) one(ctx context.Context, facilityID, id string) (domain.Surgery, error) {
	c, err := scanSurgery(s.pool.QueryRow(ctx, `SELECT `+surgeryCols+` FROM surgery_cases WHERE id::text = $1 AND facility_id = $2::uuid`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Surgery{}, domain.ErrSurgeryNotFound
	}
	if err != nil {
		return domain.Surgery{}, fmt.Errorf("get surgery: %w", err)
	}
	list := []domain.Surgery{c}
	if err := s.loadChecks(ctx, s.pool, facilityID, list); err != nil {
		return domain.Surgery{}, err
	}
	return list[0], nil
}

// Surgery returns one case of the facility.
func (s *Postgres) Surgery(ctx context.Context, facilityID, id string) (domain.Surgery, error) {
	return s.one(ctx, facilityID, id)
}

// BookSurgery inserts a case. The exclusion constraint turns a room clash into ErrRoomBusy, whoever wins the race.
func (s *Postgres) BookSurgery(ctx context.Context, facilityID string, n domain.NewSurgery) (domain.Surgery, error) {
	status := domain.SurgeryPlanned
	if n.RefusedCode != "" {
		status = domain.SurgeryRefused
	}
	end := n.Start.Add(time.Duration(n.Minutes) * time.Minute)
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO surgery_cases (facility_id, admission_id, patient_name, age, operation, surgeon_id, surgeon_name, anaesthetist_id, anaesthetist_name,
			anaesthesia, asa, room, start_at, minutes, ends_at, status, refused_code, note, created_by)
		VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, $4, $5, $6::uuid, $7, NULLIF($8, '')::uuid, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19::uuid) RETURNING id::text`,
		facilityID, n.AdmissionID, n.PatientName, n.Age, n.Operation, n.SurgeonID, n.Surgeon, n.AnaesthetistID, n.Anaesthetist,
		n.Anaesthesia, n.ASA, n.Room, n.Start, n.Minutes, end, status, n.RefusedCode, n.Note, n.CreatedBy).Scan(&id)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23P01" {
		busy := &domain.RoomBusyError{Room: n.Room}
		_ = s.pool.QueryRow(ctx, `SELECT patient_name, start_at, ends_at FROM surgery_cases
			WHERE facility_id = $1::uuid AND room = $2 AND status NOT IN ('cancelled', 'cannot_be_done') AND tstzrange(start_at, ends_at) && tstzrange($3, $4)
			ORDER BY start_at LIMIT 1`, facilityID, n.Room, n.Start, end).Scan(&busy.PatientName, &busy.From, &busy.To)
		return domain.Surgery{}, busy
	}
	if err != nil {
		return domain.Surgery{}, fmt.Errorf("book surgery: %w", err)
	}
	return s.one(ctx, facilityID, id)
}

// ListSurgeries pages cases by start time, earliest first.
func (s *Postgres) ListSurgeries(ctx context.Context, facilityID string, f domain.SurgeryFilter, loc *time.Location) ([]domain.Surgery, string, error) {
	var curAt *time.Time
	var curID *string
	if f.Cursor != "" {
		t, id, err := decodeCursor(f.Cursor)
		if err != nil {
			return nil, "", err
		}
		curAt, curID = &t, &id
	}
	var dayFrom, dayTo *time.Time
	if f.Date != "" {
		d, err := time.ParseInLocation("2006-01-02", f.Date, loc)
		if err != nil {
			return nil, "", domain.ErrInvalidCursor
		}
		e := d.AddDate(0, 0, 1)
		dayFrom, dayTo = &d, &e
	}
	rows, err := s.pool.Query(ctx, `SELECT `+surgeryCols+` FROM surgery_cases
		WHERE facility_id = $1::uuid
		  AND ($2 = '' OR status = $2) AND ($3 = 0 OR room = $3)
		  AND ($4 = '' OR admission_id = NULLIF($4, '')::uuid)
		  AND ($5::timestamptz IS NULL OR start_at >= $5) AND ($6::timestamptz IS NULL OR start_at < $6)
		  AND ($7::timestamptz IS NULL OR start_at >= $7) AND ($8::timestamptz IS NULL OR start_at < $8)
		  AND ($9::timestamptz IS NULL OR (start_at, id) > ($9, $10::uuid))
		ORDER BY start_at, id LIMIT $11`,
		facilityID, f.Status, f.Room, f.AdmissionID, f.From, f.To, dayFrom, dayTo, curAt, curID, f.Limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("list surgeries: %w", err)
	}
	var out []domain.Surgery
	for rows.Next() {
		c, err := scanSurgery(rows)
		if err != nil {
			rows.Close()
			return nil, "", fmt.Errorf("scan surgery: %w", err)
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > f.Limit {
		out = out[:f.Limit]
		last := out[len(out)-1]
		next = encodeCursor(last.Start, last.ID)
	}
	if out == nil {
		out = []domain.Surgery{}
	}
	if err := s.loadChecks(ctx, s.pool, facilityID, out); err != nil {
		return nil, "", err
	}
	return out, next, nil
}

// NextSurgery is the nearest planned case from now, or nil.
func (s *Postgres) NextSurgery(ctx context.Context, facilityID string, now time.Time) (*domain.Surgery, error) {
	c, err := scanSurgery(s.pool.QueryRow(ctx, `SELECT `+surgeryCols+` FROM surgery_cases WHERE facility_id = $1::uuid AND status = 'planned' AND start_at >= $2 ORDER BY start_at, id LIMIT 1`, facilityID, now))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("next surgery: %w", err)
	}
	return &c, nil
}

// locked runs fn on a case row locked FOR UPDATE inside a transaction and returns the fresh case.
func (s *Postgres) locked(ctx context.Context, facilityID, id string, fn func(tx pgx.Tx, c domain.Surgery) error) (domain.Surgery, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Surgery{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := scanSurgery(tx.QueryRow(ctx, `SELECT `+surgeryCols+` FROM surgery_cases WHERE id::text = $1 AND facility_id = $2::uuid FOR UPDATE`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Surgery{}, domain.ErrSurgeryNotFound
	}
	if err != nil {
		return domain.Surgery{}, fmt.Errorf("lock surgery: %w", err)
	}
	if err := fn(tx, c); err != nil {
		return domain.Surgery{}, err
	}
	out, err := scanSurgery(tx.QueryRow(ctx, `SELECT `+surgeryCols+` FROM surgery_cases WHERE id = $1::uuid`, c.ID))
	if err != nil {
		return domain.Surgery{}, fmt.Errorf("reload surgery: %w", err)
	}
	list := []domain.Surgery{out}
	if err := s.loadChecks(ctx, tx, facilityID, list); err != nil {
		return domain.Surgery{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Surgery{}, fmt.Errorf("commit: %w", err)
	}
	return list[0], nil
}

func checkCount(ctx context.Context, tx pgx.Tx, id string) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM surgery_checks WHERE case_id = $1::uuid`, id).Scan(&n)
	return n, err
}

// TickCheck sets or clears a checklist item of a planned case.
func (s *Postgres) TickCheck(ctx context.Context, facilityID, id, item string, on bool, by, note string, now time.Time) (domain.Surgery, error) {
	return s.locked(ctx, facilityID, id, func(tx pgx.Tx, c domain.Surgery) error {
		if c.Status != domain.SurgeryPlanned {
			return domain.ErrChecklistClosed
		}
		var err error
		if on {
			_, err = tx.Exec(ctx, `INSERT INTO surgery_checks (case_id, facility_id, item, at, by_name, note) VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6)
				ON CONFLICT (case_id, item) DO UPDATE SET at = EXCLUDED.at, by_name = EXCLUDED.by_name, note = EXCLUDED.note`, id, facilityID, item, now, by, note)
		} else {
			_, err = tx.Exec(ctx, `DELETE FROM surgery_checks WHERE case_id = $1::uuid AND item = $2`, id, item)
		}
		if err != nil {
			return fmt.Errorf("tick check: %w", err)
		}
		return nil
	})
}

// StartSurgery moves a planned case to in_progress when the checklist is complete and the room is free.
func (s *Postgres) StartSurgery(ctx context.Context, facilityID, id string, now time.Time) (domain.Surgery, error) {
	return s.locked(ctx, facilityID, id, func(tx pgx.Tx, c domain.Surgery) error {
		if c.Status != domain.SurgeryPlanned {
			return domain.ErrBadTransition
		}
		n, err := checkCount(ctx, tx, id)
		if err != nil {
			return fmt.Errorf("count checks: %w", err)
		}
		if n < len(domain.ChecklistItems) {
			return &domain.ChecklistIncompleteError{Done: n, Total: len(domain.ChecklistItems)}
		}
		var busy bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM surgery_cases WHERE facility_id = $1::uuid AND room = $2 AND status = 'in_progress' AND id <> $3::uuid)`,
			facilityID, c.Room, id).Scan(&busy); err != nil {
			return fmt.Errorf("room in use: %w", err)
		}
		if busy {
			return domain.ErrRoomInUse
		}
		if _, err := tx.Exec(ctx, `UPDATE surgery_cases SET status = 'in_progress', started_at = $2 WHERE id = $1::uuid`, id, now); err != nil {
			return fmt.Errorf("start surgery: %w", err)
		}
		return nil
	})
}

// FinishSurgery moves an in-progress case to done.
func (s *Postgres) FinishSurgery(ctx context.Context, facilityID, id string, now time.Time) (domain.Surgery, error) {
	return s.locked(ctx, facilityID, id, func(tx pgx.Tx, c domain.Surgery) error {
		if c.Status != domain.SurgeryInProgress {
			return domain.ErrBadTransition
		}
		if _, err := tx.Exec(ctx, `UPDATE surgery_cases SET status = 'done', done_at = $2 WHERE id = $1::uuid`, id, now); err != nil {
			return fmt.Errorf("finish surgery: %w", err)
		}
		return nil
	})
}

// CancelSurgery cancels a planned case; the room frees up for the time slot.
func (s *Postgres) CancelSurgery(ctx context.Context, facilityID, id, reason string) (domain.Surgery, error) {
	return s.locked(ctx, facilityID, id, func(tx pgx.Tx, c domain.Surgery) error {
		if c.Status != domain.SurgeryPlanned {
			return domain.ErrBadTransition
		}
		if _, err := tx.Exec(ctx, `UPDATE surgery_cases SET status = 'cancelled', note = $2 WHERE id = $1::uuid`, id, reason); err != nil {
			return fmt.Errorf("cancel surgery: %w", err)
		}
		return nil
	})
}

// SetTeam names the nurses of a case that is still planned or in progress.
func (s *Postgres) SetTeam(ctx context.Context, facilityID, id, scrub, circulating string) (domain.Surgery, error) {
	return s.locked(ctx, facilityID, id, func(tx pgx.Tx, c domain.Surgery) error {
		if c.Status != domain.SurgeryPlanned && c.Status != domain.SurgeryInProgress {
			return domain.ErrBadTransition
		}
		if _, err := tx.Exec(ctx, `UPDATE surgery_cases SET scrub = $2, circulating = $3 WHERE id = $1::uuid`, id, scrub, circulating); err != nil {
			return fmt.Errorf("set team: %w", err)
		}
		return nil
	})
}
