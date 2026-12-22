package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/emergency/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/db"
)

var _ domain.MedStore = (*Postgres)(nil)

type medTx struct {
	tx       pgx.Tx
	facility string
	caseID   string
	c        domain.CaseLock
}

func (m *medTx) Case() domain.CaseLock { return m.c }

// InTx locks the case row and runs fn in one transaction; the context given to fn carries it (db.WithTx) so the other modules join it.
func (s *Postgres) InTx(ctx context.Context, facilityID, caseID string, fn func(ctx context.Context, tx domain.MedTx) error) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var c domain.CaseLock
		err := tx.QueryRow(ctx, `SELECT id::text, number, status, seen_at, COALESCE(patient_id::text, ''), name, age, COALESCE(attended_by::text, ''), attended_name
			FROM er_cases WHERE facility_id = $1::uuid AND id = $2::uuid FOR UPDATE`, facilityID, caseID).
			Scan(&c.ID, &c.Number, &c.Status, &c.SeenAt, &c.PatientID, &c.Name, &c.Age, &c.AttendedByID, &c.AttendedBy)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrCaseNotFound
		}
		if err != nil {
			return fmt.Errorf("lock case: %w", err)
		}
		return fn(db.WithTx(ctx, tx), &medTx{tx: tx, facility: facilityID, caseID: caseID, c: c})
	})
}

func (m *medTx) Insert(ctx context.Context, n domain.NewMedication) (domain.Medication, error) {
	var witnessID, witnessName *string
	if n.Witness != nil {
		witnessID, witnessName = &n.Witness.UserID, &n.Witness.FullName
	}
	out := domain.Medication{CaseID: m.caseID, ProductID: n.ProductID, Name: n.Name, Strength: n.Strength, Unit: n.Unit, Qty: n.Qty, UnitPrice: n.UnitPrice,
		Allocations: n.Allocations, At: n.At, By: n.By, Witness: n.Witness, Note: n.Note}
	err := m.tx.QueryRow(ctx, `INSERT INTO er_medications (facility_id, case_id, product_id, name, strength, unit, qty, unit_price, at, by_user_id, by_name, witness_user_id, witness_name, note)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7, $8, $9, $10::uuid, $11, $12::uuid, $13, $14) RETURNING id::text`,
		m.facility, m.caseID, n.ProductID, n.Name, n.Strength, n.Unit, n.Qty, n.UnitPrice, n.At, n.By.UserID, n.By.FullName, witnessID, witnessName, n.Note).Scan(&out.ID)
	if err != nil {
		return domain.Medication{}, fmt.Errorf("insert medication: %w", err)
	}
	for _, a := range n.Allocations {
		if _, err := m.tx.Exec(ctx, `INSERT INTO er_medication_allocations (medication_id, facility_id, batch_id, batch_no, expiry, qty, unit_cost)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5::date, $6, $7)`, out.ID, m.facility, a.BatchID, a.BatchNo, a.Expiry, a.Qty, a.UnitCost); err != nil {
			return domain.Medication{}, fmt.Errorf("insert allocation: %w", err)
		}
	}
	return out, nil
}

func (m *medTx) SetBillLine(ctx context.Context, medicationID, lineID string) error {
	if _, err := m.tx.Exec(ctx, `UPDATE er_medications SET bill_line_id = $3::uuid WHERE facility_id = $1::uuid AND id = $2::uuid`, m.facility, medicationID, lineID); err != nil {
		return fmt.Errorf("set bill line: %w", err)
	}
	return nil
}

func (m *medTx) Lock(ctx context.Context, medicationID string) (domain.Medication, error) {
	return getMedication(ctx, m.tx, m.facility, m.caseID, medicationID, true)
}

func (m *medTx) MarkVoided(ctx context.Context, medicationID string, v domain.Voided) error {
	if _, err := m.tx.Exec(ctx, `UPDATE er_medications SET voided_at = $3, voided_by_name = $4, void_reason = $5, bill_line_id = NULL
		WHERE facility_id = $1::uuid AND id = $2::uuid`, m.facility, medicationID, v.At, v.By, v.Reason); err != nil {
		return fmt.Errorf("void medication: %w", err)
	}
	return nil
}

func (m *medTx) AddNote(ctx context.Context, n domain.Note) error {
	return addNote(ctx, m.tx, m.facility, m.caseID, n.At, n.By, n.Text)
}

const medCols = `m.id::text, m.case_id::text, m.product_id::text, m.name, m.strength, m.unit, m.qty, m.unit_price, m.at, m.by_user_id::text, m.by_name,
	COALESCE(m.witness_user_id::text, ''), COALESCE(m.witness_name, ''), m.note, COALESCE(m.bill_line_id::text, ''), m.voided_at, COALESCE(m.voided_by_name, ''), COALESCE(m.void_reason, '')`

func scanMedication(r pgx.Row) (domain.Medication, error) {
	var m domain.Medication
	var wid, wname, vby, vreason string
	var vat *time.Time
	err := r.Scan(&m.ID, &m.CaseID, &m.ProductID, &m.Name, &m.Strength, &m.Unit, &m.Qty, &m.UnitPrice, &m.At, &m.By.UserID, &m.By.FullName, &wid, &wname, &m.Note, &m.BillLineID, &vat, &vby, &vreason)
	if wid != "" {
		m.Witness = &domain.Person{UserID: wid, FullName: wname}
	}
	if vat != nil {
		m.Voided = &domain.Voided{At: *vat, By: vby, Reason: vreason}
	}
	return m, err
}

func allocations(ctx context.Context, q queryer, facilityID string, ids []string) (map[string][]domain.Allocation, error) {
	out := map[string][]domain.Allocation{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT medication_id::text, batch_id::text, batch_no, expiry::text, qty, unit_cost FROM er_medication_allocations
		WHERE facility_id = $1::uuid AND medication_id = ANY($2::uuid[]) ORDER BY expiry, batch_no, batch_id`, facilityID, ids)
	if err != nil {
		return nil, fmt.Errorf("allocations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var a domain.Allocation
		if err := rows.Scan(&id, &a.BatchID, &a.BatchNo, &a.Expiry, &a.Qty, &a.UnitCost); err != nil {
			return nil, fmt.Errorf("scan allocation: %w", err)
		}
		out[id] = append(out[id], a)
	}
	return out, rows.Err()
}

func getMedication(ctx context.Context, q queryer, facilityID, caseID, id string, lock bool) (domain.Medication, error) {
	sql := `SELECT ` + medCols + ` FROM er_medications m WHERE m.facility_id = $1::uuid AND m.case_id = $2::uuid AND m.id = $3::uuid`
	if lock {
		sql += " FOR UPDATE"
	}
	m, err := scanMedication(q.QueryRow(ctx, sql, facilityID, caseID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Medication{}, domain.ErrMedicationNotFound
	}
	if err != nil {
		return domain.Medication{}, fmt.Errorf("get medication: %w", err)
	}
	al, err := allocations(ctx, q, facilityID, []string{m.ID})
	if err != nil {
		return domain.Medication{}, err
	}
	m.Allocations = al[m.ID]
	return m, nil
}

// GetMedication returns one medicine of a case (ErrMedicationNotFound for another case's or facility's id).
func (s *Postgres) GetMedication(ctx context.Context, facilityID, caseID, medicationID string) (domain.Medication, error) {
	return getMedication(ctx, s.pool, facilityID, caseID, medicationID, false)
}

// ListMedications returns the medicines of a case, oldest first.
func (s *Postgres) ListMedications(ctx context.Context, facilityID, caseID string, includeVoided bool) ([]domain.Medication, error) {
	sql := `SELECT ` + medCols + ` FROM er_medications m WHERE m.facility_id = $1::uuid AND m.case_id = $2::uuid`
	if !includeVoided {
		sql += ` AND m.voided_at IS NULL`
	}
	rows, err := s.pool.Query(ctx, sql+` ORDER BY m.at, m.id`, facilityID, caseID)
	if err != nil {
		return nil, fmt.Errorf("list medications: %w", err)
	}
	var out []domain.Medication
	for rows.Next() {
		m, err := scanMedication(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan medication: %w", err)
		}
		out = append(out, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ids := make([]string, len(out))
	for i, m := range out {
		ids[i] = m.ID
	}
	al, err := allocations(ctx, s.pool, facilityID, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Allocations = al[out[i].ID]
	}
	return out, nil
}

// AttendedByID is the doctor or nurse who took the patient in ("" before that).
func (s *Postgres) AttendedByID(ctx context.Context, facilityID, caseID string) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(attended_by::text, '') FROM er_cases WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, caseID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrCaseNotFound
	}
	if err != nil {
		return "", fmt.Errorf("attended by: %w", err)
	}
	return id, nil
}
