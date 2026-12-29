package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/db"
)

var _ domain.MedStore = (*Postgres)(nil)

const medCols = `o.id::text, o.admission_id::text, o.product_id::text, o.name, o.strength, o.unit, o.route, o.freq, o.qty_per_dose, COALESCE(o.note, ''),
	to_char(o.start_date, 'YYYY-MM-DD'), o.days, o.needs_second_check, COALESCE(o.ordered_by::text, ''), o.ordered_by_name, o.ordered_at,
	o.stopped_at, COALESCE(o.stopped_by_name, ''), COALESCE(o.stop_reason, ''), o.held_at, COALESCE(o.held_by_name, ''), COALESCE(o.hold_reason, '')`

func scanMed(r pgx.Row, extra ...any) (domain.MedOrder, error) {
	var o domain.MedOrder
	var stoppedAt, heldAt *time.Time
	var stopBy, stopReason, holdBy, holdReason string
	dest := []any{&o.ID, &o.AdmissionID, &o.ProductID, &o.Name, &o.Strength, &o.Unit, &o.Route, &o.Freq, &o.QtyPerDose, &o.Note, &o.StartDate, &o.Days,
		&o.NeedsSecondCheck, &o.OrderedByID, &o.OrderedBy, &o.OrderedAt, &stoppedAt, &stopBy, &stopReason, &heldAt, &holdBy, &holdReason}
	if err := r.Scan(append(dest, extra...)...); err != nil {
		return domain.MedOrder{}, err
	}
	if stoppedAt != nil {
		o.Stopped = &domain.Mark{At: *stoppedAt, By: stopBy, Reason: stopReason}
	}
	if heldAt != nil {
		o.Held = &domain.Mark{At: *heldAt, By: holdBy, Reason: holdReason}
	}
	return o, nil
}

// isUnique reports a unique violation (of the named index when constraint is set).
func isUnique(err error, constraint string) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505" && (constraint == "" || pe.ConstraintName == constraint)
}

// CreateMedOrder writes the order and its timeline line under the admission's row lock. A live order of the same medicine is ErrDuplicateOrder.
func (s *Postgres) CreateMedOrder(ctx context.Context, facilityID string, n domain.NewMedOrder) (domain.MedOrder, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.MedOrder{}, fmt.Errorf("create medication order: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, n.AdmissionID); err != nil {
		return domain.MedOrder{}, err
	}
	var id string
	err = tx.QueryRow(ctx, `INSERT INTO medication_orders (facility_id, admission_id, product_id, name, strength, unit, route, freq, qty_per_dose, note, start_date, days,
		needs_second_check, ordered_by, ordered_by_name, ordered_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7, $8, $9, NULLIF($10, ''), $11::date, $12, $13, NULLIF($14, '')::uuid, $15, $16) RETURNING id::text`,
		facilityID, n.AdmissionID, n.ProductID, n.Name, n.Strength, n.Unit, n.Route, n.Freq, n.QtyPerDose, n.Note, n.StartDate, n.Days, n.NeedsSecondCheck, n.ByID, n.ByName, n.Now).Scan(&id)
	if isUnique(err, "medication_orders_live") {
		return domain.MedOrder{}, domain.ErrDuplicateOrder
	}
	if err != nil {
		return domain.MedOrder{}, fmt.Errorf("insert medication order: %w", err)
	}
	if err := addEvent(ctx, tx, facilityID, n.AdmissionID, n.ByName, "Medicine ordered: "+n.Name+".", n.Now); err != nil {
		return domain.MedOrder{}, err
	}
	o, err := scanMed(tx.QueryRow(ctx, `SELECT `+medCols+` FROM medication_orders o WHERE o.id = $1::uuid AND o.facility_id = $2::uuid`, id, facilityID))
	if err != nil {
		return domain.MedOrder{}, fmt.Errorf("read medication order: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.MedOrder{}, fmt.Errorf("commit medication order: %w", err)
	}
	return o, nil
}

// MedOrder reads one order of the admission.
func (s *Postgres) MedOrder(ctx context.Context, facilityID, admissionID, orderID string) (domain.MedOrder, error) {
	o, err := scanMed(s.pool.QueryRow(ctx, `SELECT `+medCols+` FROM medication_orders o WHERE o.id = $1::uuid AND o.admission_id = $2::uuid AND o.facility_id = $3::uuid`,
		orderID, admissionID, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.MedOrder{}, domain.ErrOrderNotFound
	}
	if err != nil {
		return domain.MedOrder{}, fmt.Errorf("get medication order: %w", err)
	}
	return o, nil
}

// MedOrders lists the orders of the admission, oldest first; stopped ones only when includeStopped.
func (s *Postgres) MedOrders(ctx context.Context, facilityID, admissionID string, includeStopped bool) ([]domain.MedOrder, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+medCols+` FROM medication_orders o WHERE o.admission_id = $1::uuid AND o.facility_id = $2::uuid AND ($3 OR o.stopped_at IS NULL)
		ORDER BY o.ordered_at, o.id`, admissionID, facilityID, includeStopped)
	if err != nil {
		return nil, fmt.Errorf("list medication orders: %w", err)
	}
	defer rows.Close()
	out := []domain.MedOrder{}
	for rows.Next() {
		o, err := scanMed(rows)
		if err != nil {
			return nil, fmt.Errorf("scan medication order: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func lockMed(ctx context.Context, tx pgx.Tx, facilityID, admissionID, orderID string) (domain.MedOrder, error) {
	o, err := scanMed(tx.QueryRow(ctx, `SELECT `+medCols+` FROM medication_orders o WHERE o.id = $1::uuid AND o.admission_id = $2::uuid AND o.facility_id = $3::uuid FOR UPDATE`,
		orderID, admissionID, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.MedOrder{}, domain.ErrOrderNotFound
	}
	if err != nil {
		return domain.MedOrder{}, fmt.Errorf("lock medication order: %w", err)
	}
	return o, nil
}

// StopMedOrder stops the order for good.
func (s *Postgres) StopMedOrder(ctx context.Context, facilityID, admissionID, orderID, byID, byName, reason string, now time.Time) (domain.MedOrder, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.MedOrder{}, fmt.Errorf("stop medication order: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, admissionID); err != nil {
		return domain.MedOrder{}, err
	}
	o, err := lockMed(ctx, tx, facilityID, admissionID, orderID)
	if err != nil {
		return domain.MedOrder{}, err
	}
	if o.Stopped != nil {
		return domain.MedOrder{}, domain.ErrOrderAlreadyStop
	}
	if _, err := tx.Exec(ctx, `UPDATE medication_orders SET stopped_at = $3, stopped_by = NULLIF($4, '')::uuid, stopped_by_name = $5, stop_reason = $6 WHERE id = $1::uuid AND facility_id = $2::uuid`,
		orderID, facilityID, now, byID, byName, reason); err != nil {
		return domain.MedOrder{}, fmt.Errorf("stop medication order: %w", err)
	}
	if err := addEvent(ctx, tx, facilityID, admissionID, byName, "Medicine stopped: "+o.Name+".", now); err != nil {
		return domain.MedOrder{}, err
	}
	o.Stopped = &domain.Mark{At: now, By: byName, Reason: reason}
	if err := tx.Commit(ctx); err != nil {
		return domain.MedOrder{}, fmt.Errorf("commit stop: %w", err)
	}
	return o, nil
}

// HoldMedOrder holds the order, or releases it when reason is empty. A stopped order is not found.
func (s *Postgres) HoldMedOrder(ctx context.Context, facilityID, admissionID, orderID, byID, byName, reason string, now time.Time) (domain.MedOrder, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.MedOrder{}, fmt.Errorf("hold medication order: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, admissionID); err != nil {
		return domain.MedOrder{}, err
	}
	o, err := lockMed(ctx, tx, facilityID, admissionID, orderID)
	if err != nil {
		return domain.MedOrder{}, err
	}
	if o.Stopped != nil {
		return domain.MedOrder{}, domain.ErrOrderNotFound
	}
	if reason == "" {
		if o.Held != nil {
			if _, err := tx.Exec(ctx, `UPDATE medication_orders SET held_at = NULL, held_by = NULL, held_by_name = NULL, hold_reason = NULL WHERE id = $1::uuid AND facility_id = $2::uuid`, orderID, facilityID); err != nil {
				return domain.MedOrder{}, fmt.Errorf("release medication order: %w", err)
			}
			if err := addEvent(ctx, tx, facilityID, admissionID, byName, "Medicine released: "+o.Name+".", now); err != nil {
				return domain.MedOrder{}, err
			}
		}
		o.Held = nil
	} else {
		if _, err := tx.Exec(ctx, `UPDATE medication_orders SET held_at = $3, held_by = NULLIF($4, '')::uuid, held_by_name = $5, hold_reason = $6 WHERE id = $1::uuid AND facility_id = $2::uuid`,
			orderID, facilityID, now, byID, byName, reason); err != nil {
			return domain.MedOrder{}, fmt.Errorf("hold medication order: %w", err)
		}
		if err := addEvent(ctx, tx, facilityID, admissionID, byName, "Medicine held: "+o.Name+".", now); err != nil {
			return domain.MedOrder{}, err
		}
		o.Held = &domain.Mark{At: now, By: byName, Reason: reason}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.MedOrder{}, fmt.Errorf("commit hold: %w", err)
	}
	return o, nil
}

const doseCols = `d.id::text, d.order_id::text, d.admission_id::text, d.slot, d.status, d.at, COALESCE(d.by_user::text, ''), d.by_name, COALESCE(d.checker_user_id::text, ''),
	COALESCE(d.checker_name, ''), COALESCE(d.note, ''), d.qty, COALESCE(d.bill_line_id::text, '')`

func scanDose(r pgx.Row) (domain.Dose, error) {
	var d domain.Dose
	err := r.Scan(&d.ID, &d.OrderID, &d.AdmissionID, &d.Slot, &d.Status, &d.At, &d.ByID, &d.By, &d.CheckerID, &d.Checker, &d.Note, &d.Qty, &d.BillLineID)
	d.Allocations = []domain.DoseAlloc{}
	return d, err
}

func collectDoses(rows pgx.Rows) ([]domain.Dose, error) {
	defer rows.Close()
	out := []domain.Dose{}
	for rows.Next() {
		d, err := scanDose(rows)
		if err != nil {
			return nil, fmt.Errorf("scan dose: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func loadAllocs(ctx context.Context, q queryer, facilityID, doseID string) ([]domain.DoseAlloc, error) {
	rows, err := q.Query(ctx, `SELECT batch_id::text, batch_no, to_char(expiry, 'YYYY-MM-DD'), qty, unit_cost FROM dose_allocations WHERE dose_id = $1::uuid AND facility_id = $2::uuid ORDER BY expiry, batch_no`, doseID, facilityID)
	if err != nil {
		return nil, fmt.Errorf("dose allocations: %w", err)
	}
	defer rows.Close()
	out := []domain.DoseAlloc{}
	for rows.Next() {
		var a domain.DoseAlloc
		if err := rows.Scan(&a.BatchID, &a.BatchNo, &a.Expiry, &a.Qty, &a.UnitCost); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Doses lists the doses of the admission with a slot in [from, to).
func (s *Postgres) Doses(ctx context.Context, facilityID, admissionID string, from, to time.Time) ([]domain.Dose, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+doseCols+` FROM doses d WHERE d.admission_id = $1::uuid AND d.facility_id = $2::uuid AND d.slot >= $3 AND d.slot < $4 ORDER BY d.slot, d.id`,
		admissionID, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("list doses: %w", err)
	}
	return collectDoses(rows)
}

// GetDose returns the dose recorded for the slot of an order.
func (s *Postgres) GetDose(ctx context.Context, facilityID, orderID string, slot time.Time) (domain.Dose, bool, error) {
	d, err := scanDose(s.pool.QueryRow(ctx, `SELECT `+doseCols+` FROM doses d WHERE d.order_id = $1::uuid AND d.facility_id = $2::uuid AND d.slot = $3`, orderID, facilityID, slot))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Dose{}, false, nil
	}
	if err != nil {
		return domain.Dose{}, false, fmt.Errorf("get dose: %w", err)
	}
	if d.Allocations, err = loadAllocs(ctx, s.pool, facilityID, d.ID); err != nil {
		return domain.Dose{}, false, err
	}
	return d, true, nil
}

func insertDose(ctx context.Context, tx pgx.Tx, facilityID, id string, w domain.DoseWrite, g domain.DoseGiven) (domain.Dose, error) {
	d, err := scanDose(tx.QueryRow(ctx, `INSERT INTO doses (id, facility_id, admission_id, order_id, slot, status, at, by_user, by_name, checker_user_id, checker_name, note, qty, bill_line_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, NULLIF($8, '')::uuid, $9, NULLIF($10, '')::uuid, NULLIF($11, ''), NULLIF($12, ''), $13, NULLIF($14, '')::uuid)
		RETURNING `+`id::text, order_id::text, admission_id::text, slot, status, at, COALESCE(by_user::text, ''), by_name, COALESCE(checker_user_id::text, ''),
		COALESCE(checker_name, ''), COALESCE(note, ''), qty, COALESCE(bill_line_id::text, '')`,
		id, facilityID, w.AdmissionID, w.OrderID, w.Slot, w.Status, w.At, w.ByID, w.By, w.CheckerID, w.Checker, w.Note, g.Qty, g.BillLineID))
	if isUnique(err, "") {
		return domain.Dose{}, domain.ErrDoseRecorded
	}
	if err != nil {
		return domain.Dose{}, fmt.Errorf("insert dose: %w", err)
	}
	for _, a := range g.Allocations {
		if _, err := tx.Exec(ctx, `INSERT INTO dose_allocations (facility_id, dose_id, batch_id, batch_no, expiry, qty, unit_cost) VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5::date, $6, $7)`,
			facilityID, id, a.BatchID, a.BatchNo, a.Expiry, a.Qty, a.UnitCost); err != nil {
			return domain.Dose{}, fmt.Errorf("insert dose allocation: %w", err)
		}
	}
	d.Allocations = append([]domain.DoseAlloc{}, g.Allocations...)
	return d, nil
}

// GiveDose records a given dose. The admission row is locked first, so two nurses on the same slot are serialised and the second one sees
// the first one's dose; hook then takes the stock and books the charge inside the same transaction (the context carries it).
func (s *Postgres) GiveDose(ctx context.Context, facilityID string, w domain.DoseWrite, hook func(ctx context.Context, o domain.MedOrder, doseID string) (domain.DoseGiven, error)) (domain.Dose, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Dose{}, fmt.Errorf("give dose: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, w.AdmissionID); err != nil {
		return domain.Dose{}, err
	}
	o, err := lockMed(ctx, tx, facilityID, w.AdmissionID, w.OrderID)
	if err != nil {
		return domain.Dose{}, err
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM doses WHERE order_id = $1::uuid AND facility_id = $2::uuid AND slot = $3)`, w.OrderID, facilityID, w.Slot).Scan(&exists); err != nil {
		return domain.Dose{}, fmt.Errorf("check dose: %w", err)
	}
	if exists {
		return domain.Dose{}, domain.ErrDoseRecorded
	}
	var id string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		return domain.Dose{}, fmt.Errorf("dose id: %w", err)
	}
	g, err := hook(db.WithTx(ctx, tx), o, id)
	if err != nil {
		return domain.Dose{}, err
	}
	d, err := insertDose(ctx, tx, facilityID, id, w, g)
	if err != nil {
		return domain.Dose{}, err
	}
	if err := addEvent(ctx, tx, facilityID, w.AdmissionID, w.By, w.EventText, w.At); err != nil {
		return domain.Dose{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Dose{}, fmt.Errorf("commit dose: %w", err)
	}
	return d, nil
}

// RecordNotGiven writes a held dose: no stock, no bill.
func (s *Postgres) RecordNotGiven(ctx context.Context, facilityID string, w domain.DoseWrite) (domain.Dose, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Dose{}, fmt.Errorf("record not given: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockAdmitted(ctx, tx, facilityID, w.AdmissionID); err != nil {
		return domain.Dose{}, err
	}
	if _, err := lockMed(ctx, tx, facilityID, w.AdmissionID, w.OrderID); err != nil {
		return domain.Dose{}, err
	}
	var id string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		return domain.Dose{}, fmt.Errorf("dose id: %w", err)
	}
	d, err := insertDose(ctx, tx, facilityID, id, w, domain.DoseGiven{})
	if err != nil {
		return domain.Dose{}, err
	}
	if err := addEvent(ctx, tx, facilityID, w.AdmissionID, w.By, w.EventText, w.At); err != nil {
		return domain.Dose{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Dose{}, fmt.Errorf("commit not given: %w", err)
	}
	return d, nil
}

// Due lists the live orders of admitted stays (optionally of one ward), by bed then medicine, with the doses whose slot is in [from, to).
func (s *Postgres) Due(ctx context.Context, facilityID, ward string, from, to time.Time) ([]domain.DueOrder, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+medCols+`, a.number, a.name, a.bed_name FROM medication_orders o JOIN admissions a ON a.id = o.admission_id AND a.facility_id = o.facility_id
		WHERE o.facility_id = $1::uuid AND a.status = 'admitted' AND o.stopped_at IS NULL AND ($2 = '' OR a.bed_ward = $2)
		ORDER BY a.bed_name, lower(o.name), o.id`, facilityID, ward)
	if err != nil {
		return nil, fmt.Errorf("due orders: %w", err)
	}
	out := []domain.DueOrder{}
	byID := map[string]int{}
	ids := []string{}
	for rows.Next() {
		var d domain.DueOrder
		o, err := scanMed(rows, &d.Admission.Number, &d.Admission.PatientName, &d.Admission.Bed)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan due order: %w", err)
		}
		d.Order, d.Admission.ID = o, o.AdmissionID
		byID[o.ID] = len(out)
		ids = append(ids, o.ID)
		out = append(out, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return out, nil
	}
	dr, err := s.pool.Query(ctx, `SELECT `+doseCols+` FROM doses d WHERE d.facility_id = $1::uuid AND d.order_id = ANY($2::uuid[]) AND d.slot >= $3 AND d.slot < $4 ORDER BY d.slot, d.id`,
		facilityID, ids, from, to)
	if err != nil {
		return nil, fmt.Errorf("due doses: %w", err)
	}
	doses, err := collectDoses(dr)
	if err != nil {
		return nil, err
	}
	for _, d := range doses {
		i := byID[d.OrderID]
		out[i].Doses = append(out[i].Doses, d)
	}
	return out, nil
}
