// Package store persists emergency room cases in Postgres (#70). Every query filters by facility; every change to a case locks its
// row first, checks the status and writes its note in the same transaction.
package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/emergency/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store over pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

var wib = domain.Jakarta()

const caseCols = `id::text, number, COALESCE(patient_id::text, ''), name, age, sex, arrived_at, arrival, complaint, triage, status, seen_at,
	attended_name, COALESCE(bed, ''), obs_started_at, review_at, closed_at, COALESCE(outcome_kind, ''), outcome_text, destination, transport`

func scanCase(r pgx.Row) (domain.Case, error) {
	var c domain.Case
	var kind, text, dest, transp string
	err := r.Scan(&c.ID, &c.Number, &c.PatientID, &c.Name, &c.Age, &c.Sex, &c.ArrivedAt, &c.Arrival, &c.Complaint, &c.Triage, &c.Status, &c.SeenAt,
		&c.AttendedBy, &c.Bed, &c.ObsStartedAt, &c.ReviewAt, &c.ClosedAt, &kind, &text, &dest, &transp)
	if kind != "" {
		c.Outcome = &domain.Outcome{Kind: kind, Text: text, Destination: dest, Transport: transp}
	}
	return c, err
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

const readingCols = `at, by_name, temp::float8, hr, rr, spo2, bp_sys, bp_dia, gcs, note`

func scanReading(r pgx.Row) (domain.Reading, error) {
	var x domain.Reading
	err := r.Scan(&x.At, &x.By, &x.Temp, &x.HR, &x.RR, &x.SpO2, &x.BPSys, &x.BPDia, &x.GCS, &x.Note)
	return x, err
}

func load(ctx context.Context, q queryer, facilityID, id string) (domain.Case, error) {
	c, err := scanCase(q.QueryRow(ctx, `SELECT `+caseCols+` FROM er_cases WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Case{}, domain.ErrCaseNotFound
	}
	if err != nil {
		return domain.Case{}, fmt.Errorf("get case: %w", err)
	}
	rows, err := q.Query(ctx, `SELECT `+readingCols+` FROM er_readings WHERE case_id = $1::uuid AND facility_id = $2::uuid ORDER BY at, id`, id, facilityID)
	if err != nil {
		return domain.Case{}, fmt.Errorf("readings: %w", err)
	}
	for rows.Next() {
		x, err := scanReading(rows)
		if err != nil {
			rows.Close()
			return domain.Case{}, fmt.Errorf("scan reading: %w", err)
		}
		c.Readings = append(c.Readings, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return domain.Case{}, fmt.Errorf("readings: %w", err)
	}
	nrows, err := q.Query(ctx, `SELECT at, by_name, text FROM er_notes WHERE case_id = $1::uuid AND facility_id = $2::uuid ORDER BY at, id`, id, facilityID)
	if err != nil {
		return domain.Case{}, fmt.Errorf("notes: %w", err)
	}
	defer nrows.Close()
	for nrows.Next() {
		var n domain.Note
		if err := nrows.Scan(&n.At, &n.By, &n.Text); err != nil {
			return domain.Case{}, fmt.Errorf("scan note: %w", err)
		}
		c.Notes = append(c.Notes, n)
	}
	return c, nrows.Err()
}

func (s *Postgres) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// lock takes the case row and returns its status and triage level.
func lock(ctx context.Context, tx pgx.Tx, facilityID, id string) (status string, triage int, err error) {
	err = tx.QueryRow(ctx, `SELECT status, triage FROM er_cases WHERE facility_id = $1::uuid AND id = $2::uuid FOR UPDATE`, facilityID, id).Scan(&status, &triage)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, domain.ErrCaseNotFound
	}
	if err != nil {
		return "", 0, fmt.Errorf("lock case: %w", err)
	}
	return status, triage, nil
}

func addNote(ctx context.Context, tx pgx.Tx, facilityID, id string, at time.Time, by, text string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO er_notes (case_id, facility_id, at, by_name, text) VALUES ($1::uuid, $2::uuid, $3, $4, $5)`, id, facilityID, at, by, text); err != nil {
		return fmt.Errorf("add note: %w", err)
	}
	return nil
}

func insertReading(ctx context.Context, tx pgx.Tx, facilityID, id string, r domain.Reading) error {
	if _, err := tx.Exec(ctx, `INSERT INTO er_readings (case_id, facility_id, at, by_name, temp, hr, rr, spo2, bp_sys, bp_dia, gcs, note)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`, id, facilityID, r.At, r.By, r.Temp, r.HR, r.RR, r.SpO2, r.BPSys, r.BPDia, r.GCS, r.Note); err != nil {
		return fmt.Errorf("add reading: %w", err)
	}
	return nil
}

// Register opens a case: the number comes from a per-facility yearly counter (never a row count), the first readings and the
// arrival note are written with it.
func (s *Postgres) Register(ctx context.Context, facilityID string, n domain.NewCase) (domain.Case, error) {
	var out domain.Case
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var seq int
		if err := tx.QueryRow(ctx, `INSERT INTO er_case_counters (facility_id, year, last_seq) VALUES ($1::uuid, $2, 1)
			ON CONFLICT (facility_id, year) DO UPDATE SET last_seq = er_case_counters.last_seq + 1 RETURNING last_seq`, facilityID, n.Year).Scan(&seq); err != nil {
			return fmt.Errorf("counter: %w", err)
		}
		number := fmt.Sprintf("ER-%02d-%03d", n.Year%100, seq)
		var pid any
		if n.PatientID != "" {
			pid = n.PatientID
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO er_cases (facility_id, number, patient_id, name, age, sex, arrived_at, arrival, complaint, triage, status, created_by)
			VALUES ($1::uuid, $2, $3::uuid, $4, $5, $6, $7, $8, $9, $10, 'waiting', $11::uuid) RETURNING id::text`,
			facilityID, number, pid, n.Name, n.Age, n.Sex, n.Now, n.Arrival, n.Complaint, n.Triage, n.By).Scan(&id); err != nil {
			return fmt.Errorf("insert case: %w", err)
		}
		if n.First != nil {
			if err := insertReading(ctx, tx, facilityID, id, *n.First); err != nil {
				return err
			}
		}
		if err := addNote(ctx, tx, facilityID, id, n.Now, n.ByName, fmt.Sprintf("Arrived: %s. Triage level %d.", domain.ArrivalLabel(n.Arrival), n.Triage)); err != nil {
			return err
		}
		c, err := load(ctx, tx, facilityID, id)
		out = c
		return err
	})
	return out, err
}

// Get returns a case with its readings and notes.
func (s *Postgres) Get(ctx context.Context, facilityID, id string) (domain.Case, error) {
	return load(ctx, s.pool, facilityID, id)
}

const rowCols = `id::text, number, name, age, triage, status, arrived_at, seen_at, complaint`

func scanRows(rows pgx.Rows) ([]domain.Row, error) {
	defer rows.Close()
	out := []domain.Row{}
	for rows.Next() {
		var r domain.Row
		if err := rows.Scan(&r.ID, &r.Number, &r.Name, &r.Age, &r.Triage, &r.Status, &r.ArrivedAt, &r.SeenAt, &r.Complaint); err != nil {
			return nil, fmt.Errorf("scan row: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const queueOrder = `ORDER BY triage, arrived_at, id`

// Queue returns the waiting cases, most urgent first and within a level the longest waiting.
func (s *Postgres) Queue(ctx context.Context, facilityID string) ([]domain.Row, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+rowCols+` FROM er_cases WHERE facility_id = $1::uuid AND status = 'waiting' `+queueOrder, facilityID)
	if err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	return scanRows(rows)
}

// List returns a page of cases. A list of waiting cases only is in queue order, any other list is newest arrival first.
// The cursor is an offset: the lists are short and the order is stable.
func (s *Postgres) List(ctx context.Context, facilityID string, f domain.ListFilter) ([]domain.Row, string, error) {
	args := []any{facilityID}
	where := []string{"facility_id = $1::uuid"}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	if len(f.Statuses) > 0 {
		add("status = ANY(?)", f.Statuses)
	}
	if f.From != nil {
		add("arrived_at >= ?", *f.From)
	}
	if f.To != nil {
		add("arrived_at < ?", *f.To)
	}
	if f.Triage != 0 {
		add("triage = ?", f.Triage)
	}
	if f.Q != "" {
		args = append(args, "%"+escapeLike(f.Q)+"%")
		where = append(where, fmt.Sprintf("(name ILIKE $%d OR number ILIKE $%d)", len(args), len(args)))
	}
	order := `ORDER BY arrived_at DESC, id DESC`
	if len(f.Statuses) == 1 && f.Statuses[0] == domain.Waiting {
		order = queueOrder
	}
	off := 0
	if f.Cursor != "" {
		n, err := strconv.Atoi(strings.TrimPrefix(f.Cursor, "o"))
		if err != nil || n < 0 || !strings.HasPrefix(f.Cursor, "o") {
			return nil, "", domain.ErrInvalidCursor
		}
		off = n
	}
	args = append(args, f.Limit+1, off)
	rows, err := s.pool.Query(ctx, `SELECT `+rowCols+` FROM er_cases WHERE `+strings.Join(where, " AND ")+` `+order+
		fmt.Sprintf(` LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list cases: %w", err)
	}
	out, err := scanRows(rows)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > f.Limit {
		out = out[:f.Limit]
		next = "o" + strconv.Itoa(off+f.Limit)
	}
	return out, next, nil
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// seedBeds gives a facility with no observation beds the default four.
func seedBeds(ctx context.Context, q interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}, facilityID string) error {
	if _, err := q.Exec(ctx, `INSERT INTO er_beds (facility_id, name)
		SELECT $1::uuid, 'OBS-' || g FROM generate_series(1, 4) g
		WHERE NOT EXISTS (SELECT 1 FROM er_beds WHERE facility_id = $1::uuid) ON CONFLICT DO NOTHING`, facilityID); err != nil {
		return fmt.Errorf("seed beds: %w", err)
	}
	return nil
}

// Beds lists the observation beds and who is in them.
func (s *Postgres) Beds(ctx context.Context, facilityID string) ([]domain.Bed, error) {
	if err := seedBeds(ctx, s.pool, facilityID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT b.name, COALESCE(c.id::text, '') FROM er_beds b
		LEFT JOIN er_cases c ON c.facility_id = b.facility_id AND c.bed = b.name AND c.status = 'observation'
		WHERE b.facility_id = $1::uuid ORDER BY length(b.name), b.name`, facilityID)
	if err != nil {
		return nil, fmt.Errorf("beds: %w", err)
	}
	defer rows.Close()
	out := []domain.Bed{}
	for rows.Next() {
		var b domain.Bed
		if err := rows.Scan(&b.Name, &b.CaseID); err != nil {
			return nil, fmt.Errorf("scan bed: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// LinkPatient identifies an unknown patient; the old name stays in a note.
func (s *Postgres) LinkPatient(ctx context.Context, facilityID, id string, p domain.Ident, by string, now time.Time) (domain.Case, error) {
	var out domain.Case
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if _, _, err := lock(ctx, tx, facilityID, id); err != nil {
			return err
		}
		var oldName string
		var linked bool
		if err := tx.QueryRow(ctx, `SELECT name, patient_id IS NOT NULL FROM er_cases WHERE id = $1::uuid`, id).Scan(&oldName, &linked); err != nil {
			return fmt.Errorf("read case: %w", err)
		}
		if linked {
			return domain.ErrAlreadyLinked
		}
		if _, err := tx.Exec(ctx, `UPDATE er_cases SET patient_id = $3::uuid, name = $4, age = $5, sex = $6 WHERE id = $1::uuid AND facility_id = $2::uuid`,
			id, facilityID, p.PatientID, p.Name, p.Age, p.Sex); err != nil {
			return fmt.Errorf("link patient: %w", err)
		}
		if err := addNote(ctx, tx, facilityID, id, now, by, "Identified as "+p.Name+" (was "+oldName+")."); err != nil {
			return err
		}
		c, err := load(ctx, tx, facilityID, id)
		out = c
		return err
	})
	return out, err
}

// StartTreatment takes a waiting patient in and lists the more urgent cases still waiting.
func (s *Postgres) StartTreatment(ctx context.Context, facilityID, id, userID, byName string, now time.Time) (domain.Case, []domain.Ahead, error) {
	var out domain.Case
	ahead := []domain.Ahead{}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		status, triage, err := lock(ctx, tx, facilityID, id)
		if err != nil {
			return err
		}
		if status != domain.Waiting {
			return domain.ErrBadTransition
		}
		if _, err := tx.Exec(ctx, `UPDATE er_cases SET status = 'in_treatment', seen_at = $3, attended_by = $4::uuid, attended_name = $5 WHERE id = $1::uuid AND facility_id = $2::uuid`,
			id, facilityID, now, userID, byName); err != nil {
			return fmt.Errorf("start treatment: %w", err)
		}
		if err := addNote(ctx, tx, facilityID, id, now, byName, "Seen by "+byName+"."); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id::text, number, triage FROM er_cases WHERE facility_id = $1::uuid AND status = 'waiting' AND triage < $2 `+queueOrder, facilityID, triage)
		if err != nil {
			return fmt.Errorf("urgent ahead: %w", err)
		}
		for rows.Next() {
			var a domain.Ahead
			if err := rows.Scan(&a.ID, &a.Number, &a.Triage); err != nil {
				rows.Close()
				return fmt.Errorf("scan ahead: %w", err)
			}
			ahead = append(ahead, a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		c, err := load(ctx, tx, facilityID, id)
		out = c
		return err
	})
	return out, ahead, err
}

// AddReading records a set of readings and returns it with the case's current triage level.
func (s *Postgres) AddReading(ctx context.Context, facilityID, id string, r domain.Reading) (domain.Reading, int, error) {
	var triage int
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		status, t, err := lock(ctx, tx, facilityID, id)
		if err != nil {
			return err
		}
		if domain.Closed(status) {
			return domain.ErrCaseClosed
		}
		triage = t
		return insertReading(ctx, tx, facilityID, id, r)
	})
	return r, triage, err
}

// AddNote appends a line to the case log. Late documentation after closing is allowed.
func (s *Postgres) AddNote(ctx context.Context, facilityID, id string, n domain.Note) (domain.Note, error) {
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if _, _, err := lock(ctx, tx, facilityID, id); err != nil {
			return err
		}
		return addNote(ctx, tx, facilityID, id, n.At, n.By, n.Text)
	})
	return n, err
}

// ChangeTriage sets a new level and logs the reason.
func (s *Postgres) ChangeTriage(ctx context.Context, facilityID, id string, level int, reason, by string, now time.Time) (domain.Case, error) {
	var out domain.Case
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		status, old, err := lock(ctx, tx, facilityID, id)
		if err != nil {
			return err
		}
		if domain.Closed(status) {
			return domain.ErrCaseClosed
		}
		if old == level {
			return domain.ErrSameLevel
		}
		if _, err := tx.Exec(ctx, `UPDATE er_cases SET triage = $3 WHERE id = $1::uuid AND facility_id = $2::uuid`, id, facilityID, level); err != nil {
			return fmt.Errorf("change triage: %w", err)
		}
		if err := addNote(ctx, tx, facilityID, id, now, by, fmt.Sprintf("Triage level %d to %d: %s", old, level, reason)); err != nil {
			return err
		}
		c, err := load(ctx, tx, facilityID, id)
		out = c
		return err
	})
	return out, err
}

func clock(t time.Time) string { return t.In(wib).Format("15:04") }

// StartObservation moves an in-treatment case to an observation bed. The bed is taken by the unique index, not by a read.
func (s *Postgres) StartObservation(ctx context.Context, facilityID, id, bed string, reviewIn int, by string, now time.Time) (domain.Case, error) {
	var out domain.Case
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		status, _, err := lock(ctx, tx, facilityID, id)
		if err != nil {
			return err
		}
		if status != domain.InTreatment {
			return domain.ErrBadTransition
		}
		if err := seedBeds(ctx, tx, facilityID); err != nil {
			return err
		}
		var name string
		if err := tx.QueryRow(ctx, `SELECT name FROM er_beds WHERE facility_id = $1::uuid AND upper(name) = upper($2)`, facilityID, bed).Scan(&name); errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrBedNotFound
		} else if err != nil {
			return fmt.Errorf("find bed: %w", err)
		}
		review := now.Add(time.Duration(reviewIn) * time.Minute)
		if _, err := tx.Exec(ctx, `UPDATE er_cases SET status = 'observation', bed = $3, obs_started_at = $4, review_at = $5 WHERE id = $1::uuid AND facility_id = $2::uuid`,
			id, facilityID, name, now, review); err != nil {
			var pe *pgconn.PgError
			if errors.As(err, &pe) && pe.Code == "23505" {
				return domain.ErrBedOccupied
			}
			return fmt.Errorf("start observation: %w", err)
		}
		if err := addNote(ctx, tx, facilityID, id, now, by, fmt.Sprintf("Under observation in %s, next review %s.", name, clock(review))); err != nil {
			return err
		}
		c, err := load(ctx, tx, facilityID, id)
		out = c
		return err
	})
	return out, err
}

// ScheduleReview sets the next review of an observed case.
func (s *Postgres) ScheduleReview(ctx context.Context, facilityID, id string, in int, by string, now time.Time) (domain.Case, error) {
	var out domain.Case
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		status, _, err := lock(ctx, tx, facilityID, id)
		if err != nil {
			return err
		}
		if status != domain.Observation {
			return domain.ErrBadTransition
		}
		review := now.Add(time.Duration(in) * time.Minute)
		if _, err := tx.Exec(ctx, `UPDATE er_cases SET review_at = $3 WHERE id = $1::uuid AND facility_id = $2::uuid`, id, facilityID, review); err != nil {
			return fmt.Errorf("schedule review: %w", err)
		}
		if err := addNote(ctx, tx, facilityID, id, now, by, "Next review at "+clock(review)+"."); err != nil {
			return err
		}
		c, err := load(ctx, tx, facilityID, id)
		out = c
		return err
	})
	return out, err
}

// Close discharges or refers a case. A waiting case has not been seen; a discharge needs a set of readings and refuses while the
// last one still calls for a triage level. The observation bed is freed in the same statement.
func (s *Postgres) Close(ctx context.Context, facilityID, id string, c domain.CloseRecord) (domain.Case, error) {
	var out domain.Case
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		status, _, err := lock(ctx, tx, facilityID, id)
		if err != nil {
			return err
		}
		switch {
		case domain.Closed(status):
			return domain.ErrCaseClosed
		case status == domain.Waiting:
			return domain.ErrNotSeen
		}
		if c.Kind == domain.Discharged {
			last, err := scanReading(tx.QueryRow(ctx, `SELECT `+readingCols+` FROM er_readings WHERE case_id = $1::uuid AND facility_id = $2::uuid
				AND (temp IS NOT NULL OR hr IS NOT NULL OR rr IS NOT NULL OR spo2 IS NOT NULL OR bp_sys IS NOT NULL OR gcs IS NOT NULL)
				ORDER BY at DESC, id DESC LIMIT 1`, id, facilityID))
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrNoReadings
			}
			if err != nil {
				return fmt.Errorf("last reading: %w", err)
			}
			if h := domain.HintFor(last); h != nil {
				return &domain.WorryingError{Hint: *h}
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE er_cases SET status = $3, closed_at = $4, bed = NULL, review_at = NULL,
			outcome_kind = $3, outcome_text = $5, destination = $6, transport = $7 WHERE id = $1::uuid AND facility_id = $2::uuid`,
			id, facilityID, c.Kind, c.Now, c.Text, c.Destination, c.Transport); err != nil {
			return fmt.Errorf("close case: %w", err)
		}
		text := "Discharged: " + c.Text
		if c.Kind == domain.Referred {
			text = "Referred to " + c.Destination + ": " + c.Text
		}
		if err := addNote(ctx, tx, facilityID, id, c.Now, c.ByName, text); err != nil {
			return err
		}
		cs, err := load(ctx, tx, facilityID, id)
		out = cs
		return err
	})
	return out, err
}

// Summary counts the cases that arrived in [from, to) and the cases in the department right now.
func (s *Postgres) Summary(ctx context.Context, facilityID string, from, to time.Time) (domain.Summary, error) {
	sum := domain.Summary{ByLevel: map[int]int{1: 0, 2: 0, 3: 0, 4: 0, 5: 0}}
	var avg *float64
	if err := s.pool.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE arrived_at >= $2 AND arrived_at < $3),
			count(*) FILTER (WHERE status = 'waiting'),
			count(*) FILTER (WHERE status = 'in_treatment'),
			count(*) FILTER (WHERE status = 'observation'),
			count(*) FILTER (WHERE arrived_at >= $2 AND arrived_at < $3 AND status IN ('discharged', 'referred')),
			count(*) FILTER (WHERE arrived_at >= $2 AND arrived_at < $3 AND status = 'referred'),
			avg(extract(epoch FROM seen_at - arrived_at) / 60) FILTER (WHERE arrived_at >= $2 AND arrived_at < $3 AND seen_at IS NOT NULL)
		FROM er_cases WHERE facility_id = $1::uuid`, facilityID, from, to).
		Scan(&sum.Arrived, &sum.Waiting, &sum.InTreatment, &sum.Observing, &sum.Closed, &sum.Referred, &avg); err != nil {
		return domain.Summary{}, fmt.Errorf("summary: %w", err)
	}
	if avg != nil {
		v := int(*avg + 0.5)
		sum.AvgWaitMinutes = &v
	}
	rows, err := s.pool.Query(ctx, `SELECT triage, count(*) FROM er_cases WHERE facility_id = $1::uuid AND arrived_at >= $2 AND arrived_at < $3 GROUP BY triage`, facilityID, from, to)
	if err != nil {
		return domain.Summary{}, fmt.Errorf("summary levels: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var l, n int
		if err := rows.Scan(&l, &n); err != nil {
			return domain.Summary{}, fmt.Errorf("scan level: %w", err)
		}
		sum.ByLevel[l] = n
	}
	return sum, rows.Err()
}

// Export returns the cases that arrived in [from, to), oldest first, for the register.
func (s *Postgres) Export(ctx context.Context, facilityID string, from, to time.Time) ([]domain.ExportRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+caseCols+` FROM er_cases WHERE facility_id = $1::uuid AND arrived_at >= $2 AND arrived_at < $3 ORDER BY arrived_at, id`, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("export: %w", err)
	}
	defer rows.Close()
	out := []domain.ExportRow{}
	for rows.Next() {
		c, err := scanCase(rows)
		if err != nil {
			return nil, fmt.Errorf("scan export: %w", err)
		}
		out = append(out, domain.ExportRow{Case: c})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, s.addMedicines(ctx, facilityID, out)
}

// addMedicines fills the "Medicines given" column of the register from the medicines that were not voided.
func (s *Postgres) addMedicines(ctx context.Context, facilityID string, rows []domain.ExportRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, len(rows))
	at := map[string]int{}
	for i, r := range rows {
		ids[i], at[r.Case.ID] = r.Case.ID, i
	}
	mr, err := s.pool.Query(ctx, `SELECT case_id::text, trim(name || ' ' || strength) || ' × ' || qty FROM er_medications
		WHERE facility_id = $1::uuid AND case_id = ANY($2::uuid[]) AND voided_at IS NULL ORDER BY at, id`, facilityID, ids)
	if err != nil {
		return fmt.Errorf("export medicines: %w", err)
	}
	defer mr.Close()
	for mr.Next() {
		var id, text string
		if err := mr.Scan(&id, &text); err != nil {
			return fmt.Errorf("scan export medicine: %w", err)
		}
		i := at[id]
		if rows[i].Medicines != "" {
			rows[i].Medicines += "; "
		}
		rows[i].Medicines += text
	}
	return mr.Err()
}
