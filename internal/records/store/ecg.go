package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

var (
	_ domain.EcgStore       = (*Postgres)(nil)
	_ domain.SpecialtyStore = (*Postgres)(nil)
)

// None of the statements below uses a transaction: every guard (facility, patient, visit, one-shot review) is part of a
// single statement, and the saved row is read after that statement ended, so nothing holds a connection while asking
// the pool for another.

const ecgCols = `e.id::text, e.patient_id::text, COALESCE(e.appointment_id::text, ''), e.recorded_at, e.rate_bpm::int, e.pr_ms::int,
	e.qrs_ms::int, e.qtc_ms::int, e.rhythm, e.inverted_t_leads, e.interpretation, COALESCE(e.source_file_id::text, ''),
	COALESCE(e.reviewed_by::text, ''), COALESCE(ru.full_name, ''), e.reviewed_at, e.created_by::text, COALESCE(cu.full_name, ''), e.created_at`

const ecgFrom = ` FROM ecg_recordings e JOIN users cu ON cu.id = e.created_by LEFT JOIN users ru ON ru.id = e.reviewed_by`

func scanEcg(row pgx.Row) (domain.Ecg, error) {
	var (
		e                      domain.Ecg
		reviewer, reviewByName string
	)
	err := row.Scan(&e.ID, &e.PatientID, &e.VisitID, &e.RecordedAt, &e.RateBpm, &e.PRMs, &e.QRSMs, &e.QTcMs, &e.Rhythm, &e.InvertedTLeads,
		&e.Interpretation, &e.SourceFileID, &reviewer, &reviewByName, &e.ReviewedAt, &e.CreatedBy.ID, &e.CreatedBy.FullName, &e.CreatedAt)
	if err != nil {
		return domain.Ecg{}, err
	}
	e.RecordedAt, e.CreatedAt = e.RecordedAt.UTC(), e.CreatedAt.UTC()
	if e.ReviewedAt != nil {
		at := e.ReviewedAt.UTC()
		e.ReviewedAt = &at
		e.ReviewedBy = &domain.Person{ID: reviewer, FullName: reviewByName}
	}
	if e.InvertedTLeads == nil {
		e.InvertedTLeads = []string{}
	}
	return e, nil
}

// CreateEcg inserts a recording. The guards keep the row inside the facility and on the patient's own visit.
func (s *Postgres) CreateEcg(ctx context.Context, facilityID string, e domain.Ecg, createdBy string, at time.Time) (domain.Ecg, error) {
	if !uuidRe.MatchString(e.PatientID) || !uuidRe.MatchString(createdBy) || (e.SourceFileID != "" && !uuidRe.MatchString(e.SourceFileID)) {
		return domain.Ecg{}, domain.ErrNotFound
	}
	leads := e.InvertedTLeads
	if leads == nil {
		leads = []string{}
	}
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO ecg_recordings (facility_id, patient_id, appointment_id, recorded_at, rate_bpm, pr_ms, qrs_ms, qtc_ms, rhythm,
			inverted_t_leads, interpretation, source_file_id, created_by, created_at)
		SELECT $1::uuid, $2::uuid, $3::uuid, $4::timestamptz, $5::smallint, $6::smallint, $7::smallint, $8::smallint, $9::text,
			$10::text[], $11::text, $12::uuid, $13::uuid, $14::timestamptz
		WHERE EXISTS (SELECT 1 FROM patients WHERE id = $2 AND facility_id = $1)
		  AND ($3::uuid IS NULL OR EXISTS (SELECT 1 FROM appointments WHERE id = $3 AND facility_id = $1 AND patient_id = $2))
		RETURNING id::text`,
		facilityID, e.PatientID, nullUUID(e.VisitID), e.RecordedAt, e.RateBpm, e.PRMs, e.QRSMs, e.QTcMs, e.Rhythm, leads, e.Interpretation,
		nullUUID(e.SourceFileID), createdBy, at).Scan(&id)
	switch {
	case err == nil:
		return s.GetEcg(ctx, facilityID, id)
	case errors.Is(err, pgx.ErrNoRows), isFKViolation(err), isUniqueViolation(err):
		return domain.Ecg{}, domain.ErrNotFound // other facility or patient, an unknown file, or one already used
	}
	return domain.Ecg{}, fmt.Errorf("insert ecg: %w", err)
}

// DiscardEcg deletes a recording that was never shown (its device file could not be claimed).
func (s *Postgres) DiscardEcg(ctx context.Context, facilityID, id string) error {
	if !uuidRe.MatchString(id) {
		return domain.ErrNotFound
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM ecg_recordings WHERE facility_id = $1 AND id = $2`, facilityID, id); err != nil {
		return fmt.Errorf("discard ecg: %w", err)
	}
	return nil
}

// GetEcg returns one recording of the facility.
func (s *Postgres) GetEcg(ctx context.Context, facilityID, id string) (domain.Ecg, error) {
	if !uuidRe.MatchString(id) {
		return domain.Ecg{}, domain.ErrNotFound
	}
	e, err := scanEcg(s.pool.QueryRow(ctx, `SELECT `+ecgCols+ecgFrom+` WHERE e.facility_id = $1 AND e.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Ecg{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Ecg{}, fmt.Errorf("get ecg: %w", err)
	}
	return e, nil
}

// ListEcg returns up to limit+1 recordings, newest first.
func (s *Postgres) ListEcg(ctx context.Context, facilityID, patientID string, cursor *domain.Cursor, limit int) ([]domain.Ecg, error) {
	if !uuidRe.MatchString(patientID) {
		return nil, nil
	}
	var curAt *time.Time
	var curID *string
	if cursor != nil {
		curAt, curID = &cursor.At, &cursor.ID
	}
	rows, err := s.pool.Query(ctx, `SELECT `+ecgCols+ecgFrom+`
		WHERE e.facility_id = $1 AND e.patient_id = $2
		  AND ($3::timestamptz IS NULL OR (e.recorded_at, e.id) < ($3, $4::uuid))
		ORDER BY e.recorded_at DESC, e.id DESC LIMIT $5`, facilityID, patientID, curAt, curID, limit+1)
	if err != nil {
		return nil, fmt.Errorf("list ecg: %w", err)
	}
	defer rows.Close()
	var out []domain.Ecg
	for rows.Next() {
		e, err := scanEcg(rows)
		if err != nil {
			return nil, fmt.Errorf("scan ecg: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// UpdateEcgInterpretation replaces the interpretation; the reviewed flag is untouched.
func (s *Postgres) UpdateEcgInterpretation(ctx context.Context, facilityID, id, interpretation string) (domain.Ecg, error) {
	if !uuidRe.MatchString(id) {
		return domain.Ecg{}, domain.ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `UPDATE ecg_recordings SET interpretation = $3 WHERE facility_id = $1 AND id = $2`, facilityID, id, interpretation)
	if err != nil {
		return domain.Ecg{}, fmt.Errorf("update ecg: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.Ecg{}, domain.ErrNotFound
	}
	return s.GetEcg(ctx, facilityID, id)
}

// ReviewEcg marks the recording reviewed in one guarded UPDATE: only a row that is not reviewed yet changes, so of two
// simultaneous reviews exactly one wins.
func (s *Postgres) ReviewEcg(ctx context.Context, facilityID, id, actorID string, at time.Time) (domain.Ecg, error) {
	if !uuidRe.MatchString(id) || !uuidRe.MatchString(actorID) {
		return domain.Ecg{}, domain.ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `UPDATE ecg_recordings SET reviewed_by = $3, reviewed_at = $4
		WHERE facility_id = $1 AND id = $2 AND reviewed_at IS NULL`, facilityID, id, actorID, at)
	if err != nil {
		return domain.Ecg{}, fmt.Errorf("review ecg: %w", err)
	}
	if tag.RowsAffected() == 0 {
		var reviewed bool
		err := s.pool.QueryRow(ctx, `SELECT reviewed_at IS NOT NULL FROM ecg_recordings WHERE facility_id = $1 AND id = $2`, facilityID, id).Scan(&reviewed)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return domain.Ecg{}, domain.ErrNotFound
		case err != nil:
			return domain.Ecg{}, fmt.Errorf("read ecg review state: %w", err)
		}
		return domain.Ecg{}, domain.ErrAlreadyReviewed
	}
	return s.GetEcg(ctx, facilityID, id)
}

// --- specialty entries ---

const specialtyCols = `s.id::text, s.patient_id::text, COALESCE(s.appointment_id::text, ''), s.kind, s.data, s.created_by::text,
	COALESCE(u.full_name, ''), s.created_at`

const specialtyFrom = ` FROM specialty_entries s JOIN users u ON u.id = s.created_by`

func scanSpecialty(row pgx.Row) (domain.SpecialtyEntry, error) {
	var e domain.SpecialtyEntry
	var raw []byte
	err := row.Scan(&e.ID, &e.PatientID, &e.VisitID, &e.Kind, &raw, &e.CreatedBy.ID, &e.CreatedBy.FullName, &e.CreatedAt)
	e.Data = raw
	e.CreatedAt = e.CreatedAt.UTC()
	return e, err
}

// CreateSpecialty appends an entry; the guards keep it inside the facility and on the patient's own visit.
func (s *Postgres) CreateSpecialty(ctx context.Context, facilityID string, e domain.SpecialtyEntry, createdBy string, at time.Time) (domain.SpecialtyEntry, error) {
	if !uuidRe.MatchString(e.PatientID) || !uuidRe.MatchString(createdBy) {
		return domain.SpecialtyEntry{}, domain.ErrNotFound
	}
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO specialty_entries (facility_id, patient_id, appointment_id, kind, data, created_by, created_at)
		SELECT $1::uuid, $2::uuid, $3::uuid, $4::text, $5::jsonb, $6::uuid, $7::timestamptz
		WHERE EXISTS (SELECT 1 FROM patients WHERE id = $2 AND facility_id = $1)
		  AND ($3::uuid IS NULL OR EXISTS (SELECT 1 FROM appointments WHERE id = $3 AND facility_id = $1 AND patient_id = $2))
		RETURNING id::text`, facilityID, e.PatientID, nullUUID(e.VisitID), e.Kind, []byte(e.Data), createdBy, at).Scan(&id)
	switch {
	case err == nil:
	case errors.Is(err, pgx.ErrNoRows), isFKViolation(err):
		return domain.SpecialtyEntry{}, domain.ErrNotFound
	default:
		return domain.SpecialtyEntry{}, fmt.Errorf("insert specialty entry: %w", err)
	}
	out, err := scanSpecialty(s.pool.QueryRow(ctx, `SELECT `+specialtyCols+specialtyFrom+` WHERE s.facility_id = $1 AND s.id = $2`, facilityID, id))
	if err != nil {
		return domain.SpecialtyEntry{}, fmt.Errorf("read specialty entry: %w", err)
	}
	return out, nil
}

// ListSpecialty returns up to Limit+1 entries of one kind, newest first.
func (s *Postgres) ListSpecialty(ctx context.Context, facilityID, patientID string, f domain.SpecialtyFilter) ([]domain.SpecialtyEntry, error) {
	if !uuidRe.MatchString(patientID) {
		return nil, nil
	}
	var curAt *time.Time
	var curID *string
	if f.Cursor != nil {
		curAt, curID = &f.Cursor.At, &f.Cursor.ID
	}
	rows, err := s.pool.Query(ctx, `SELECT `+specialtyCols+specialtyFrom+`
		WHERE s.facility_id = $1 AND s.patient_id = $2 AND s.kind = $3
		  AND ($4::timestamptz IS NULL OR (s.created_at, s.id) < ($4, $5::uuid))
		  AND ($6::timestamptz IS NULL OR s.created_at >= $6)
		  AND ($7::timestamptz IS NULL OR s.created_at < $7)
		ORDER BY s.created_at DESC, s.id DESC LIMIT $8`,
		facilityID, patientID, f.Kind, curAt, curID, f.From, f.To, f.Limit+1)
	if err != nil {
		return nil, fmt.Errorf("list specialty entries: %w", err)
	}
	defer rows.Close()
	var out []domain.SpecialtyEntry
	for rows.Next() {
		e, err := scanSpecialty(rows)
		if err != nil {
			return nil, fmt.Errorf("scan specialty entry: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
