// Package store persists immunization doses.
package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/immunization/domain"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const cols = `d.id::text, d.facility_id::text, d.patient_id::text, d.code, COALESCE(d.custom_name, ''), to_char(d.given_on, 'YYYY-MM-DD'), d.batch_no,
	to_char(d.expiry, 'YYYY-MM-DD'), d.site, d.vaccinator, COALESCE(d.reaction_severity, ''), COALESCE(d.reaction_note, ''), d.consent_id::text,
	COALESCE(d.lot_id::text, ''), d.void_at, COALESCE(vb.full_name, ''), COALESCE(d.void_reason, ''), d.created_by::text, d.created_at, f.name`

const from = ` FROM immunization_doses d JOIN facilities f ON f.id = d.facility_id LEFT JOIN users vb ON vb.id = d.void_by`

func scan(row pgx.Row) (domain.Record, error) {
	var r domain.Record
	var sev, note, voidBy, voidReason string
	var voidAt *time.Time
	if err := row.Scan(&r.ID, &r.FacilityID, &r.PatientID, &r.Code, &r.Custom, &r.Date, &r.BatchNo, &r.Expiry, &r.Site, &r.Vaccinator, &sev, &note,
		&r.ConsentID, &r.LotID, &voidAt, &voidBy, &voidReason, &r.CreatedBy, &r.CreatedAt, &r.FacilityName); err != nil {
		return domain.Record{}, err
	}
	if sev != "" {
		r.Reaction = &domain.Reaction{Severity: sev, Note: note}
	}
	if voidAt != nil {
		r.Void = &domain.Void{At: *voidAt, By: voidBy, Reason: voidReason}
	}
	return r, nil
}

// Create inserts the dose.
func (s *Postgres) Create(ctx context.Context, r domain.Record) (domain.Record, error) {
	var custom, lot *string
	if r.Custom != "" {
		custom = &r.Custom
	}
	if r.LotID != "" {
		lot = &r.LotID
	}
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO immunization_doses (facility_id, patient_id, code, custom_name, given_on, batch_no, expiry, site, vaccinator, consent_id, lot_id, created_by)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5::date, $6, $7::date, $8, $9, $10::uuid, $11::uuid, $12::uuid) RETURNING id::text`,
		r.FacilityID, r.PatientID, r.Code, custom, r.Date, r.BatchNo, r.Expiry, r.Site, r.Vaccinator, r.ConsentID, lot, r.CreatedBy).Scan(&id)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return domain.Record{}, domain.ErrDoseAlreadyGiven
	}
	if err != nil {
		return domain.Record{}, fmt.Errorf("create immunization dose: %w", err)
	}
	return s.Get(ctx, r.FacilityID, id)
}

// Get returns one dose of the facility, voided or not.
func (s *Postgres) Get(ctx context.Context, facilityID, id string) (domain.Record, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.Record{}, domain.ErrDoseNotFound
	}
	r, err := scan(s.pool.QueryRow(ctx, `SELECT `+cols+from+` WHERE d.facility_id = $1 AND d.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Record{}, domain.ErrDoseNotFound
	}
	if err != nil {
		return domain.Record{}, fmt.Errorf("get immunization dose: %w", err)
	}
	return r, nil
}

// List returns the patient's doses of the facility, oldest first.
func (s *Postgres) List(ctx context.Context, facilityID, patientID string, includeVoided bool) ([]domain.Record, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(patientID) {
		return []domain.Record{}, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+cols+from+` WHERE d.facility_id = $1 AND d.patient_id = $2 AND ($3 OR d.void_at IS NULL) ORDER BY d.given_on, d.created_at LIMIT 200`,
		facilityID, patientID, includeVoided)
	if err != nil {
		return nil, fmt.Errorf("list immunization doses: %w", err)
	}
	defer rows.Close()
	out := []domain.Record{}
	for rows.Next() {
		r, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("scan immunization dose: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Void marks the dose voided.
func (s *Postgres) Void(ctx context.Context, facilityID, id, userID, reason string, at time.Time) (domain.Record, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.Record{}, domain.ErrDoseNotFound
	}
	tag, err := s.pool.Exec(ctx, `UPDATE immunization_doses SET void_at = $3, void_by = $4::uuid, void_reason = $5 WHERE facility_id = $1 AND id = $2 AND void_at IS NULL`,
		facilityID, id, at, userID, reason)
	if err != nil {
		return domain.Record{}, fmt.Errorf("void immunization dose: %w", err)
	}
	r, err := s.Get(ctx, facilityID, id)
	if err != nil {
		return domain.Record{}, err
	}
	if tag.RowsAffected() == 0 {
		return domain.Record{}, domain.ErrAlreadyVoided
	}
	return r, nil
}

// SetReaction stores the reaction of a dose that is not voided.
func (s *Postgres) SetReaction(ctx context.Context, facilityID, id string, re domain.Reaction) (domain.Record, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.Record{}, domain.ErrDoseNotFound
	}
	tag, err := s.pool.Exec(ctx, `UPDATE immunization_doses SET reaction_severity = $3, reaction_note = $4 WHERE facility_id = $1 AND id = $2 AND void_at IS NULL`,
		facilityID, id, re.Severity, re.Note)
	if err != nil {
		return domain.Record{}, fmt.Errorf("store reaction: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.Record{}, domain.ErrDoseNotFound
	}
	return s.Get(ctx, facilityID, id)
}

// Children returns the facility's active patients born on or after a date, with their non-voided doses of the facility.
func (s *Postgres) Children(ctx context.Context, facilityID, bornOnOrAfter, afterName, afterID string, limit int) ([]domain.Candidate, error) {
	if !uuidRe.MatchString(facilityID) {
		return []domain.Candidate{}, nil
	}
	args := []any{facilityID, bornOnOrAfter}
	cond := ""
	if afterID != "" {
		if !uuidRe.MatchString(afterID) {
			return []domain.Candidate{}, nil
		}
		args = append(args, afterName, afterID)
		cond = ` AND (lower(p.full_name), p.id) >= ($3, $4::uuid)`
	}
	args = append(args, limit)
	rows, err := s.pool.Query(ctx, `SELECT p.id::text, p.full_name, to_char(p.birth_date, 'YYYY-MM-DD'), lower(p.full_name) FROM patients p
		WHERE p.facility_id = $1 AND p.archived_at IS NULL AND p.birth_date >= $2::date`+cond+
		fmt.Sprintf(` ORDER BY lower(p.full_name), p.id LIMIT $%d`, len(args)), args...)
	if err != nil {
		return nil, fmt.Errorf("list children: %w", err)
	}
	defer rows.Close()
	out := []domain.Candidate{}
	ids := []string{}
	at := map[string]int{}
	for rows.Next() {
		var c domain.Candidate
		if err := rows.Scan(&c.PatientID, &c.Name, &c.BirthDate, &c.SortKey); err != nil {
			return nil, fmt.Errorf("scan child: %w", err)
		}
		at[c.PatientID] = len(out)
		ids = append(ids, c.PatientID)
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list children: %w", err)
	}
	if len(ids) == 0 {
		return out, nil
	}
	drows, err := s.pool.Query(ctx, `SELECT `+cols+from+` WHERE d.facility_id = $1 AND d.patient_id = ANY($2::uuid[]) AND d.void_at IS NULL ORDER BY d.given_on, d.created_at`, facilityID, ids)
	if err != nil {
		return nil, fmt.Errorf("list children doses: %w", err)
	}
	defer drows.Close()
	for drows.Next() {
		r, err := scan(drows)
		if err != nil {
			return nil, fmt.Errorf("scan child dose: %w", err)
		}
		i := at[r.PatientID]
		out[i].Records = append(out[i].Records, r)
	}
	return out, drows.Err()
}

// maxRegisterRows bounds one export; a year of a facility's doses is far below it.
const maxRegisterRows = 100000

// Register returns the non-voided doses given from the first date to the second, with the patient's identity.
func (s *Postgres) Register(ctx context.Context, facilityID, fromDate, toDate string) ([]domain.RegisterRow, error) {
	if !uuidRe.MatchString(facilityID) {
		return []domain.RegisterRow{}, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+cols+`, p.mrn, p.full_name, to_char(p.birth_date, 'YYYY-MM-DD'), p.sex`+from+` JOIN patients p ON p.id = d.patient_id AND p.facility_id = d.facility_id
		WHERE d.facility_id = $1 AND d.void_at IS NULL AND d.given_on BETWEEN $2::date AND $3::date ORDER BY d.given_on, p.full_name, d.created_at, d.id LIMIT $4`,
		facilityID, fromDate, toDate, maxRegisterRows)
	if err != nil {
		return nil, fmt.Errorf("immunization register: %w", err)
	}
	defer rows.Close()
	out := []domain.RegisterRow{}
	for rows.Next() {
		var rr domain.RegisterRow
		var sev, note, voidBy, voidReason string
		var voidAt *time.Time
		r := &rr.Record
		if err := rows.Scan(&r.ID, &r.FacilityID, &r.PatientID, &r.Code, &r.Custom, &r.Date, &r.BatchNo, &r.Expiry, &r.Site, &r.Vaccinator, &sev, &note,
			&r.ConsentID, &r.LotID, &voidAt, &voidBy, &voidReason, &r.CreatedBy, &r.CreatedAt, &r.FacilityName, &rr.MRN, &rr.PatientName, &rr.BirthDate, &rr.Sex); err != nil {
			return nil, fmt.Errorf("scan register: %w", err)
		}
		if sev != "" {
			r.Reaction = &domain.Reaction{Severity: sev}
		}
		out = append(out, rr)
	}
	return out, rows.Err()
}
