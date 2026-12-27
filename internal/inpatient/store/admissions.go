package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

var (
	_ domain.AdmissionStore = (*Postgres)(nil)
	_ domain.Occupants      = (*Postgres)(nil)
)

const admCols = `id::text, number, COALESCE(patient_id::text, ''), name, age_label, sex, admitted_at, source, COALESCE(source_ref::text, ''), diagnosis,
	COALESCE(doctor_user_id::text, ''), doctor_name, COALESCE(bed_id::text, ''), bed_name, bed_ward, status, discharged_at, COALESCE(discharge_note, ''),
	discharge_today, eating_walking, COALESCE(sep, ''), bpjs_package, COALESCE(admitted_by::text, ''), admitted_by_name, charged_days, bpjs`

func scanAdm(r pgx.Row) (domain.Admission, error) {
	var a domain.Admission
	err := r.Scan(&a.ID, &a.Number, &a.PatientID, &a.Name, &a.Age, &a.Sex, &a.AdmittedAt, &a.Source, &a.SourceRef, &a.Diagnosis, &a.DoctorID, &a.DoctorName,
		&a.BedID, &a.BedName, &a.BedWard, &a.Status, &a.DischargedAt, &a.DischargeNote, &a.DischargeToday, &a.EatingWalking, &a.SEP, &a.BPJSPackage, &a.AdmittedByID, &a.AdmittedBy, &a.ChargedDays, &a.BPJS)
	a.Moves = []domain.Move{}
	return a, err
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func loadMoves(ctx context.Context, q queryer, facilityID, id string) ([]domain.Move, error) {
	rows, err := q.Query(ctx, `SELECT from_bed, to_bed, reason, at, by_name FROM admission_moves WHERE admission_id = $1::uuid AND facility_id = $2::uuid ORDER BY at, id`, id, facilityID)
	if err != nil {
		return nil, fmt.Errorf("moves: %w", err)
	}
	defer rows.Close()
	out := []domain.Move{}
	for rows.Next() {
		var m domain.Move
		if err := rows.Scan(&m.From, &m.To, &m.Reason, &m.At, &m.By); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Get returns one admission with its moves.
func (s *Postgres) Get(ctx context.Context, facilityID, id string) (domain.Admission, error) {
	a, err := scanAdm(s.pool.QueryRow(ctx, `SELECT `+admCols+` FROM admissions WHERE id = $1::uuid AND facility_id = $2::uuid`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Admission{}, domain.ErrAdmissionNotFound
	}
	if err != nil {
		return domain.Admission{}, fmt.Errorf("get admission: %w", err)
	}
	if a.Moves, err = loadMoves(ctx, s.pool, facilityID, id); err != nil {
		return domain.Admission{}, err
	}
	return a, nil
}

// lockAdmission reads an admission row of the facility for update.
func lockAdmission(ctx context.Context, tx pgx.Tx, facilityID, id string) (domain.Admission, error) {
	a, err := scanAdm(tx.QueryRow(ctx, `SELECT `+admCols+` FROM admissions WHERE id = $1::uuid AND facility_id = $2::uuid FOR UPDATE`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Admission{}, domain.ErrAdmissionNotFound
	}
	if err != nil {
		return domain.Admission{}, fmt.Errorf("lock admission: %w", err)
	}
	return a, nil
}

// lockAdmitted is lockAdmission that also requires the stay to be active.
func lockAdmitted(ctx context.Context, tx pgx.Tx, facilityID, id string) (domain.Admission, error) {
	a, err := lockAdmission(ctx, tx, facilityID, id)
	if err != nil {
		return a, err
	}
	if a.Status != domain.Admitted {
		return a, domain.ErrNotAdmitted
	}
	return a, nil
}

func addEvent(ctx context.Context, tx pgx.Tx, facilityID, id, by, text string, at time.Time) error {
	if _, err := tx.Exec(ctx, `INSERT INTO admission_events (facility_id, admission_id, at, by_name, text) VALUES ($1::uuid, $2::uuid, $3, $4, $5)`, facilityID, id, at, by, text); err != nil {
		return fmt.Errorf("add event: %w", err)
	}
	return nil
}

// facilityLock serialises admissions and transfers of one facility so the bed and capacity rules cannot race.
func facilityLock(ctx context.Context, tx pgx.Tx, facilityID string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('inpatient:' || $1, 0))`, facilityID); err != nil {
		return fmt.Errorf("facility lock: %w", err)
	}
	return nil
}

// checkBedFree locks a bed of the facility and returns its name and ward, or the error that says why it cannot take a patient.
func checkBedFree(ctx context.Context, tx pgx.Tx, facilityID, bedID string) (name, ward string, err error) {
	var status string
	err = tx.QueryRow(ctx, `SELECT name, ward, status FROM beds WHERE id = $1::uuid AND facility_id = $2::uuid FOR UPDATE`, bedID, facilityID).Scan(&name, &ward, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", domain.ErrBedNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("lock bed: %w", err)
	}
	switch status {
	case domain.StatusOccupied:
		var number string
		_ = tx.QueryRow(ctx, `SELECT number FROM admissions WHERE facility_id = $1::uuid AND bed_id = $2::uuid AND status = 'admitted'`, facilityID, bedID).Scan(&number)
		return "", "", &domain.BedOccupiedError{Admission: number}
	case domain.StatusCleaning:
		return "", "", domain.ErrBedCleaning
	case domain.StatusOutOfService:
		return "", "", domain.ErrBedOutOfService
	}
	return name, ward, nil
}

func uniqueViolation(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return pg.ConstraintName
	}
	return ""
}

// Admit creates the admission under the facility lock.
func (s *Postgres) Admit(ctx context.Context, facilityID string, r domain.AdmitRecord) (domain.Admission, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Admission{}, fmt.Errorf("admit: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := admitTx(ctx, tx, facilityID, r)
	if err != nil {
		return domain.Admission{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Admission{}, fmt.Errorf("commit admission: %w", err)
	}
	return a, nil
}

// admitTx runs the admission rules and inserts the stay inside tx: the facility lock, the bed, the capacity, one active stay per patient.
func admitTx(ctx context.Context, tx pgx.Tx, facilityID string, r domain.AdmitRecord) (domain.Admission, error) {
	if err := facilityLock(ctx, tx, facilityID); err != nil {
		return domain.Admission{}, err
	}
	bedName, ward, err := checkBedFree(ctx, tx, facilityID, r.BedID)
	if err != nil {
		return domain.Admission{}, err
	}
	var active int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM admissions WHERE facility_id = $1::uuid AND status = 'admitted'`, facilityID).Scan(&active); err != nil {
		return domain.Admission{}, fmt.Errorf("count active: %w", err)
	}
	if active >= r.MaxActive {
		return domain.Admission{}, domain.ErrAllBedsInUse
	}
	if r.PatientID != "" {
		var dup bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM admissions WHERE facility_id = $1::uuid AND patient_id = $2::uuid AND status = 'admitted')`, facilityID, r.PatientID).Scan(&dup); err != nil {
			return domain.Admission{}, fmt.Errorf("check admitted: %w", err)
		}
		if dup {
			return domain.Admission{}, domain.ErrAlreadyAdmitted
		}
	}
	var seq int64
	if err := tx.QueryRow(ctx, `INSERT INTO admission_counters (facility_id, year, last_seq) VALUES ($1::uuid, $2, 1)
		ON CONFLICT (facility_id, year) DO UPDATE SET last_seq = admission_counters.last_seq + 1 RETURNING last_seq`, facilityID, r.Year).Scan(&seq); err != nil {
		return domain.Admission{}, fmt.Errorf("counter: %w", err)
	}
	number := fmt.Sprintf("RI-%02d-%03d", r.Year%100, seq)
	a, err := scanAdm(tx.QueryRow(ctx, `INSERT INTO admissions (facility_id, number, patient_id, name, age_label, sex, admitted_at, source, source_ref, diagnosis,
			doctor_user_id, doctor_name, bed_id, bed_name, bed_ward, admitted_by, admitted_by_name, bpjs)
		VALUES ($1::uuid, $2, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8, NULLIF($9, '')::uuid, $10, $11::uuid, $12, $13::uuid, $14, $15, NULLIF($16, '')::uuid, $17, $18)
		RETURNING `+admCols, facilityID, number, r.PatientID, r.Name, r.Age, r.Sex, r.Now, r.Source, r.SourceRef, r.Diagnosis,
		r.DoctorID, r.DoctorName, r.BedID, bedName, ward, r.ByID, r.ByName, r.BPJS))
	if err != nil {
		switch c := uniqueViolation(err); {
		case strings.Contains(c, "active_patient"):
			return domain.Admission{}, domain.ErrAlreadyAdmitted
		case strings.Contains(c, "active_bed"):
			return domain.Admission{}, &domain.BedOccupiedError{}
		}
		return domain.Admission{}, fmt.Errorf("insert admission: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE beds SET status = 'occupied', reason = NULL, status_since = $3 WHERE id = $1::uuid AND facility_id = $2::uuid`, r.BedID, facilityID, r.Now); err != nil {
		return domain.Admission{}, fmt.Errorf("occupy bed: %w", err)
	}
	if err := addEvent(ctx, tx, facilityID, a.ID, r.ByName, "Admitted to bed "+bedName+".", r.Now); err != nil {
		return domain.Admission{}, err
	}
	return a, nil
}

func encodeCursor(t time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(t.UnixMicro(), 10) + "|" + id))
}

func decodeCursor(c string) (time.Time, string, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", domain.ErrInvalidCursor
	}
	us, id, ok := strings.Cut(string(b), "|")
	n, perr := strconv.ParseInt(us, 10, 64)
	if !ok || perr != nil || id == "" {
		return time.Time{}, "", domain.ErrInvalidCursor
	}
	return time.UnixMicro(n).UTC(), id, nil
}

// List returns a page of admissions, newest first. The moves are not loaded.
func (s *Postgres) List(ctx context.Context, facilityID string, f domain.ListFilter) ([]domain.Admission, string, error) {
	var curAt *time.Time
	var curID *string
	if f.Cursor != "" {
		t, id, err := decodeCursor(f.Cursor)
		if err != nil {
			return nil, "", err
		}
		curAt, curID = &t, &id
	}
	q := strings.TrimSpace(f.Q)
	rows, err := s.pool.Query(ctx, `SELECT `+admCols+` FROM admissions
		WHERE facility_id = $1::uuid AND status = $2
		  AND ($3 = '' OR patient_id = NULLIF($3, '')::uuid)
		  AND ($4 = '' OR bed_ward = $4)
		  AND ($5 = '' OR name ILIKE '%' || $5 || '%' OR number ILIKE '%' || $5 || '%')
		  AND ($6::timestamptz IS NULL OR admitted_at >= $6)
		  AND ($7::timestamptz IS NULL OR admitted_at < $7)
		  AND ($8::timestamptz IS NULL OR (admitted_at, id) < ($8, $9::uuid))
		ORDER BY admitted_at DESC, id DESC LIMIT $10`,
		facilityID, f.Status, f.PatientID, f.Ward, escapeLike(q), f.From, f.To, curAt, curID, f.Limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("list admissions: %w", err)
	}
	defer rows.Close()
	var out []domain.Admission
	for rows.Next() {
		a, err := scanAdm(rows)
		if err != nil {
			return nil, "", fmt.Errorf("scan admission: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > f.Limit {
		out = out[:f.Limit]
		last := out[len(out)-1]
		next = encodeCursor(last.AdmittedAt, last.ID)
	}
	if out == nil {
		out = []domain.Admission{}
	}
	return out, next, nil
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// Transfer moves an admitted patient to a free bed; the old bed goes to cleaning.
func (s *Postgres) Transfer(ctx context.Context, facilityID, id, toBedID, reason, byID, byName string, now time.Time) (domain.Admission, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Admission{}, fmt.Errorf("transfer: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := facilityLock(ctx, tx, facilityID); err != nil {
		return domain.Admission{}, err
	}
	cur, err := lockAdmitted(ctx, tx, facilityID, id)
	if err != nil {
		return domain.Admission{}, err
	}
	if cur.BedID == toBedID {
		return domain.Admission{}, domain.ErrSameBed
	}
	name, ward, err := checkBedFree(ctx, tx, facilityID, toBedID)
	if err != nil {
		return domain.Admission{}, err
	}
	if cur.BedID != "" {
		if _, err := tx.Exec(ctx, `UPDATE beds SET status = 'cleaning', reason = NULL, status_since = $3 WHERE id = $1::uuid AND facility_id = $2::uuid`, cur.BedID, facilityID, now); err != nil {
			return domain.Admission{}, fmt.Errorf("release bed: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE beds SET status = 'occupied', status_since = $3 WHERE id = $1::uuid AND facility_id = $2::uuid`, toBedID, facilityID, now); err != nil {
		return domain.Admission{}, fmt.Errorf("occupy bed: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE admissions SET bed_id = $3::uuid, bed_name = $4, bed_ward = $5 WHERE id = $1::uuid AND facility_id = $2::uuid`, id, facilityID, toBedID, name, ward); err != nil {
		return domain.Admission{}, fmt.Errorf("move admission: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO admission_moves (facility_id, admission_id, from_bed, to_bed, reason, at, by_user, by_name) VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, NULLIF($7, '')::uuid, $8)`,
		facilityID, id, cur.BedName, name, reason, now, byID, byName); err != nil {
		return domain.Admission{}, fmt.Errorf("record move: %w", err)
	}
	if err := addEvent(ctx, tx, facilityID, id, byName, "Moved from "+cur.BedName+" to "+name+".", now); err != nil {
		return domain.Admission{}, err
	}
	out, err := scanAdm(tx.QueryRow(ctx, `SELECT `+admCols+` FROM admissions WHERE id = $1::uuid AND facility_id = $2::uuid`, id, facilityID))
	if err != nil {
		return domain.Admission{}, fmt.Errorf("reread admission: %w", err)
	}
	if out.Moves, err = loadMoves(ctx, tx, facilityID, id); err != nil {
		return domain.Admission{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Admission{}, fmt.Errorf("commit transfer: %w", err)
	}
	return out, nil
}

// Update changes the doctor, diagnosis, SEP number or BPJS package.
func (s *Postgres) Update(ctx context.Context, facilityID, id string, p domain.Patch) (domain.Admission, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Admission{}, fmt.Errorf("update admission: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cur, err := lockAdmission(ctx, tx, facilityID, id)
	if err != nil {
		return domain.Admission{}, err
	}
	if cur.Status != domain.Admitted && (p.DoctorID != nil || p.Diagnosis != nil) {
		return domain.Admission{}, domain.ErrNotAdmitted
	}
	if p.DoctorID != nil {
		cur.DoctorID, cur.DoctorName = *p.DoctorID, p.DoctorName
	}
	if p.Diagnosis != nil {
		cur.Diagnosis = *p.Diagnosis
	}
	if p.SEPSet {
		cur.SEP = *p.SEP
	}
	if p.PackageSet {
		cur.BPJSPackage = p.BPJSPackage
	}
	if _, err := tx.Exec(ctx, `UPDATE admissions SET doctor_user_id = NULLIF($3, '')::uuid, doctor_name = $4, diagnosis = $5, sep = NULLIF($6, ''), bpjs_package = $7 WHERE id = $1::uuid AND facility_id = $2::uuid`,
		id, facilityID, cur.DoctorID, cur.DoctorName, cur.Diagnosis, cur.SEP, cur.BPJSPackage); err != nil {
		return domain.Admission{}, fmt.Errorf("update admission: %w", err)
	}
	if cur.Moves, err = loadMoves(ctx, tx, facilityID, id); err != nil {
		return domain.Admission{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Admission{}, fmt.Errorf("commit update: %w", err)
	}
	return cur, nil
}

// ---- chart ----

const vitalCols = `id::text, at, COALESCE(by_user::text, ''), by_name, temp::float8, hr, rr, spo2, bp_sys, bp_dia, gcs, COALESCE(note, '')`

func scanVital(r pgx.Row) (domain.Vital, error) {
	var v domain.Vital
	err := r.Scan(&v.ID, &v.At, &v.ByID, &v.ByName, &v.Temp, &v.HR, &v.RR, &v.SpO2, &v.BPSys, &v.BPDia, &v.GCS, &v.Note)
	return v, err
}

const orderCols = `id::text, kind, label, COALESCE(detail, ''), at, by_name, done_at, COALESCE(done_by_name, ''), COALESCE(result, ''), stopped_at, COALESCE(stopped_by_name, '')`

func scanOrder(r pgx.Row) (domain.Order, error) {
	var o domain.Order
	err := r.Scan(&o.ID, &o.Kind, &o.Label, &o.Detail, &o.At, &o.By, &o.DoneAt, &o.DoneBy, &o.Result, &o.StoppedAt, &o.StoppedBy)
	return o, err
}

const roundCols = `id::text, to_char(date, 'YYYY-MM-DD'), day, started_at, by_name, s, o, a, p, orders, status, signed_at`

func scanRound(r pgx.Row) (domain.Round, error) {
	var x domain.Round
	err := r.Scan(&x.ID, &x.Date, &x.Day, &x.StartedAt, &x.By, &x.S, &x.O, &x.A, &x.P, &x.Orders, &x.Status, &x.SignedAt)
	if x.Orders == nil {
		x.Orders = []string{}
	}
	x.Addenda = []domain.Addendum{}
	return x, err
}

func collect[T any](rows pgx.Rows, scan func(pgx.Row) (T, error)) ([]T, error) {
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Chart returns everything recorded for the admission, oldest first.
func (s *Postgres) Chart(ctx context.Context, facilityID, id string) (domain.Chart, error) {
	var c domain.Chart
	rows, err := s.pool.Query(ctx, `SELECT `+vitalCols+` FROM admission_vitals WHERE admission_id = $1::uuid AND facility_id = $2::uuid ORDER BY at, id`, id, facilityID)
	if err != nil {
		return c, fmt.Errorf("vitals: %w", err)
	}
	if c.Vitals, err = collect(rows, scanVital); err != nil {
		return c, fmt.Errorf("vitals: %w", err)
	}
	if rows, err = s.pool.Query(ctx, `SELECT at, by_name, text FROM admission_events WHERE admission_id = $1::uuid AND facility_id = $2::uuid ORDER BY at, id`, id, facilityID); err != nil {
		return c, fmt.Errorf("events: %w", err)
	}
	if c.Events, err = collect(rows, func(r pgx.Row) (domain.Event, error) {
		var e domain.Event
		return e, r.Scan(&e.At, &e.By, &e.Text)
	}); err != nil {
		return c, fmt.Errorf("events: %w", err)
	}
	if rows, err = s.pool.Query(ctx, `SELECT `+orderCols+` FROM admission_orders WHERE admission_id = $1::uuid AND facility_id = $2::uuid ORDER BY at, id`, id, facilityID); err != nil {
		return c, fmt.Errorf("orders: %w", err)
	}
	if c.Orders, err = collect(rows, scanOrder); err != nil {
		return c, fmt.Errorf("orders: %w", err)
	}
	if rows, err = s.pool.Query(ctx, `SELECT `+roundCols+` FROM admission_rounds WHERE admission_id = $1::uuid AND facility_id = $2::uuid ORDER BY date`, id, facilityID); err != nil {
		return c, fmt.Errorf("rounds: %w", err)
	}
	if c.Rounds, err = collect(rows, scanRound); err != nil {
		return c, fmt.Errorf("rounds: %w", err)
	}
	for i := range c.Rounds {
		if rows, err = s.pool.Query(ctx, `SELECT at, by_name, text FROM round_addenda WHERE round_id = $1::uuid AND facility_id = $2::uuid ORDER BY at, id`, c.Rounds[i].ID, facilityID); err != nil {
			return c, fmt.Errorf("addenda: %w", err)
		}
		if c.Rounds[i].Addenda, err = collect(rows, func(r pgx.Row) (domain.Addendum, error) {
			var a domain.Addendum
			return a, r.Scan(&a.At, &a.By, &a.Text)
		}); err != nil {
			return c, fmt.Errorf("addenda: %w", err)
		}
	}
	return c, nil
}

// Vitals pages the readings, oldest first.
func (s *Postgres) Vitals(ctx context.Context, facilityID, id string, limit int, cursor string) ([]domain.Vital, string, error) {
	var curAt *time.Time
	var curID *string
	if cursor != "" {
		t, vid, err := decodeCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		curAt, curID = &t, &vid
	}
	rows, err := s.pool.Query(ctx, `SELECT `+vitalCols+` FROM admission_vitals WHERE admission_id = $1::uuid AND facility_id = $2::uuid
		AND ($3::timestamptz IS NULL OR (at, id) > ($3, $4::uuid)) ORDER BY at, id LIMIT $5`, id, facilityID, curAt, curID, limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("vitals: %w", err)
	}
	out, err := collect(rows, scanVital)
	if err != nil {
		return nil, "", fmt.Errorf("vitals: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = encodeCursor(out[limit-1].At, out[limit-1].ID)
	}
	return out, next, nil
}

// AddVitals records a reading and its timeline event.
func (s *Postgres) AddVitals(ctx context.Context, facilityID, id, byID, byName string, in domain.VitalInput, now time.Time) (domain.Vital, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Vital{}, fmt.Errorf("add vitals: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, id); err != nil {
		return domain.Vital{}, err
	}
	v, err := scanVital(tx.QueryRow(ctx, `INSERT INTO admission_vitals (facility_id, admission_id, at, by_user, by_name, temp, hr, rr, spo2, bp_sys, bp_dia, gcs, note)
		VALUES ($1::uuid, $2::uuid, $3, NULLIF($4, '')::uuid, $5, $6, $7, $8, $9, $10, $11, $12, NULLIF($13, '')) RETURNING `+vitalCols,
		facilityID, id, now, byID, byName, in.Temp, in.HR, in.RR, in.SpO2, in.BPSys, in.BPDia, in.GCS, in.Note))
	if err != nil {
		return domain.Vital{}, fmt.Errorf("insert vitals: %w", err)
	}
	if err := addEvent(ctx, tx, facilityID, id, byName, in.EventText(), now); err != nil {
		return domain.Vital{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Vital{}, fmt.Errorf("commit vitals: %w", err)
	}
	return v, nil
}

// AddNote appends a free-text event.
func (s *Postgres) AddNote(ctx context.Context, facilityID, id, byName, text string, now time.Time) (domain.Event, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Event{}, fmt.Errorf("add note: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, id); err != nil {
		return domain.Event{}, err
	}
	if err := addEvent(ctx, tx, facilityID, id, byName, text, now); err != nil {
		return domain.Event{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Event{}, fmt.Errorf("commit note: %w", err)
	}
	return domain.Event{At: now, By: byName, Text: text}, nil
}

func insertOrder(ctx context.Context, tx pgx.Tx, facilityID, id, byID, byName, kind, label, detail string, now time.Time) (domain.Order, error) {
	o, err := scanOrder(tx.QueryRow(ctx, `INSERT INTO admission_orders (facility_id, admission_id, kind, label, detail, at, by_user, by_name)
		VALUES ($1::uuid, $2::uuid, $3, $4, NULLIF($5, ''), $6, NULLIF($7, '')::uuid, $8) RETURNING `+orderCols, facilityID, id, kind, label, detail, now, byID, byName))
	if err != nil {
		return o, fmt.Errorf("insert order: %w", err)
	}
	return o, addEvent(ctx, tx, facilityID, id, byName, "Order: "+label+".", now)
}

// AddOrder adds a non-medication order.
func (s *Postgres) AddOrder(ctx context.Context, facilityID, id, byID, byName, kind, label, detail string, now time.Time) (domain.Order, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Order{}, fmt.Errorf("add order: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, id); err != nil {
		return domain.Order{}, err
	}
	o, err := insertOrder(ctx, tx, facilityID, id, byID, byName, kind, label, detail, now)
	if err != nil {
		return domain.Order{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Order{}, fmt.Errorf("commit order: %w", err)
	}
	return o, nil
}

func (s *Postgres) closeOrder(ctx context.Context, facilityID, id, orderID, byName, result string, stop bool, now time.Time) (domain.Order, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Order{}, fmt.Errorf("close order: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, id); err != nil {
		return domain.Order{}, err
	}
	o, err := scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM admission_orders WHERE id = $1::uuid AND admission_id = $2::uuid AND facility_id = $3::uuid FOR UPDATE`, orderID, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Order{}, domain.ErrOrderNotFound
	}
	if err != nil {
		return domain.Order{}, fmt.Errorf("read order: %w", err)
	}
	if o.DoneAt != nil || o.StoppedAt != nil {
		return domain.Order{}, domain.ErrOrderClosed
	}
	verb := "done"
	if stop {
		verb = "stopped"
		o.StoppedAt, o.StoppedBy = &now, byName
		_, err = tx.Exec(ctx, `UPDATE admission_orders SET stopped_at = $2, stopped_by_name = $3 WHERE id = $1::uuid`, orderID, now, byName)
	} else {
		o.DoneAt, o.DoneBy, o.Result = &now, byName, result
		_, err = tx.Exec(ctx, `UPDATE admission_orders SET done_at = $2, done_by_name = $3, result = NULLIF($4, '') WHERE id = $1::uuid`, orderID, now, byName, result)
	}
	if err != nil {
		return domain.Order{}, fmt.Errorf("update order: %w", err)
	}
	if err := addEvent(ctx, tx, facilityID, id, byName, "Order "+verb+": "+o.Label+".", now); err != nil {
		return domain.Order{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Order{}, fmt.Errorf("commit order: %w", err)
	}
	return o, nil
}

// CompleteOrder marks an order done.
func (s *Postgres) CompleteOrder(ctx context.Context, facilityID, id, orderID, byName, result string, now time.Time) (domain.Order, error) {
	return s.closeOrder(ctx, facilityID, id, orderID, byName, result, false, now)
}

// StopOrder stops an order.
func (s *Postgres) StopOrder(ctx context.Context, facilityID, id, orderID, byName string, now time.Time) (domain.Order, error) {
	return s.closeOrder(ctx, facilityID, id, orderID, byName, "", true, now)
}

// upsertRound writes the round of the date, refusing a signed one. sign also marks it signed.
func upsertRound(ctx context.Context, tx pgx.Tx, facilityID, id, byID, byName, date string, day int, in domain.RoundInput, sign bool, now time.Time) (domain.Round, error) {
	var status string
	err := tx.QueryRow(ctx, `SELECT status FROM admission_rounds WHERE admission_id = $1::uuid AND facility_id = $2::uuid AND date = $3::date FOR UPDATE`, id, facilityID, date).Scan(&status)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return domain.Round{}, fmt.Errorf("read round: %w", err)
	}
	if exists && status == "signed" {
		return domain.Round{}, domain.ErrRoundSigned
	}
	orders := in.Orders
	if orders == nil {
		orders = []string{}
	}
	var signedAt *time.Time
	st := "draft"
	if sign {
		signedAt, st = &now, "signed"
	}
	var r domain.Round
	if exists {
		r, err = scanRound(tx.QueryRow(ctx, `UPDATE admission_rounds SET s = $4, o = $5, a = $6, p = $7, orders = $8, status = $9, signed_at = $10, day = $11, by_user = NULLIF($12, '')::uuid, by_name = $13
			WHERE admission_id = $1::uuid AND facility_id = $2::uuid AND date = $3::date RETURNING `+roundCols,
			id, facilityID, date, in.S, in.O, in.A, in.P, orders, st, signedAt, day, byID, byName))
	} else {
		r, err = scanRound(tx.QueryRow(ctx, `INSERT INTO admission_rounds (facility_id, admission_id, date, day, started_at, by_user, by_name, s, o, a, p, orders, status, signed_at)
			VALUES ($1::uuid, $2::uuid, $3::date, $4, $5, NULLIF($6, '')::uuid, $7, $8, $9, $10, $11, $12, $13, $14) RETURNING `+roundCols,
			facilityID, id, date, day, now, byID, byName, in.S, in.O, in.A, in.P, orders, st, signedAt))
	}
	if err != nil {
		return domain.Round{}, fmt.Errorf("write round: %w", err)
	}
	return r, nil
}

// SaveRound saves today's round as a draft.
func (s *Postgres) SaveRound(ctx context.Context, facilityID, id, byID, byName, date string, day int, in domain.RoundInput, now time.Time) (domain.Round, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Round{}, fmt.Errorf("save round: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, id); err != nil {
		return domain.Round{}, err
	}
	r, err := upsertRound(ctx, tx, facilityID, id, byID, byName, date, day, in, false, now)
	if err != nil {
		return domain.Round{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Round{}, fmt.Errorf("commit round: %w", err)
	}
	return r, nil
}

// SignRound saves and signs today's round with its side effects in one transaction.
func (s *Postgres) SignRound(ctx context.Context, facilityID, id, byID, byName, date string, day int, in domain.RoundInput, now time.Time) (domain.Round, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Round{}, fmt.Errorf("sign round: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, id); err != nil {
		return domain.Round{}, err
	}
	r, err := upsertRound(ctx, tx, facilityID, id, byID, byName, date, day, in, true, now)
	if err != nil {
		return domain.Round{}, err
	}
	if err := addEvent(ctx, tx, facilityID, id, byName, fmt.Sprintf("Round signed, day %d: %s", day, in.A), now); err != nil {
		return domain.Round{}, err
	}
	for _, code := range in.Orders {
		if err := addEvent(ctx, tx, facilityID, id, byName, "Round order: "+domain.RoundOrders[code]+".", now); err != nil {
			return domain.Round{}, err
		}
		switch code {
		case "discharge_today":
			if _, err := tx.Exec(ctx, `UPDATE admissions SET discharge_today = true WHERE id = $1::uuid AND facility_id = $2::uuid`, id, facilityID); err != nil {
				return domain.Round{}, fmt.Errorf("flag discharge today: %w", err)
			}
		case "repeat_cbc_tomorrow":
			if _, err := insertOrder(ctx, tx, facilityID, id, byID, byName, domain.OrderInvestigation, "Complete blood count", "Repeat tomorrow morning.", now); err != nil {
				return domain.Round{}, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Round{}, fmt.Errorf("commit round: %w", err)
	}
	return r, nil
}

// AddAddendum adds a note to a signed round (allowed after discharge too).
func (s *Postgres) AddAddendum(ctx context.Context, facilityID, id, roundID, byName, text string, now time.Time) (domain.Addendum, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Addendum{}, fmt.Errorf("add addendum: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmission(ctx, tx, facilityID, id); err != nil {
		return domain.Addendum{}, err
	}
	var status, date string
	err = tx.QueryRow(ctx, `SELECT status, to_char(date, 'YYYY-MM-DD') FROM admission_rounds WHERE id = $1::uuid AND admission_id = $2::uuid AND facility_id = $3::uuid FOR UPDATE`, roundID, id, facilityID).Scan(&status, &date)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Addendum{}, domain.ErrRoundNotFound
	}
	if err != nil {
		return domain.Addendum{}, fmt.Errorf("read round: %w", err)
	}
	if status != "signed" {
		return domain.Addendum{}, domain.ErrRoundNotSigned
	}
	if _, err := tx.Exec(ctx, `INSERT INTO round_addenda (facility_id, round_id, at, by_name, text) VALUES ($1::uuid, $2::uuid, $3, $4, $5)`, facilityID, roundID, now, byName, text); err != nil {
		return domain.Addendum{}, fmt.Errorf("insert addendum: %w", err)
	}
	if err := addEvent(ctx, tx, facilityID, id, byName, "Addendum added to the round of "+date+".", now); err != nil {
		return domain.Addendum{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Addendum{}, fmt.Errorf("commit addendum: %w", err)
	}
	return domain.Addendum{At: now, By: byName, Text: text}, nil
}

// SetEatingWalking ticks or unticks the manual discharge criterion.
func (s *Postgres) SetEatingWalking(ctx context.Context, facilityID, id, byName string, on bool, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("eating walking: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE admissions SET eating_walking = $3 WHERE id = $1::uuid AND facility_id = $2::uuid`, id, facilityID, on); err != nil {
		return fmt.Errorf("update admission: %w", err)
	}
	text := "Eating and walking ticked."
	if !on {
		text = "Eating and walking unticked."
	}
	if err := addEvent(ctx, tx, facilityID, id, byName, text, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Stays returns the active stays keyed by bed id (domain.Occupants).
func (s *Postgres) Stays(ctx context.Context, facilityID string) (map[string]domain.Stay, error) {
	rows, err := s.pool.Query(ctx, `SELECT bed_id::text, id::text, number, name, age_label, sex, diagnosis, doctor_name, admitted_at FROM admissions
		WHERE facility_id = $1::uuid AND status = 'admitted' AND bed_id IS NOT NULL`, facilityID)
	if err != nil {
		return nil, fmt.Errorf("stays: %w", err)
	}
	defer rows.Close()
	out := map[string]domain.Stay{}
	for rows.Next() {
		var bed string
		var st domain.Stay
		if err := rows.Scan(&bed, &st.ID, &st.Number, &st.PatientName, &st.Age, &st.Sex, &st.Diagnosis, &st.DoctorName, &st.AdmittedAt); err != nil {
			return nil, err
		}
		out[bed] = st
	}
	return out, rows.Err()
}

// AdmittedSince counts the admissions at or after t (domain.Occupants).
func (s *Postgres) AdmittedSince(ctx context.Context, facilityID string, t time.Time) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM admissions WHERE facility_id = $1::uuid AND admitted_at >= $2`, facilityID, t).Scan(&n); err != nil {
		return 0, fmt.Errorf("admitted since: %w", err)
	}
	return n, nil
}

// Flow counts admissions and discharges per local date of the zone tz in [from, to). Facility-scoped; counts only, no patient data.
func (s *Postgres) Flow(ctx context.Context, facilityID string, from, to time.Time, tz string) ([]domain.FlowDay, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT d, sum(adm)::int, sum(dis)::int FROM (
			SELECT to_char(admitted_at AT TIME ZONE $4, 'YYYY-MM-DD') AS d, 1 AS adm, 0 AS dis FROM admissions
			 WHERE facility_id = $1::uuid AND admitted_at >= $2 AND admitted_at < $3
			UNION ALL
			SELECT to_char(discharged_at AT TIME ZONE $4, 'YYYY-MM-DD'), 0, 1 FROM admissions
			 WHERE facility_id = $1::uuid AND discharged_at >= $2 AND discharged_at < $3
		) x GROUP BY d ORDER BY d`, facilityID, from, to, tz)
	if err != nil {
		return nil, fmt.Errorf("admission flow: %w", err)
	}
	defer rows.Close()
	var out []domain.FlowDay
	for rows.Next() {
		var d domain.FlowDay
		if err := rows.Scan(&d.Date, &d.Admitted, &d.Discharged); err != nil {
			return nil, fmt.Errorf("scan admission flow: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
