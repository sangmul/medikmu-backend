// Package store reads the report data from Postgres. Read-only; every query filters by facility_id. Like the dashboard, it reads the
// indexed tables of the clinical modules directly instead of loading whole lists through their services.
package store

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/reporting/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const nikOK = `p.nik ~ '^[0-9]{16}$'`

// Timezone implements domain.Store.
func (s *Postgres) Timezone(ctx context.Context, facilityID string) (string, error) {
	var tz string
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(timezone, '') FROM facilities WHERE id = $1`, facilityID).Scan(&tz); err != nil {
		return "", fmt.Errorf("facility timezone: %w", err)
	}
	return tz, nil
}

// Readiness implements domain.Store. The NIK itself is never selected for the list.
func (s *Postgres) Readiness(ctx context.Context, facilityID string, today time.Time, limit int, cursor string) (domain.Readiness, error) {
	var r domain.Readiness
	babyCutoff := today.AddDate(-1, 0, 0).Format("2006-01-02") // born after this day: under 12 months
	err := s.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE `+nikOK+`),
			count(*) FILTER (WHERE NOT COALESCE(`+nikOK+`, false) AND p.birth_date > $2::date),
			count(*) FILTER (WHERE NOT COALESCE(`+nikOK+`, false) AND p.birth_date <= $2::date)
		FROM patients p WHERE p.facility_id = $1 AND p.archived_at IS NULL`, facilityID, babyCutoff).
		Scan(&r.Total, &r.WithNIK, &r.BabiesWithoutNIK, &r.MissingCount)
	if err != nil {
		return domain.Readiness{}, fmt.Errorf("readiness counts: %w", err)
	}
	args := []any{facilityID, babyCutoff}
	cond := ""
	if cursor != "" {
		name, id, ok := decodeCursor(cursor)
		if !ok {
			return domain.Readiness{}, domain.ErrBadCursor
		}
		args = append(args, name, id)
		cond = " AND (lower(p.full_name), p.id) > ($3, $4::uuid)"
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	args = append(args, limit+1)
	rows, err := s.pool.Query(ctx, `SELECT p.id::text, p.full_name, p.birth_date FROM patients p
		WHERE p.facility_id = $1 AND p.archived_at IS NULL AND NOT COALESCE(`+nikOK+`, false) AND p.birth_date <= $2::date`+cond+
		fmt.Sprintf(` ORDER BY lower(p.full_name), p.id LIMIT $%d`, len(args)), args...)
	if err != nil {
		return domain.Readiness{}, fmt.Errorf("readiness list: %w", err)
	}
	defer rows.Close()
	var lastName string
	for rows.Next() {
		var m domain.Missing
		var birth time.Time
		if err := rows.Scan(&m.PatientID, &m.Name, &birth); err != nil {
			return domain.Readiness{}, fmt.Errorf("readiness list: %w", err)
		}
		m.AgeYears = domain.AgeYears(birth, today)
		r.Missing = append(r.Missing, m)
	}
	if err := rows.Err(); err != nil {
		return domain.Readiness{}, fmt.Errorf("readiness list: %w", err)
	}
	if len(r.Missing) > limit {
		r.Missing = r.Missing[:limit]
		last := r.Missing[limit-1]
		lastName = last.Name
		r.Next = encodeCursor(lastName, last.PatientID)
	}
	return r, nil
}

func encodeCursor(name, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strings.ToLower(name) + "\x00" + id))
}

func decodeCursor(s string) (name, id string, ok bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return "", "", false
	}
	name, id, ok = strings.Cut(string(raw), "\x00")
	return name, id, ok && id != ""
}

// FHIR implements domain.Store.
func (s *Postgres) FHIR(ctx context.Context, facilityID string, from, to time.Time) (domain.FHIRData, error) {
	var out domain.FHIRData
	if err := s.pool.QueryRow(ctx, `SELECT count(DISTINCT a.patient_id) FROM appointments a JOIN patients p ON p.id = a.patient_id AND p.facility_id = a.facility_id
		WHERE a.facility_id = $1 AND a.status = 'done' AND a.kind <> 'open' AND a.starts_at >= $2 AND a.starts_at < $3 AND NOT COALESCE(`+nikOK+`, false)`,
		facilityID, from, to).Scan(&out.SkippedPatients); err != nil {
		return domain.FHIRData{}, fmt.Errorf("fhir skipped: %w", err)
	}
	rows, err := s.pool.Query(ctx, `SELECT a.id::text, a.patient_id::text, a.starts_at, a.completed_at
		FROM appointments a JOIN patients p ON p.id = a.patient_id AND p.facility_id = a.facility_id
		WHERE a.facility_id = $1 AND a.status = 'done' AND a.kind <> 'open' AND a.starts_at >= $2 AND a.starts_at < $3 AND `+nikOK+`
		ORDER BY a.starts_at, a.id LIMIT $4`, facilityID, from, to, domain.MaxVisits+1)
	if err != nil {
		return domain.FHIRData{}, fmt.Errorf("fhir visits: %w", err)
	}
	defer rows.Close()
	index := map[string]int{}
	patientIDs := map[string]bool{}
	for rows.Next() {
		var v domain.FHIRVisit
		if err := rows.Scan(&v.ID, &v.PatientID, &v.Start, &v.End); err != nil {
			return domain.FHIRData{}, fmt.Errorf("fhir visits: %w", err)
		}
		index[v.ID] = len(out.Visits)
		out.Visits = append(out.Visits, v)
		patientIDs[v.PatientID] = true
	}
	if err := rows.Err(); err != nil {
		return domain.FHIRData{}, fmt.Errorf("fhir visits: %w", err)
	}
	if len(out.Visits) > domain.MaxVisits {
		return domain.FHIRData{}, domain.ErrTooMany
	}
	if len(out.Visits) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(patientIDs))
	for id := range patientIDs {
		ids = append(ids, id)
	}
	prows, err := s.pool.Query(ctx, `SELECT p.id::text, p.nik, p.full_name, p.sex, to_char(p.birth_date, 'YYYY-MM-DD') FROM patients p
		WHERE p.facility_id = $1 AND p.id = ANY($2::uuid[]) ORDER BY p.id`, facilityID, ids)
	if err != nil {
		return domain.FHIRData{}, fmt.Errorf("fhir patients: %w", err)
	}
	defer prows.Close()
	for prows.Next() {
		var p domain.FHIRPatient
		if err := prows.Scan(&p.ID, &p.NIK, &p.Name, &p.Sex, &p.BirthDate); err != nil {
			return domain.FHIRData{}, fmt.Errorf("fhir patients: %w", err)
		}
		out.Patients = append(out.Patients, p)
	}
	if err := prows.Err(); err != nil {
		return domain.FHIRData{}, fmt.Errorf("fhir patients: %w", err)
	}
	visitIDs := make([]string, 0, len(out.Visits))
	for _, v := range out.Visits {
		visitIDs = append(visitIDs, v.ID)
	}
	drows, err := s.pool.Query(ctx, `SELECT d.id::text, d.appointment_id::text, d.code FROM diagnoses d
		WHERE d.facility_id = $1 AND d.appointment_id = ANY($2::uuid[]) AND d.code IS NOT NULL AND d.removed_at IS NULL ORDER BY d.kind DESC, d.created_at, d.id`, facilityID, visitIDs)
	if err != nil {
		return domain.FHIRData{}, fmt.Errorf("fhir diagnoses: %w", err)
	}
	defer drows.Close()
	for drows.Next() {
		var d domain.FHIRDiagnosis
		var visit string
		if err := drows.Scan(&d.ID, &visit, &d.Code); err != nil {
			return domain.FHIRData{}, fmt.Errorf("fhir diagnoses: %w", err)
		}
		i := index[visit]
		out.Visits[i].Diagnoses = append(out.Visits[i].Diagnoses, d)
	}
	return out, drows.Err()
}

// FHIRImmunizations implements domain.Store: not voided doses given in the range to patients with a NIK.
func (s *Postgres) FHIRImmunizations(ctx context.Context, facilityID, from, to string) (domain.FHIRImmunizationData, error) {
	var out domain.FHIRImmunizationData
	const inRange = `d.facility_id = $1 AND d.void_at IS NULL AND d.given_on BETWEEN $2::date AND $3::date`
	if err := s.pool.QueryRow(ctx, `SELECT count(DISTINCT d.patient_id) FROM immunization_doses d JOIN patients p ON p.id = d.patient_id AND p.facility_id = d.facility_id
		WHERE `+inRange+` AND NOT COALESCE(`+nikOK+`, false)`, facilityID, from, to).Scan(&out.SkippedPatients); err != nil {
		return domain.FHIRImmunizationData{}, fmt.Errorf("fhir immunization skipped: %w", err)
	}
	rows, err := s.pool.Query(ctx, `SELECT d.id::text, d.patient_id::text, d.code, COALESCE(d.custom_name, ''), to_char(d.given_on, 'YYYY-MM-DD'), d.batch_no,
			COALESCE(to_char(d.expiry, 'YYYY-MM-DD'), ''), d.site
		FROM immunization_doses d JOIN patients p ON p.id = d.patient_id AND p.facility_id = d.facility_id
		WHERE `+inRange+` AND `+nikOK+` ORDER BY d.given_on, d.created_at, d.id LIMIT $4`, facilityID, from, to, domain.MaxVisits+1)
	if err != nil {
		return domain.FHIRImmunizationData{}, fmt.Errorf("fhir immunizations: %w", err)
	}
	defer rows.Close()
	patientIDs := map[string]bool{}
	for rows.Next() {
		var d domain.FHIRDose
		if err := rows.Scan(&d.ID, &d.PatientID, &d.Code, &d.Custom, &d.Date, &d.BatchNo, &d.Expiry, &d.Site); err != nil {
			return domain.FHIRImmunizationData{}, fmt.Errorf("fhir immunizations: %w", err)
		}
		out.Doses = append(out.Doses, d)
		patientIDs[d.PatientID] = true
	}
	if err := rows.Err(); err != nil {
		return domain.FHIRImmunizationData{}, fmt.Errorf("fhir immunizations: %w", err)
	}
	if len(out.Doses) > domain.MaxVisits {
		return domain.FHIRImmunizationData{}, domain.ErrTooMany
	}
	if len(out.Doses) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(patientIDs))
	for id := range patientIDs {
		ids = append(ids, id)
	}
	prows, err := s.pool.Query(ctx, `SELECT p.id::text, p.nik, p.full_name, p.sex, to_char(p.birth_date, 'YYYY-MM-DD') FROM patients p
		WHERE p.facility_id = $1 AND p.id = ANY($2::uuid[]) ORDER BY p.id`, facilityID, ids)
	if err != nil {
		return domain.FHIRImmunizationData{}, fmt.Errorf("fhir immunization patients: %w", err)
	}
	defer prows.Close()
	for prows.Next() {
		var p domain.FHIRPatient
		if err := prows.Scan(&p.ID, &p.NIK, &p.Name, &p.Sex, &p.BirthDate); err != nil {
			return domain.FHIRImmunizationData{}, fmt.Errorf("fhir immunization patients: %w", err)
		}
		out.Patients = append(out.Patients, p)
	}
	return out, prows.Err()
}

// Visits implements domain.Store. A visit is BPJS when the patient has a BPJS number or the BPJS payment type.
func (s *Postgres) Visits(ctx context.Context, facilityID string, from, to time.Time) ([]domain.VisitRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT doctor_id, doctor, payer, visits FROM (
			SELECT a.doctor_user_id::text AS doctor_id, COALESCE(u.full_name, '') AS doctor,
				CASE WHEN p.id IS NULL THEN 'Unknown' WHEN p.payment_type = 'bpjs' OR COALESCE(p.bpjs_number, '') <> '' THEN 'BPJS' ELSE 'Private' END AS payer, count(*)::int AS visits
			FROM appointments a
			LEFT JOIN patients p ON p.id = a.patient_id AND p.facility_id = a.facility_id
			LEFT JOIN users u ON u.id = a.doctor_user_id
			WHERE a.facility_id = $1 AND a.status = 'done' AND a.kind <> 'open' AND a.starts_at >= $2 AND a.starts_at < $3
			GROUP BY a.doctor_user_id, u.full_name, payer) r
		ORDER BY lower(doctor), doctor_id, CASE payer WHEN 'BPJS' THEN 1 WHEN 'Private' THEN 2 ELSE 3 END`, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("visit report: %w", err)
	}
	defer rows.Close()
	var out []domain.VisitRow
	for rows.Next() {
		var r domain.VisitRow
		if err := rows.Scan(&r.DoctorID, &r.Doctor, &r.Payer, &r.Visits); err != nil {
			return nil, fmt.Errorf("visit report: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Evidence implements domain.Store.
func (s *Postgres) Evidence(ctx context.Context, facilityID string) (domain.Evidence, error) {
	var e domain.Evidence
	err := s.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM immunization_doses WHERE facility_id = $1 AND void_at IS NULL),
		(SELECT count(*) FROM pregnancies WHERE facility_id = $1),
		(SELECT count(*) FROM incidents WHERE facility_id = $1),
		(SELECT count(*) FROM incidents WHERE facility_id = $1 AND status <> 'closed'),
		(SELECT count(*) FROM hand_hygiene_audits WHERE facility_id = $1),
		(SELECT count(*) FROM patients p WHERE p.facility_id = $1 AND p.archived_at IS NULL AND `+nikOK+`),
		(SELECT count(*) FROM patients p WHERE p.facility_id = $1 AND p.archived_at IS NULL)`, facilityID).
		Scan(&e.VaccineDoses, &e.PregnancyRecords, &e.Incidents, &e.OpenIncidents, &e.HandHygieneAudits, &e.PatientsWithNIK, &e.Patients)
	if err != nil {
		return domain.Evidence{}, fmt.Errorf("evidence: %w", err)
	}
	return e, nil
}
