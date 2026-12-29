// Package store persists maternal-child records.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/maternal/domain"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

func uniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && (constraint == "" || pgErr.ConstraintName == constraint)
}

func ids(vals ...string) bool {
	for _, v := range vals {
		if !uuidRe.MatchString(v) {
			return false
		}
	}
	return true
}

func nz(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ---- pregnancies ----

const pregCols = `p.id::text, p.facility_id::text, f.name, p.patient_id::text, pt.full_name, to_char(p.lmp, 'YYYY-MM-DD'), p.gravida, p.para, p.risks,
	p.pre_pregnancy_weight_kg::float8, p.height_cm::float8, p.status, to_char(p.outcome_date, 'YYYY-MM-DD'), p.outcome_kind, p.outcome_note,
	p.created_by::text, p.created_at, p.updated_at`
const pregFrom = ` FROM pregnancies p JOIN facilities f ON f.id = p.facility_id JOIN patients pt ON pt.id = p.patient_id`

func scanPregnancy(row pgx.Row, extra ...any) (domain.Pregnancy, error) {
	var p domain.Pregnancy
	var od, ok, on *string
	dest := append([]any{&p.ID, &p.FacilityID, &p.FacilityName, &p.PatientID, &p.PatientName, &p.LMP, &p.Gravida, &p.Para, &p.Risks, &p.PreWeightKg, &p.HeightCm,
		&p.Status, &od, &ok, &on, &p.CreatedBy, &p.CreatedAt, &p.UpdatedAt}, extra...)
	if err := row.Scan(dest...); err != nil {
		return domain.Pregnancy{}, err
	}
	if p.Risks == nil {
		p.Risks = []string{}
	}
	if od != nil && ok != nil {
		p.Outcome = &domain.Outcome{Date: *od, Kind: *ok}
		if on != nil {
			p.Outcome.Note = *on
		}
	}
	return p, nil
}

// CreatePregnancy inserts a pregnancy.
func (s *Postgres) CreatePregnancy(ctx context.Context, p domain.Pregnancy) (domain.Pregnancy, error) {
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO pregnancies (facility_id, patient_id, lmp, gravida, para, risks, pre_pregnancy_weight_kg, height_cm, created_by)
		VALUES ($1::uuid, $2::uuid, $3::date, $4, $5, $6, $7, $8, $9::uuid) RETURNING id::text`,
		p.FacilityID, p.PatientID, p.LMP, p.Gravida, p.Para, p.Risks, p.PreWeightKg, p.HeightCm, p.CreatedBy).Scan(&id)
	if uniqueViolation(err, "pregnancies_one_active_uidx") {
		return domain.Pregnancy{}, domain.ErrPregnancyActive
	}
	if err != nil {
		return domain.Pregnancy{}, fmt.Errorf("create pregnancy: %w", err)
	}
	return s.GetPregnancy(ctx, p.FacilityID, id)
}

// GetPregnancy returns one pregnancy of the facility.
func (s *Postgres) GetPregnancy(ctx context.Context, facilityID, id string) (domain.Pregnancy, error) {
	if !ids(facilityID, id) {
		return domain.Pregnancy{}, domain.ErrPregnancyNotFound
	}
	p, err := scanPregnancy(s.pool.QueryRow(ctx, `SELECT `+pregCols+pregFrom+` WHERE p.facility_id = $1 AND p.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Pregnancy{}, domain.ErrPregnancyNotFound
	}
	if err != nil {
		return domain.Pregnancy{}, fmt.Errorf("get pregnancy: %w", err)
	}
	return p, nil
}

func (s *Postgres) pregnancies(ctx context.Context, where string, args ...any) ([]domain.Pregnancy, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+pregCols+pregFrom+` WHERE `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("list pregnancies: %w", err)
	}
	defer rows.Close()
	out := []domain.Pregnancy{}
	for rows.Next() {
		p, err := scanPregnancy(rows)
		if err != nil {
			return nil, fmt.Errorf("scan pregnancy: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListPregnancies returns the patient's pregnancies of the facility, newest first.
func (s *Postgres) ListPregnancies(ctx context.Context, facilityID, patientID string) ([]domain.Pregnancy, error) {
	if !ids(facilityID, patientID) {
		return []domain.Pregnancy{}, nil
	}
	return s.pregnancies(ctx, `p.facility_id = $1 AND p.patient_id = $2 ORDER BY p.created_at DESC LIMIT 20`, facilityID, patientID)
}

// Delivered returns the facility's delivered pregnancies with an outcome on or after since.
func (s *Postgres) Delivered(ctx context.Context, facilityID, since string) ([]domain.Pregnancy, error) {
	if !ids(facilityID) {
		return []domain.Pregnancy{}, nil
	}
	return s.pregnancies(ctx, `p.facility_id = $1 AND p.status = 'delivered' AND p.outcome_date >= $2::date ORDER BY p.outcome_date DESC LIMIT 500`, facilityID, since)
}

// ClosePregnancy sets the outcome of an active pregnancy.
func (s *Postgres) ClosePregnancy(ctx context.Context, facilityID, id, status string, o domain.Outcome) (domain.Pregnancy, error) {
	if !ids(facilityID, id) {
		return domain.Pregnancy{}, domain.ErrPregnancyNotFound
	}
	tag, err := s.pool.Exec(ctx, `UPDATE pregnancies SET status = $3, outcome_date = $4::date, outcome_kind = $5, outcome_note = $6, updated_at = now()
		WHERE facility_id = $1 AND id = $2 AND status = 'active'`, facilityID, id, status, o.Date, o.Kind, nz(o.Note))
	if err != nil {
		return domain.Pregnancy{}, fmt.Errorf("close pregnancy: %w", err)
	}
	p, err := s.GetPregnancy(ctx, facilityID, id)
	if err != nil {
		return domain.Pregnancy{}, err
	}
	if tag.RowsAffected() == 0 {
		return domain.Pregnancy{}, domain.ErrPregnancyClosed
	}
	return p, nil
}

// ---- antenatal visits ----

const visitCols = `v.id::text, v.pregnancy_id::text, v.facility_id::text, f.name, v.patient_id::text, to_char(v.visit_date, 'YYYY-MM-DD'), v.weeks,
	v.weight_kg::float8, v.lila_cm::float8, v.fundal_cm::float8, v.hb::float8, v.bp_sys, v.bp_dia, v.fhr, v.td, v.checks, v.note, COALESCE(v.shared_note, ''),
	COALESCE(u.full_name, ''), v.created_by::text`
const visitFrom = ` FROM anc_visits v JOIN facilities f ON f.id = v.facility_id LEFT JOIN users u ON u.id = v.created_by`

func scanVisit(row pgx.Row) (domain.Visit, error) {
	var v domain.Visit
	var checks []byte
	if err := row.Scan(&v.ID, &v.PregnancyID, &v.FacilityID, &v.FacilityName, &v.PatientID, &v.Date, &v.Weeks, &v.WeightKg, &v.LilaCm, &v.FundalCm, &v.Hb,
		&v.BPSys, &v.BPDia, &v.FHR, &v.Td, &checks, &v.Note, &v.SharedNote, &v.By, &v.CreatedBy); err != nil {
		return domain.Visit{}, err
	}
	v.Checks = []domain.Check{}
	if err := json.Unmarshal(checks, &v.Checks); err != nil {
		return domain.Visit{}, fmt.Errorf("decode checks: %w", err)
	}
	return v, nil
}

// AddVisit inserts an antenatal visit of an active pregnancy.
func (s *Postgres) AddVisit(ctx context.Context, v domain.Visit) (domain.Visit, error) {
	checks, err := json.Marshal(v.Checks)
	if err != nil {
		return domain.Visit{}, fmt.Errorf("encode checks: %w", err)
	}
	var id string
	err = s.pool.QueryRow(ctx, `INSERT INTO anc_visits (facility_id, pregnancy_id, patient_id, visit_date, weeks, weight_kg, bp_sys, bp_dia, lila_cm, fundal_cm, fhr, hb, td, checks, note, shared_note, created_by)
		SELECT p.facility_id, p.id, p.patient_id, $3::date, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13::jsonb, $14, $15, $16::uuid
		FROM pregnancies p WHERE p.facility_id = $1 AND p.id = $2 AND p.status = 'active' RETURNING id::text`,
		v.FacilityID, v.PregnancyID, v.Date, v.Weeks, v.WeightKg, v.BPSys, v.BPDia, v.LilaCm, v.FundalCm, v.FHR, v.Hb, v.Td, string(checks), v.Note, nz(v.SharedNote), v.CreatedBy).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Visit{}, domain.ErrPregnancyClosed
	}
	if err != nil {
		return domain.Visit{}, fmt.Errorf("add antenatal visit: %w", err)
	}
	out, err := scanVisit(s.pool.QueryRow(ctx, `SELECT `+visitCols+visitFrom+` WHERE v.facility_id = $1 AND v.id = $2`, v.FacilityID, id))
	if err != nil {
		return domain.Visit{}, fmt.Errorf("read antenatal visit: %w", err)
	}
	return out, nil
}

// ListVisits returns the antenatal visits of a pregnancy, oldest first.
func (s *Postgres) ListVisits(ctx context.Context, facilityID, pregnancyID string) ([]domain.Visit, error) {
	if !ids(facilityID, pregnancyID) {
		return []domain.Visit{}, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+visitCols+visitFrom+` WHERE v.facility_id = $1 AND v.pregnancy_id = $2 ORDER BY v.visit_date, v.created_at LIMIT 100`, facilityID, pregnancyID)
	if err != nil {
		return nil, fmt.Errorf("list antenatal visits: %w", err)
	}
	defer rows.Close()
	out := []domain.Visit{}
	for rows.Next() {
		v, err := scanVisit(rows)
		if err != nil {
			return nil, fmt.Errorf("scan antenatal visit: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---- postnatal ----

const pnCols = `v.id::text, v.pregnancy_id::text, v.facility_id::text, f.name, v.patient_id::text, to_char(v.visit_date, 'YYYY-MM-DD'), v.kf, v.bp_sys, v.bp_dia,
	v.temp_c::float8, v.lochia, v.fundus, v.feeding, v.vitamin_a, COALESCE(v.family_planning, ''), v.signs, v.note, COALESCE(u.full_name, ''), v.created_by::text`
const pnFrom = ` FROM postnatal_visits v JOIN facilities f ON f.id = v.facility_id LEFT JOIN users u ON u.id = v.created_by`

func scanPostnatal(row pgx.Row) (domain.Postnatal, error) {
	var v domain.Postnatal
	err := row.Scan(&v.ID, &v.PregnancyID, &v.FacilityID, &v.FacilityName, &v.PatientID, &v.Date, &v.Window, &v.BPSys, &v.BPDia, &v.TempC, &v.Lochia, &v.Fundus,
		&v.Feeding, &v.VitaminA, &v.FamilyPlanning, &v.Signs, &v.Note, &v.By, &v.CreatedBy)
	if v.Signs == nil {
		v.Signs = []string{}
	}
	return v, err
}

// AddPostnatal inserts a KF visit.
func (s *Postgres) AddPostnatal(ctx context.Context, v domain.Postnatal) (domain.Postnatal, error) {
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO postnatal_visits (facility_id, pregnancy_id, patient_id, visit_date, kf, bp_sys, bp_dia, temp_c, lochia, fundus, feeding, vitamin_a, family_planning, signs, note, created_by)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::date, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16::uuid) RETURNING id::text`,
		v.FacilityID, v.PregnancyID, v.PatientID, v.Date, v.Window, v.BPSys, v.BPDia, v.TempC, v.Lochia, v.Fundus, v.Feeding, v.VitaminA, nz(v.FamilyPlanning), v.Signs, v.Note, v.CreatedBy).Scan(&id)
	if uniqueViolation(err, "postnatal_one_per_day_uidx") {
		return domain.Postnatal{}, domain.ErrVisitExistsForDay
	}
	if err != nil {
		return domain.Postnatal{}, fmt.Errorf("add postnatal visit: %w", err)
	}
	return scanPostnatal(s.pool.QueryRow(ctx, `SELECT `+pnCols+pnFrom+` WHERE v.facility_id = $1 AND v.id = $2`, v.FacilityID, id))
}

// ListPostnatal returns the KF visits of a pregnancy, oldest first.
func (s *Postgres) ListPostnatal(ctx context.Context, facilityID, pregnancyID string) ([]domain.Postnatal, error) {
	if !ids(facilityID, pregnancyID) {
		return []domain.Postnatal{}, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+pnCols+pnFrom+` WHERE v.facility_id = $1 AND v.pregnancy_id = $2 ORDER BY v.visit_date LIMIT 100`, facilityID, pregnancyID)
	if err != nil {
		return nil, fmt.Errorf("list postnatal visits: %w", err)
	}
	defer rows.Close()
	out := []domain.Postnatal{}
	for rows.Next() {
		v, err := scanPostnatal(rows)
		if err != nil {
			return nil, fmt.Errorf("scan postnatal visit: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---- neonatal ----

const knCols = `v.id::text, v.pregnancy_id::text, v.facility_id::text, f.name, v.patient_id::text, to_char(v.visit_date, 'YYYY-MM-DD'), v.kn, v.weight_g, v.breaths_per_min,
	v.length_cm::float8, v.head_cm::float8, v.temp_c::float8, v.feeding, v.cord, v.signs, v.given_now, v.counselled, v.referred, v.note, COALESCE(u.full_name, ''), v.created_by::text`
const knFrom = ` FROM neonatal_visits v JOIN facilities f ON f.id = v.facility_id LEFT JOIN users u ON u.id = v.created_by`

func scanNeonatal(row pgx.Row) (domain.Neonatal, error) {
	var v domain.Neonatal
	err := row.Scan(&v.ID, &v.PregnancyID, &v.FacilityID, &v.FacilityName, &v.PatientID, &v.Date, &v.Window, &v.WeightG, &v.BreathsPerMin, &v.LengthCm, &v.HeadCm, &v.TempC,
		&v.Feeding, &v.Cord, &v.Signs, &v.GivenNow, &v.Counselled, &v.Referred, &v.Note, &v.By, &v.CreatedBy)
	if v.Signs == nil {
		v.Signs = []string{}
	}
	if v.GivenNow == nil {
		v.GivenNow = []string{}
	}
	return v, err
}

// AddNeonatal inserts a KN visit.
func (s *Postgres) AddNeonatal(ctx context.Context, v domain.Neonatal) (domain.Neonatal, error) {
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO neonatal_visits (facility_id, pregnancy_id, patient_id, visit_date, kn, weight_g, length_cm, head_cm, temp_c, breaths_per_min, feeding, cord, signs, counselled, given_now, referred, note, created_by)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::date, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18::uuid) RETURNING id::text`,
		v.FacilityID, v.PregnancyID, v.PatientID, v.Date, v.Window, v.WeightG, v.LengthCm, v.HeadCm, v.TempC, v.BreathsPerMin, v.Feeding, v.Cord, v.Signs, v.Counselled, v.GivenNow, v.Referred, v.Note, v.CreatedBy).Scan(&id)
	if uniqueViolation(err, "neonatal_one_per_day_uidx") {
		return domain.Neonatal{}, domain.ErrVisitExistsForDay
	}
	if err != nil {
		return domain.Neonatal{}, fmt.Errorf("add neonatal visit: %w", err)
	}
	return scanNeonatal(s.pool.QueryRow(ctx, `SELECT `+knCols+knFrom+` WHERE v.facility_id = $1 AND v.id = $2`, v.FacilityID, id))
}

// ListNeonatal returns the KN visits of a pregnancy, oldest first.
func (s *Postgres) ListNeonatal(ctx context.Context, facilityID, pregnancyID string) ([]domain.Neonatal, error) {
	if !ids(facilityID, pregnancyID) {
		return []domain.Neonatal{}, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+knCols+knFrom+` WHERE v.facility_id = $1 AND v.pregnancy_id = $2 ORDER BY v.visit_date LIMIT 100`, facilityID, pregnancyID)
	if err != nil {
		return nil, fmt.Errorf("list neonatal visits: %w", err)
	}
	defer rows.Close()
	out := []domain.Neonatal{}
	for rows.Next() {
		v, err := scanNeonatal(rows)
		if err != nil {
			return nil, fmt.Errorf("scan neonatal visit: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---- birth care ----

const bcCols = `b.pregnancy_id::text, b.facility_id::text, f.name, b.patient_id::text, to_char(b.care_date, 'YYYY-MM-DD'), b.done, COALESCE(b.hepb0_batch_no, ''),
	b.birth_weight_g, b.birth_length_cm::float8, b.birth_head_cm::float8, b.screenings, b.note, COALESCE(u.full_name, ''), b.saved_by::text`
const bcFrom = ` FROM birth_care_records b JOIN facilities f ON f.id = b.facility_id LEFT JOIN users u ON u.id = b.saved_by`

// SaveBirthCare creates or replaces the record of the pregnancy.
func (s *Postgres) SaveBirthCare(ctx context.Context, b domain.BirthCare) (domain.BirthCare, error) {
	done, err1 := json.Marshal(b.Done)
	scr, err2 := json.Marshal(b.Screenings)
	if err := errors.Join(err1, err2); err != nil {
		return domain.BirthCare{}, fmt.Errorf("encode birth care: %w", err)
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO birth_care_records (pregnancy_id, facility_id, patient_id, care_date, done, hepb0_batch_no, birth_weight_g, birth_length_cm, birth_head_cm, screenings, note, saved_by)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::date, $5::jsonb, $6, $7, $8, $9, $10::jsonb, $11, $12::uuid)
		ON CONFLICT (pregnancy_id) DO UPDATE SET care_date = EXCLUDED.care_date, done = EXCLUDED.done, hepb0_batch_no = EXCLUDED.hepb0_batch_no, birth_weight_g = EXCLUDED.birth_weight_g,
			birth_length_cm = EXCLUDED.birth_length_cm, birth_head_cm = EXCLUDED.birth_head_cm, screenings = EXCLUDED.screenings, note = EXCLUDED.note, saved_by = EXCLUDED.saved_by, saved_at = now()
		WHERE birth_care_records.facility_id = EXCLUDED.facility_id`,
		b.PregnancyID, b.FacilityID, b.PatientID, b.Date, string(done), nz(b.Hepb0BatchNo), b.BirthWeightG, b.BirthLengthCm, b.BirthHeadCm, string(scr), b.Note, b.SavedBy)
	if err != nil {
		return domain.BirthCare{}, fmt.Errorf("save birth care: %w", err)
	}
	got, err := s.GetBirthCare(ctx, b.FacilityID, b.PregnancyID)
	if err != nil || got == nil {
		return domain.BirthCare{}, fmt.Errorf("read birth care: %w", errors.Join(err, errors.New("not saved")))
	}
	return *got, nil
}

// GetBirthCare returns the record, or nil when none was saved.
func (s *Postgres) GetBirthCare(ctx context.Context, facilityID, pregnancyID string) (*domain.BirthCare, error) {
	if !ids(facilityID, pregnancyID) {
		return nil, nil
	}
	var b domain.BirthCare
	var done, scr []byte
	err := s.pool.QueryRow(ctx, `SELECT `+bcCols+bcFrom+` WHERE b.facility_id = $1 AND b.pregnancy_id = $2`, facilityID, pregnancyID).Scan(
		&b.PregnancyID, &b.FacilityID, &b.FacilityName, &b.PatientID, &b.Date, &done, &b.Hepb0BatchNo, &b.BirthWeightG, &b.BirthLengthCm, &b.BirthHeadCm, &scr, &b.Note, &b.By, &b.SavedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get birth care: %w", err)
	}
	b.Done, b.Screenings = map[string]bool{}, map[string]string{}
	if err := errors.Join(json.Unmarshal(done, &b.Done), json.Unmarshal(scr, &b.Screenings)); err != nil {
		return nil, fmt.Errorf("decode birth care: %w", err)
	}
	return &b, nil
}

// ActivePregnancies returns the facility's active pregnancies with their antenatal visit count and last visit date.
func (s *Postgres) ActivePregnancies(ctx context.Context, facilityID, afterLMP, afterID string, limit int) ([]domain.ActiveRow, error) {
	if !ids(facilityID) {
		return []domain.ActiveRow{}, nil
	}
	args := []any{facilityID}
	cond := ""
	if afterID != "" {
		if !ids(afterID) || !domain.ValidDate(afterLMP) {
			return []domain.ActiveRow{}, nil
		}
		args = append(args, afterLMP, afterID)
		cond = ` AND (p.lmp, p.id) > ($2::date, $3::uuid)`
	}
	args = append(args, limit)
	rows, err := s.pool.Query(ctx, `SELECT `+pregCols+`, count(v.id)::int, COALESCE(to_char(max(v.visit_date), 'YYYY-MM-DD'), '')
		FROM pregnancies p JOIN facilities f ON f.id = p.facility_id JOIN patients pt ON pt.id = p.patient_id AND pt.facility_id = p.facility_id
		LEFT JOIN anc_visits v ON v.pregnancy_id = p.id AND v.facility_id = p.facility_id
		WHERE p.facility_id = $1 AND p.status = 'active' AND pt.archived_at IS NULL`+cond+
		fmt.Sprintf(` GROUP BY p.id, f.name, pt.full_name ORDER BY p.lmp, p.id LIMIT $%d`, len(args)), args...)
	if err != nil {
		return nil, fmt.Errorf("list active pregnancies: %w", err)
	}
	defer rows.Close()
	out := []domain.ActiveRow{}
	for rows.Next() {
		var r domain.ActiveRow
		if r.Pregnancy, err = scanPregnancy(rows, &r.Visits, &r.LastVisit); err != nil {
			return nil, fmt.Errorf("scan active pregnancy: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// maxRegisterRows bounds one export.
const maxRegisterRows = 100000

// AncRegister returns the antenatal visits of the facility from the first date to the second, with the patient's identity.
func (s *Postgres) AncRegister(ctx context.Context, facilityID, from, to string) ([]domain.AncRegisterRow, error) {
	if !ids(facilityID) {
		return []domain.AncRegisterRow{}, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT to_char(v.visit_date, 'YYYY-MM-DD'), pt.mrn, pt.full_name, to_char(pt.birth_date, 'YYYY-MM-DD'), to_char(p.lmp, 'YYYY-MM-DD'),
			p.gravida, p.para, p.risks, v.no::int, v.weeks, v.weight_kg::float8, v.lila_cm::float8, v.fundal_cm::float8, v.hb::float8, v.bp_sys, v.bp_dia, v.fhr, v.td
		FROM (SELECT a.*, row_number() OVER (PARTITION BY a.pregnancy_id ORDER BY a.visit_date, a.created_at, a.id) AS no FROM anc_visits a WHERE a.facility_id = $1) v
		JOIN pregnancies p ON p.id = v.pregnancy_id AND p.facility_id = v.facility_id
		JOIN patients pt ON pt.id = v.patient_id AND pt.facility_id = v.facility_id
		WHERE v.visit_date BETWEEN $2::date AND $3::date ORDER BY v.visit_date, pt.full_name, v.created_at, v.id LIMIT $4`, facilityID, from, to, maxRegisterRows)
	if err != nil {
		return nil, fmt.Errorf("antenatal register: %w", err)
	}
	defer rows.Close()
	out := []domain.AncRegisterRow{}
	for rows.Next() {
		var r domain.AncRegisterRow
		if err := rows.Scan(&r.Date, &r.MRN, &r.PatientName, &r.BirthDate, &r.LMP, &r.Gravida, &r.Para, &r.Risks, &r.VisitNo, &r.Weeks, &r.WeightKg, &r.LilaCm,
			&r.FundalCm, &r.Hb, &r.BPSys, &r.BPDia, &r.FHR, &r.Td); err != nil {
			return nil, fmt.Errorf("scan antenatal register: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
