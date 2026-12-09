// Package store is the PostgreSQL implementation of the records module's ports. Every tenant query filters by
// facility_id: that is the tenant boundary. The one exception is icd10_codes, the global public ICD-10 catalog.
//
// Transactions only ever use their own connection: anything that needs the pool (re-reading the saved row) happens
// after the transaction has ended, because a transaction holds one connection and asking the pool for a second one
// meanwhile deadlocks a small pool under concurrency.
package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// Postgres implements the records ports on a pgx pool.
type Postgres struct{ pool *pgxpool.Pool }

var (
	_ domain.VitalsStore    = (*Postgres)(nil)
	_ domain.DiagnosisStore = (*Postgres)(nil)
	_ domain.Icd10Store     = (*Postgres)(nil)
)

// New returns a Postgres-backed store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const (
	pgUniqueViolation     = "23505"
	pgForeignKeyViolation = "23503"
	primaryIndex          = "diagnoses_primary_visit_uidx"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const dateFmt = "YYYY-MM-DD"

// --- vitals ---

// visitDate is the facility-local day of the visit.
const visitDate = `to_char(a.starts_at AT TIME ZONE f.timezone, '` + dateFmt + `')`

const vitalsFrom = `
	FROM visit_vitals v
	JOIN appointments a ON a.id = v.appointment_id AND a.facility_id = v.facility_id
	JOIN facilities f ON f.id = v.facility_id
	LEFT JOIN users u ON u.id = v.measured_by`

const vitalsCols = `v.appointment_id::text, v.patient_id::text, ` + visitDate + `, v.weight_kg::float8, v.height_cm::float8,
	v.temp_c::float8, v.hr_bpm::int, v.spo2_pct::int, v.bp_sys::int, v.bp_dia::int, v.measured_at,
	COALESCE(v.measured_by::text, ''), COALESCE(u.full_name, '')`

func scanVitals(row pgx.Row) (domain.Vitals, error) {
	var v domain.Vitals
	err := row.Scan(&v.VisitID, &v.PatientID, &v.Date, &v.WeightKg, &v.HeightCm, &v.TempC, &v.HRBpm, &v.SpO2Pct,
		&v.BPSys, &v.BPDia, &v.MeasuredAt, &v.MeasuredBy.ID, &v.MeasuredBy.FullName)
	v.MeasuredAt = v.MeasuredAt.UTC()
	return v, err
}

// SaveVitals inserts the visit's set, or (when one exists) copies it to visit_vitals_history and replaces it, in one
// transaction. Two simultaneous first saves are safe: ON CONFLICT turns the loser into a replacement.
func (s *Postgres) SaveVitals(ctx context.Context, facilityID, visitID, patientID, actorID string, v domain.Vitals, at time.Time) (domain.Vitals, bool, error) {
	if !uuidRe.MatchString(visitID) || !uuidRe.MatchString(patientID) {
		return domain.Vitals{}, false, domain.ErrNotFound
	}
	created, err := s.saveVitalsTx(ctx, facilityID, visitID, patientID, actorID, v, at)
	if err != nil {
		return domain.Vitals{}, false, err
	}
	saved, err := s.VisitVitals(ctx, facilityID, visitID) // after the transaction: it uses the pool
	if err != nil {
		return domain.Vitals{}, false, err
	}
	return saved, created, nil
}

func (s *Postgres) saveVitalsTx(ctx context.Context, facilityID, visitID, patientID, actorID string, v domain.Vitals, at time.Time) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	args := []any{facilityID, visitID, patientID, v.WeightKg, v.HeightCm, v.TempC, v.HRBpm, v.SpO2Pct, v.BPSys, v.BPDia, nullUUID(actorID), at}
	// The EXISTS guard keeps the row inside the facility and on the visit's own patient even if a caller passes
	// ids that do not belong together; a conflict (a set already exists) returns no row either.
	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO visit_vitals (facility_id, appointment_id, patient_id, weight_kg, height_cm, temp_c, hr_bpm, spo2_pct,
			bp_sys, bp_dia, measured_by, measured_at, updated_at)
		SELECT $1::uuid, $2::uuid, $3::uuid, $4::numeric, $5::numeric, $6::numeric, $7::smallint, $8::smallint, $9::smallint,
			$10::smallint, $11::uuid, $12::timestamptz, $12::timestamptz
		WHERE EXISTS (SELECT 1 FROM appointments WHERE id = $2 AND facility_id = $1 AND patient_id = $3)
		ON CONFLICT (appointment_id) DO NOTHING
		RETURNING id::text`, args...).Scan(&id)
	created := err == nil
	switch {
	case err == nil:
	case errors.Is(err, pgx.ErrNoRows):
		// A set exists: lock it, keep it in the history, then replace it.
		tag, herr := tx.Exec(ctx, `
			WITH old AS (SELECT * FROM visit_vitals WHERE facility_id = $1 AND appointment_id = $2 FOR UPDATE)
			INSERT INTO visit_vitals_history (facility_id, appointment_id, patient_id, weight_kg, height_cm, temp_c, hr_bpm,
				spo2_pct, bp_sys, bp_dia, measured_by, measured_at, replaced_by, replaced_at)
			SELECT facility_id, appointment_id, patient_id, weight_kg, height_cm, temp_c, hr_bpm, spo2_pct, bp_sys, bp_dia,
				measured_by, measured_at, $3, $4 FROM old`, facilityID, visitID, nullUUID(actorID), at)
		if herr != nil {
			return false, fmt.Errorf("copy vitals to history: %w", herr)
		}
		if tag.RowsAffected() == 0 {
			return false, domain.ErrNotFound // the set belongs to another facility
		}
		if _, uerr := tx.Exec(ctx, `
			UPDATE visit_vitals SET weight_kg = $4, height_cm = $5, temp_c = $6, hr_bpm = $7, spo2_pct = $8, bp_sys = $9,
				bp_dia = $10, measured_by = $11, measured_at = $12, updated_at = $12
			WHERE facility_id = $1 AND appointment_id = $2 AND patient_id = $3`, args...); uerr != nil {
			return false, fmt.Errorf("replace vitals: %w", uerr)
		}
	default:
		if isFKViolation(err) {
			return false, domain.ErrNotFound
		}
		return false, fmt.Errorf("insert vitals: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return created, nil
}

// VisitVitals returns the set of a visit.
func (s *Postgres) VisitVitals(ctx context.Context, facilityID, visitID string) (domain.Vitals, error) {
	if !uuidRe.MatchString(visitID) {
		return domain.Vitals{}, domain.ErrNotFound
	}
	v, err := scanVitals(s.pool.QueryRow(ctx, `SELECT `+vitalsCols+vitalsFrom+` WHERE v.facility_id = $1 AND v.appointment_id = $2`, facilityID, visitID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Vitals{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Vitals{}, fmt.Errorf("get vitals: %w", err)
	}
	return v, nil
}

// PatientVitals returns up to f.Limit+1 sets, newest first.
func (s *Postgres) PatientVitals(ctx context.Context, facilityID, patientID string, f domain.VitalsFilter) ([]domain.Vitals, error) {
	if !uuidRe.MatchString(patientID) {
		return nil, nil
	}
	q := `SELECT ` + vitalsCols + vitalsFrom + ` WHERE v.facility_id = $1 AND v.patient_id = $2`
	args := []any{facilityID, patientID}
	add := func(cond string, v any) {
		args = append(args, v)
		q += fmt.Sprintf(" AND "+cond, len(args))
	}
	if f.From != "" {
		add("(a.starts_at AT TIME ZONE f.timezone)::date >= $%d::date", f.From)
	}
	if f.To != "" {
		add("(a.starts_at AT TIME ZONE f.timezone)::date <= $%d::date", f.To)
	}
	if f.Cursor != nil {
		args = append(args, f.Cursor.At, f.Cursor.ID)
		q += fmt.Sprintf(" AND (v.measured_at, v.appointment_id) < ($%d, $%d::uuid)", len(args)-1, len(args))
	}
	args = append(args, f.Limit+1)
	q += fmt.Sprintf(" ORDER BY v.measured_at DESC, v.appointment_id DESC LIMIT $%d", len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list vitals: %w", err)
	}
	defer rows.Close()
	var out []domain.Vitals
	for rows.Next() {
		v, err := scanVitals(rows)
		if err != nil {
			return nil, fmt.Errorf("scan vitals: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// VitalsForVisits answers for many visits in one query.
func (s *Postgres) VitalsForVisits(ctx context.Context, facilityID string, visitIDs []string) (map[string]domain.Vitals, error) {
	ids := make([]string, 0, len(visitIDs))
	for _, id := range visitIDs {
		if uuidRe.MatchString(id) {
			ids = append(ids, id)
		}
	}
	out := make(map[string]domain.Vitals, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+vitalsCols+vitalsFrom+` WHERE v.facility_id = $1 AND v.appointment_id = ANY($2::uuid[])`, facilityID, ids)
	if err != nil {
		return nil, fmt.Errorf("vitals for visits: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		v, err := scanVitals(rows)
		if err != nil {
			return nil, fmt.Errorf("scan vitals: %w", err)
		}
		out[v.VisitID] = v
	}
	return out, rows.Err()
}

// --- diagnoses ---

const diagnosisCols = `d.id::text, d.patient_id::text, COALESCE(d.appointment_id::text, ''), COALESCE(d.code, ''), d.title, d.kind,
	d.status, d.note, to_char(d.since, '` + dateFmt + `'), COALESCE(to_char(d.resolved_on, '` + dateFmt + `'), ''),
	COALESCE(d.added_by::text, ''), COALESCE(u.full_name, ''), d.created_at, d.removed_at, COALESCE(d.removed_reason, '')`

const diagnosisFrom = ` FROM diagnoses d LEFT JOIN users u ON u.id = d.added_by`

func scanDiagnosis(row pgx.Row) (domain.Diagnosis, error) {
	var d domain.Diagnosis
	err := row.Scan(&d.ID, &d.PatientID, &d.VisitID, &d.Code, &d.Title, &d.Kind, &d.Status, &d.Note, &d.Since, &d.ResolvedOn,
		&d.AddedBy.ID, &d.AddedBy.FullName, &d.CreatedAt, &d.RemovedAt, &d.RemovedReason)
	d.CreatedAt = d.CreatedAt.UTC()
	return d, err
}

// diagnosis loads one entry of the facility, removed or not.
func (s *Postgres) diagnosis(ctx context.Context, facilityID, id string) (domain.Diagnosis, error) {
	d, err := scanDiagnosis(s.pool.QueryRow(ctx, `SELECT `+diagnosisCols+diagnosisFrom+` WHERE d.facility_id = $1 AND d.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Diagnosis{}, fmt.Errorf("get diagnosis: %w", err)
	}
	return d, nil
}

// CreateDiagnosis inserts d.
func (s *Postgres) CreateDiagnosis(ctx context.Context, facilityID string, d domain.Diagnosis) (domain.Diagnosis, error) {
	if !uuidRe.MatchString(d.PatientID) || (d.VisitID != "" && !uuidRe.MatchString(d.VisitID)) {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	// The EXISTS guards keep the row inside the facility: the patient must be the facility's and a visit must be the
	// facility's visit of that same patient. No row inserted means one of them failed.
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO diagnoses (facility_id, patient_id, appointment_id, code, title, kind, status, note, since, resolved_on, added_by)
		SELECT $1::uuid, $2::uuid, $3::uuid, $4::text, $5::text, $6::text, $7::text, $8::text, $9::date, $10::date, $11::uuid
		WHERE EXISTS (SELECT 1 FROM patients WHERE id = $2 AND facility_id = $1)
		  AND ($3::uuid IS NULL OR EXISTS (SELECT 1 FROM appointments WHERE id = $3 AND facility_id = $1 AND patient_id = $2))
		RETURNING id::text`,
		facilityID, d.PatientID, nullUUID(d.VisitID), nullable(d.Code), d.Title, d.Kind, d.Status, d.Note, d.Since,
		nullable(d.ResolvedOn), nullUUID(d.AddedBy.ID)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Diagnosis{}, mapDiagnosisErr(err, "insert diagnosis")
	}
	return s.diagnosis(ctx, facilityID, id)
}

// GetDiagnosis returns a diagnosis that is not removed.
func (s *Postgres) GetDiagnosis(ctx context.Context, facilityID, id string) (domain.Diagnosis, error) {
	if !uuidRe.MatchString(id) {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	d, err := s.diagnosis(ctx, facilityID, id)
	if err != nil {
		return domain.Diagnosis{}, err
	}
	if d.RemovedAt != nil {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	return d, nil
}

// SaveDiagnosis writes the editable fields of a diagnosis that is not removed.
func (s *Postgres) SaveDiagnosis(ctx context.Context, facilityID string, d domain.Diagnosis) (domain.Diagnosis, error) {
	if !uuidRe.MatchString(d.ID) {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE diagnoses SET code = $3, title = $4, kind = $5, status = $6, note = $7, resolved_on = $8::date, updated_at = now()
		WHERE facility_id = $1 AND id = $2 AND removed_at IS NULL`,
		facilityID, d.ID, nullable(d.Code), d.Title, d.Kind, d.Status, d.Note, nullable(d.ResolvedOn))
	if err != nil {
		return domain.Diagnosis{}, mapDiagnosisErr(err, "update diagnosis")
	}
	if tag.RowsAffected() == 0 {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	return s.diagnosis(ctx, facilityID, d.ID)
}

// RemoveDiagnosis soft-removes a diagnosis that is not removed.
func (s *Postgres) RemoveDiagnosis(ctx context.Context, facilityID, id, actorID, reason string, at time.Time) (domain.Diagnosis, error) {
	if !uuidRe.MatchString(id) {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE diagnoses SET removed_at = $3, removed_by = $4, removed_reason = $5, updated_at = $3
		WHERE facility_id = $1 AND id = $2 AND removed_at IS NULL`, facilityID, id, at, nullUUID(actorID), nullable(reason))
	if err != nil {
		return domain.Diagnosis{}, fmt.Errorf("remove diagnosis: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	return s.diagnosis(ctx, facilityID, id)
}

// ListDiagnoses returns up to f.Limit+1 entries newest first.
func (s *Postgres) ListDiagnoses(ctx context.Context, facilityID, patientID string, f domain.DiagnosisFilter) ([]domain.Diagnosis, error) {
	if !uuidRe.MatchString(patientID) {
		return nil, nil
	}
	q := `SELECT ` + diagnosisCols + diagnosisFrom + ` WHERE d.facility_id = $1 AND d.patient_id = $2`
	args := []any{facilityID, patientID}
	if !f.IncludeRemoved {
		q += " AND d.removed_at IS NULL"
	}
	if len(f.Statuses) > 0 {
		args = append(args, f.Statuses)
		q += fmt.Sprintf(" AND d.status = ANY($%d::text[])", len(args))
	}
	if f.VisitID != "" {
		args = append(args, f.VisitID)
		q += fmt.Sprintf(" AND d.appointment_id = $%d::uuid", len(args))
	}
	if f.Cursor != nil {
		args = append(args, f.Cursor.At, f.Cursor.ID)
		q += fmt.Sprintf(" AND (d.created_at, d.id) < ($%d, $%d::uuid)", len(args)-1, len(args))
	}
	args = append(args, f.Limit+1)
	q += fmt.Sprintf(" ORDER BY d.created_at DESC, d.id DESC LIMIT $%d", len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list diagnoses: %w", err)
	}
	defer rows.Close()
	var out []domain.Diagnosis
	for rows.Next() {
		d, err := scanDiagnosis(rows)
		if err != nil {
			return nil, fmt.Errorf("scan diagnosis: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func mapDiagnosisErr(err error, what string) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch {
		case pg.Code == pgUniqueViolation && pg.ConstraintName == primaryIndex:
			return domain.ErrPrimaryExists
		case pg.Code == pgForeignKeyViolation:
			return domain.ErrNotFound
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// --- ICD-10 catalog (global, no facility) ---

// likeEscape escapes LIKE wildcards (the default escape character is the backslash).
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// SearchIcd10 ranks like domain.RankIcd10: exact code 100, code prefix 80, name prefix 60, every word in the name 40,
// ties by code (bytewise, like the in-memory ranking).
func (s *Postgres) SearchIcd10(ctx context.Context, query, lang string, limit int) ([]domain.Icd10, error) {
	k := domain.NewSearchKey(query)
	if k.Text == "" {
		return []domain.Icd10{}, nil
	}
	name := "lower(name_en)"
	if lang == "id" {
		name = "lower(name_id)"
	}
	code := k.Code
	if code == "" {
		code = "-" // a query of only dots and spaces must not prefix-match every code
	}
	words := make([]string, len(k.Words))
	for i, w := range k.Words {
		words[i] = likeEscape(w)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT code, name_en, name_id, group_name FROM (
			SELECT code, name_en, name_id, group_name,
				CASE
					WHEN code_norm = $1 THEN `+fmt.Sprint(domain.ScoreExactCode)+`
					WHEN code_norm LIKE $2 THEN `+fmt.Sprint(domain.ScoreCodePrefix)+`
					WHEN `+name+` LIKE $3 THEN `+fmt.Sprint(domain.ScoreNamePrefix)+`
					WHEN NOT EXISTS (SELECT 1 FROM unnest($4::text[]) AS w WHERE `+name+` NOT LIKE '%' || w || '%') THEN `+fmt.Sprint(domain.ScoreAllWords)+`
					ELSE 0
				END AS score
			FROM icd10_codes) r
		WHERE score > 0
		ORDER BY score DESC, code COLLATE "C"
		LIMIT $5`, code, likeEscape(code)+"%", likeEscape(k.Text)+"%", words, limit)
	if err != nil {
		return nil, fmt.Errorf("search icd10: %w", err)
	}
	defer rows.Close()
	out := []domain.Icd10{}
	for rows.Next() {
		var e domain.Icd10
		if err := rows.Scan(&e.Code, &e.Name, &e.NameID, &e.Group); err != nil {
			return nil, fmt.Errorf("scan icd10: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// GetIcd10 returns the entry for a normalized code.
func (s *Postgres) GetIcd10(ctx context.Context, code string) (domain.Icd10, error) {
	var e domain.Icd10
	err := s.pool.QueryRow(ctx, `SELECT code, name_en, name_id, group_name FROM icd10_codes WHERE code = $1`, code).
		Scan(&e.Code, &e.Name, &e.NameID, &e.Group)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Icd10{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Icd10{}, fmt.Errorf("get icd10: %w", err)
	}
	return e, nil
}

// --- helpers ---

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nullUUID(s string) *string {
	if !uuidRe.MatchString(s) {
		return nil
	}
	return &s
}

func isFKViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == pgForeignKeyViolation
}
