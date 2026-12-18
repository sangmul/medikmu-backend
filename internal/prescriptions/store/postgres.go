// Package store is the PostgreSQL implementation of the prescriptions module's ports. Every query filters by
// facility_id: that is the tenant boundary.
//
// Transactions only ever use their own connection: anything that needs the pool (re-reading the saved row) happens
// after the transaction has ended, because a transaction holds one connection and asking the pool for a second one
// meanwhile deadlocks a small pool under concurrency (store_test.go runs these paths on a 2-connection pool).
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

// Postgres implements domain.Store on a pgx pool.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a Postgres-backed store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const rxCols = `p.id::text, COALESCE(p.number, ''), p.status, p.patient_id::text, pt.full_name, pt.mrn, to_char(pt.birth_date, 'YYYY-MM-DD'),
	COALESCE(p.appointment_id::text, ''), p.doctor_user_id::text, COALESCE(u.full_name, ''), p.weight_kg::float8, COALESCE(p.weight_source, ''),
	COALESCE(p.destination_kind, ''), COALESCE(p.pharmacy_facility_id::text, ''), COALESCE(p.pharmacy_name, ''),
	p.created_at, p.updated_at, p.signed_at, p.voided_at, COALESCE(p.void_reason, ''),
	p.sent_at, COALESCE(vu.full_name, ''), p.verified_at, p.ready_at, COALESCE(p.return_reason, ''), COALESCE(p.pharmacy_note, ''), p.collected_at,
	CASE p.collected_by_kind WHEN 'other' THEN COALESCE(p.collector_name, '') WHEN 'patient_or_guardian' THEN pt.full_name ELSE '' END`

const rxFrom = `
	FROM prescriptions p
	JOIN patients pt ON pt.id = p.patient_id AND pt.facility_id = p.facility_id
	LEFT JOIN users u ON u.id = p.doctor_user_id
	LEFT JOIN users vu ON vu.id = p.verified_by`

const itemCols = `id::text, COALESCE(medicine_code, ''), name, COALESCE(strength, ''), dose, frequency, doses_per_day::int, duration,
	COALESCE(quantity, ''), quantity_count, COALESCE(instructions, ''), compound`

func scanPrescription(row pgx.Row) (domain.Prescription, error) {
	var p domain.Prescription
	var kind, pharmacyID, pharmacyName string
	err := row.Scan(&p.ID, &p.Number, &p.Status, &p.Patient.ID, &p.Patient.FullName, &p.Patient.MRN, &p.Patient.BirthDate, &p.VisitID, &p.Doctor.ID, &p.Doctor.FullName,
		&p.WeightKg, &p.WeightSource, &kind, &pharmacyID, &pharmacyName, &p.CreatedAt, &p.UpdatedAt, &p.SignedAt, &p.VoidedAt, &p.VoidReason,
		&p.SentAt, &p.VerifiedByName, &p.VerifiedAt, &p.ReadyAt, &p.ReturnReason, &p.PharmacyNote, &p.CollectedAt, &p.CollectedByName)
	if err != nil {
		return p, err
	}
	p.CreatedAt, p.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
	utc(&p.SignedAt)
	utc(&p.VoidedAt)
	utc(&p.SentAt)
	utc(&p.VerifiedAt)
	utc(&p.ReadyAt)
	utc(&p.CollectedAt)
	if kind != "" {
		p.Destination = &domain.Destination{Kind: kind, PharmacyID: pharmacyID, PharmacyName: pharmacyName}
	}
	return p, nil
}

func utc(t **time.Time) {
	if *t != nil {
		u := (*t).UTC()
		*t = &u
	}
}

func scanItem(row pgx.Row) (domain.Item, error) {
	var it domain.Item
	var perDay *int
	var raw []byte
	if err := row.Scan(&it.ID, &it.MedicineCode, &it.Name, &it.Strength, &it.Dose, &it.Frequency, &perDay, &it.Duration, &it.Quantity, &it.QuantityCount,
		&it.Instructions, &raw); err != nil {
		return it, err
	}
	it.DosesPerDay = perDay
	if raw != nil {
		var c domain.Compound
		if err := json.Unmarshal(raw, &c); err != nil {
			return it, fmt.Errorf("compound of item %s: %w", it.ID, err)
		}
		it.Compound = &c
	}
	return it, nil
}

// Get returns one prescription of the facility with its items and status history.
func (s *Postgres) Get(ctx context.Context, facilityID, id string) (domain.Prescription, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.Prescription{}, domain.ErrNotFound
	}
	p, err := scanPrescription(s.pool.QueryRow(ctx, `SELECT `+rxCols+rxFrom+` WHERE p.facility_id = $1 AND p.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Prescription{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Prescription{}, err
	}
	p.Items = []domain.Item{}
	rows, err := s.pool.Query(ctx, `SELECT `+itemCols+` FROM prescription_items WHERE facility_id = $1 AND prescription_id = $2 ORDER BY position`, facilityID, id)
	if err != nil {
		return domain.Prescription{}, err
	}
	defer rows.Close()
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return domain.Prescription{}, err
		}
		p.Items = append(p.Items, it)
	}
	if err := rows.Err(); err != nil {
		return domain.Prescription{}, err
	}
	rows.Close()
	p.History = []domain.StatusEvent{}
	ev, err := s.pool.Query(ctx, `SELECT status, at FROM prescription_events WHERE prescription_id = $1 ORDER BY id`, id) // the pharmacy's steps carry its own facility id
	if err != nil {
		return domain.Prescription{}, err
	}
	defer ev.Close()
	for ev.Next() {
		var e domain.StatusEvent
		if err := ev.Scan(&e.Status, &e.At); err != nil {
			return domain.Prescription{}, err
		}
		e.At = e.At.UTC()
		p.History = append(p.History, e)
	}
	return p, ev.Err()
}

func insertItems(ctx context.Context, tx pgx.Tx, facilityID, rxID string, items []domain.Item) error {
	for i, it := range items {
		var compound any
		if it.Compound != nil {
			b, err := json.Marshal(it.Compound)
			if err != nil {
				return err
			}
			compound = b
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO prescription_items (prescription_id, facility_id, position, medicine_code, name, strength, dose, frequency, doses_per_day,
			                                duration, quantity, quantity_count, instructions, compound)
			VALUES ($1, $2, $3, NULLIF($4, ''), $5, NULLIF($6, ''), $7, $8, $9, $10, NULLIF($11, ''), $12, NULLIF($13, ''), $14)`,
			rxID, facilityID, i, it.MedicineCode, it.Name, it.Strength, it.Dose, it.Frequency, it.DosesPerDay, it.Duration, it.Quantity,
			it.QuantityCount, it.Instructions, compound); err != nil {
			return err
		}
	}
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// CreateDraft inserts the draft and its items in one transaction.
func (s *Postgres) CreateDraft(ctx context.Context, facilityID string, in domain.NewDraft) (domain.Prescription, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(in.PatientID) || (in.VisitID != "" && !uuidRe.MatchString(in.VisitID)) {
		return domain.Prescription{}, domain.ErrNotFound
	}
	id, err := s.createTx(ctx, facilityID, in)
	if err != nil {
		return domain.Prescription{}, err
	}
	return s.Get(ctx, facilityID, id) // after the transaction: it uses the pool
}

func (s *Postgres) createTx(ctx context.Context, facilityID string, in domain.NewDraft) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	at := in.At.UTC()
	// The patient and the visit must belong to the facility (and the visit to the patient): no row is inserted otherwise.
	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO prescriptions (facility_id, patient_id, appointment_id, doctor_user_id, weight_kg, weight_source, created_at, updated_at)
		SELECT $1, p.id, a.id, $4, $5, NULLIF($6, ''), $7, $7
		FROM patients p
		LEFT JOIN appointments a ON a.id = $3::uuid AND a.facility_id = $1 AND a.patient_id = p.id
		WHERE p.id = $2 AND p.facility_id = $1 AND ($3::uuid IS NULL OR a.id IS NOT NULL)
		RETURNING id::text`,
		facilityID, in.PatientID, nullable(in.VisitID), in.DoctorID, in.WeightKg, in.WeightSource, at).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if err := insertItems(ctx, tx, facilityID, id, in.Items); err != nil {
		return "", err
	}
	return id, tx.Commit(ctx)
}

// ReplaceDraft replaces visit, weight and items of a draft in one transaction.
func (s *Postgres) ReplaceDraft(ctx context.Context, facilityID, id string, in domain.DraftContent) (domain.Prescription, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) || (in.VisitID != "" && !uuidRe.MatchString(in.VisitID)) {
		return domain.Prescription{}, domain.ErrNotFound
	}
	if err := s.replaceTx(ctx, facilityID, id, in); err != nil {
		return domain.Prescription{}, err
	}
	return s.Get(ctx, facilityID, id) // after the transaction: it uses the pool
}

func (s *Postgres) replaceTx(ctx context.Context, facilityID, id string, in domain.DraftContent) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	status, _, err := lock(ctx, tx, facilityID, id)
	if err != nil {
		return err
	}
	if status != domain.StatusDraft && status != domain.StatusReturnedToDoctor { // a returned prescription is corrected by its doctor
		return domain.ErrSigned
	}
	tag, err := tx.Exec(ctx, `
		UPDATE prescriptions r SET appointment_id = a.id, weight_kg = $4, weight_source = NULLIF($5, ''), updated_at = $6
		FROM (SELECT $1::uuid AS facility_id, $2::uuid AS id) k
		LEFT JOIN appointments a ON a.id = $3::uuid AND a.facility_id = k.facility_id
		WHERE r.facility_id = k.facility_id AND r.id = k.id AND ($3::uuid IS NULL OR (a.id IS NOT NULL AND a.patient_id = r.patient_id))`,
		facilityID, id, nullable(in.VisitID), in.WeightKg, in.WeightSource, in.At.UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound // the visit is not a visit of this patient in this facility
	}
	if _, err := tx.Exec(ctx, `DELETE FROM prescription_items WHERE facility_id = $1 AND prescription_id = $2`, facilityID, id); err != nil {
		return err
	}
	if err := insertItems(ctx, tx, facilityID, id, in.Items); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// lock reads and locks the row of a prescription of the facility for the rest of the transaction.
func lock(ctx context.Context, tx pgx.Tx, facilityID, id string) (status string, updatedAt time.Time, err error) {
	err = tx.QueryRow(ctx, `SELECT status, updated_at FROM prescriptions WHERE facility_id = $1 AND id = $2 FOR UPDATE`, facilityID, id).Scan(&status, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, domain.ErrNotFound
	}
	return status, updatedAt.UTC(), err
}

// DeleteDraft deletes a draft; the items and events go with it.
func (s *Postgres) DeleteDraft(ctx context.Context, facilityID, id string) error {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM prescriptions WHERE facility_id = $1 AND id = $2 AND status = 'draft'`, facilityID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM prescriptions WHERE facility_id = $1 AND id = $2)`, facilityID, id).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return domain.ErrSigned
	}
	return domain.ErrNotFound
}

// Sign signs a draft and allocates its number in one transaction. The counter row is locked until the transaction
// ends, so concurrent signatures of a facility queue up on it: numbers are unique, and gapless because a rolled back
// signature rolls the counter back with it.
func (s *Postgres) Sign(ctx context.Context, facilityID, id string, in domain.SignInput) (string, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return "", domain.ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	status, updatedAt, err := lock(ctx, tx, facilityID, id)
	if err != nil {
		return "", err
	}
	if status != domain.StatusDraft {
		return "", domain.ErrSigned
	}
	if !updatedAt.Equal(in.ExpectedUpdatedAt.UTC()) {
		return "", domain.ErrChanged
	}
	at := in.At.UTC()
	var year int
	if err := tx.QueryRow(ctx, `SELECT EXTRACT(year FROM ($1::timestamptz AT TIME ZONE timezone))::int FROM facilities WHERE id = $2`, at, facilityID).Scan(&year); err != nil {
		return "", err
	}
	var seq int
	if err := tx.QueryRow(ctx, `
		INSERT INTO prescription_counters (facility_id, year, last_value) VALUES ($1, $2, 1)
		ON CONFLICT (facility_id, year) DO UPDATE SET last_value = prescription_counters.last_value + 1
		RETURNING last_value`, facilityID, year).Scan(&seq); err != nil {
		return "", err
	}
	number := fmt.Sprintf("RX-%02d-%06d", year%100, seq)
	issues := in.Safety
	if issues == nil {
		issues = []domain.SafetyIssue{}
	}
	snapshot, err := json.Marshal(issues)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE prescriptions SET number = $3, status = $4, destination_kind = $5, pharmacy_facility_id = $6, pharmacy_name = $7,
		       safety_snapshot = $8, signed_at = $9, updated_at = $9, sent_at = CASE WHEN $4::text = 'sent_to_pharmacy' THEN $9::timestamptz END
		WHERE facility_id = $1 AND id = $2`,
		facilityID, id, number, in.Status, in.Destination.Kind, nullable(in.Destination.PharmacyID), nullable(in.Destination.PharmacyName), snapshot, at); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO prescription_events (prescription_id, facility_id, status, at, actor_id) VALUES ($1, $2, $3, $4, $5)`,
		id, facilityID, in.Status, at, in.ActorID); err != nil {
		return "", err
	}
	return number, tx.Commit(ctx)
}

// Void marks a signed prescription void unless the pharmacy has started or the patient collected it.
func (s *Postgres) Void(ctx context.Context, facilityID, id string, in domain.VoidInput) error {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	status, _, err := lock(ctx, tx, facilityID, id)
	if err != nil {
		return err
	}
	switch status {
	case domain.StatusDraft:
		return domain.ErrNotSigned
	case domain.StatusVoid:
		return domain.ErrAlreadyVoid
	case domain.StatusCollected:
		return domain.ErrCollected
	case domain.StatusPreparing, domain.StatusReadyForPickup:
		return domain.ErrInPreparation
	}
	at := in.At.UTC()
	if _, err := tx.Exec(ctx, `UPDATE prescriptions SET status = 'void', voided_at = $3, voided_by = $4, void_reason = $5, updated_at = $3
		WHERE facility_id = $1 AND id = $2`, facilityID, id, at, in.ActorID, in.Reason); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO prescription_events (prescription_id, facility_id, status, at, actor_id) VALUES ($1, $2, 'void', $3, $4)`,
		id, facilityID, at, in.ActorID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// List returns a page of summaries, newest first, with one extra row when there is a next page.
func (s *Postgres) List(ctx context.Context, facilityID string, f domain.ListFilter) ([]domain.Summary, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(f.ViewerID) {
		return nil, nil
	}
	var cursorAt *time.Time
	cursorID := "00000000-0000-0000-0000-000000000000"
	if f.Cursor != nil {
		at := f.Cursor.At.UTC()
		cursorAt, cursorID = &at, f.Cursor.ID
	}
	statuses := f.Statuses
	if statuses == nil {
		statuses = []string{}
	}
	rows, err := s.pool.Query(ctx, `
		SELECT p.id::text, COALESCE(p.number, ''), p.status, p.patient_id::text, pt.full_name,
		       COALESCE((SELECT string_agg(i.name, ', ' ORDER BY i.position) FROM prescription_items i WHERE i.prescription_id = p.id AND i.facility_id = p.facility_id), ''),
		       p.signed_at, COALESCE(p.pharmacy_name, ''), p.created_at
		FROM prescriptions p
		JOIN patients pt ON pt.id = p.patient_id AND pt.facility_id = p.facility_id
		JOIN facilities f ON f.id = p.facility_id
		WHERE p.facility_id = $1
		  AND (p.status <> 'draft' OR p.doctor_user_id = $2)
		  AND ($3::text = '' OR p.doctor_user_id = $3::uuid)
		  AND ($4::text = '' OR p.patient_id = $4::uuid)
		  AND ($5::text = '' OR p.appointment_id = $5::uuid)
		  AND (cardinality($6::text[]) = 0 OR p.status = ANY($6))
		  AND ($7::text = '' OR p.created_at >= ($7::date)::timestamp AT TIME ZONE f.timezone)
		  AND ($8::text = '' OR p.created_at < (($8::date) + 1)::timestamp AT TIME ZONE f.timezone)
		  AND ($9::timestamptz IS NULL OR (p.created_at, p.id) < ($9, $10::uuid))
		ORDER BY p.created_at DESC, p.id DESC LIMIT $11`,
		facilityID, f.ViewerID, f.DoctorID, f.PatientID, f.VisitID, statuses, f.From, f.To, cursorAt, cursorID, f.Limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Summary
	for rows.Next() {
		var r domain.Summary
		if err := rows.Scan(&r.ID, &r.Number, &r.Status, &r.PatientID, &r.PatientName, &r.ItemsSummary, &r.SignedAt, &r.DestinationName, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.CreatedAt = r.CreatedAt.UTC()
		utc(&r.SignedAt)
		out = append(out, r)
	}
	return out, rows.Err()
}

// CurrentMedicines returns the lines of the patient's signed, not void prescriptions signed since the given time.
func (s *Postgres) CurrentMedicines(ctx context.Context, facilityID, patientID string, since time.Time) ([]domain.MedicineRow, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(patientID) {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT p.id::text, p.signed_at, (p.signed_at AT TIME ZONE f.timezone)::date::text,
		       i.id::text, COALESCE(i.medicine_code, ''), i.name, COALESCE(i.strength, ''), i.dose, i.frequency, i.doses_per_day::int, i.duration,
		       COALESCE(i.quantity, ''), i.quantity_count, COALESCE(i.instructions, ''), i.compound
		FROM prescriptions p
		JOIN facilities f ON f.id = p.facility_id
		JOIN prescription_items i ON i.prescription_id = p.id AND i.facility_id = p.facility_id
		WHERE p.facility_id = $1 AND p.patient_id = $2 AND p.status NOT IN ('draft', 'void') AND p.signed_at >= $3
		ORDER BY p.signed_at DESC, p.id DESC, i.position
		LIMIT $4`, facilityID, patientID, since.UTC(), domain.MaxMedicationRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.MedicineRow
	for rows.Next() {
		var r domain.MedicineRow
		var perDay *int
		var raw []byte
		it := &r.Item
		if err := rows.Scan(&r.PrescriptionID, &r.SignedAt, &r.SinceDate, &it.ID, &it.MedicineCode, &it.Name, &it.Strength, &it.Dose, &it.Frequency, &perDay,
			&it.Duration, &it.Quantity, &it.QuantityCount, &it.Instructions, &raw); err != nil {
			return nil, err
		}
		it.DosesPerDay = perDay
		r.SignedAt = r.SignedAt.UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// IDsForVisit lists the signed, not void prescriptions of a visit, oldest first.
func (s *Postgres) IDsForVisit(ctx context.Context, facilityID, visitID string) ([]string, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(visitID) {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text FROM prescriptions
		WHERE facility_id = $1 AND appointment_id = $2 AND status NOT IN ('draft', 'void')
		ORDER BY created_at, id`, facilityID, visitID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
