// Package store is the PostgreSQL implementation of the labs module's ports. Every tenant query filters by
// facility_id: that is the tenant boundary. The exceptions are lab_tests and lab_analytes, the global catalog tables
// (read-only for tenants).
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

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
)

// Postgres implements the labs ports on a pgx pool.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a Postgres-backed store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const pgUniqueViolation = "23505"

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// --- catalog ---

const testCols = `t.code, t.name, COALESCE(t.label, ''), t.sample, t.tube, t.tat_minutes, t.fasting_required, t.bpjs_covered,
	COALESCE(ft.price_idr, t.standard_price_idr)`

const testFrom = `
	FROM lab_tests t
	LEFT JOIN facility_lab_tests ft ON ft.test_code = t.code AND ft.facility_id = $1
	WHERE t.active AND COALESCE(ft.enabled, true)`

func (s *Postgres) queryTests(ctx context.Context, q string, args ...any) ([]domain.Test, error) {
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Test
	for rows.Next() {
		var t domain.Test
		if err := rows.Scan(&t.Code, &t.Name, &t.Label, &t.Sample, &t.Tube, &t.TATMinutes, &t.FastingRequired, &t.BPJSCovered, &t.PriceIDR); err != nil {
			return nil, err
		}
		t.Analytes = []domain.Analyte{}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return out, s.attachAnalytes(ctx, out)
}

// attachAnalytes fills the analytes of the tests in one query.
func (s *Postgres) attachAnalytes(ctx context.Context, tests []domain.Test) error {
	if len(tests) == 0 {
		return nil
	}
	codes := make([]string, len(tests))
	index := make(map[string]int, len(tests))
	for i, t := range tests {
		codes[i] = t.Code
		index[t.Code] = i
	}
	rows, err := s.pool.Query(ctx, `
		SELECT test_code, code, name, unit, ref_low::float8, ref_high::float8
		FROM lab_analytes WHERE test_code = ANY($1) ORDER BY test_code, sort_order, code`, codes)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var code string
		var a domain.Analyte
		if err := rows.Scan(&code, &a.Code, &a.Name, &a.Unit, &a.RefLow, &a.RefHigh); err != nil {
			return err
		}
		tests[index[code]].Analytes = append(tests[index[code]].Analytes, a)
	}
	return rows.Err()
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// Catalog lists the tests the facility can order.
func (s *Postgres) Catalog(ctx context.Context, facilityID, q string, limit int) ([]domain.Test, error) {
	if !uuidRe.MatchString(facilityID) {
		return nil, nil
	}
	pattern := "%" + likeEscaper.Replace(q) + "%"
	return s.queryTests(ctx, `SELECT `+testCols+testFrom+`
		AND ($2::text = '' OR t.name ILIKE $3 OR t.code ILIKE $3 OR COALESCE(t.label, '') ILIKE $3)
		ORDER BY t.sort_order, t.code LIMIT $4`, facilityID, q, pattern, limit)
}

// TestsByCode returns the orderable tests among codes.
func (s *Postgres) TestsByCode(ctx context.Context, facilityID string, codes []string) (map[string]domain.Test, error) {
	out := map[string]domain.Test{}
	if !uuidRe.MatchString(facilityID) || len(codes) == 0 {
		return out, nil
	}
	tests, err := s.queryTests(ctx, `SELECT `+testCols+testFrom+` AND t.code = ANY($2)`, facilityID, codes)
	if err != nil {
		return nil, err
	}
	for _, t := range tests {
		out[t.Code] = t
	}
	return out, nil
}

// Destinations lists the outside labs the facility added, by name.
func (s *Postgres) Destinations(ctx context.Context, facilityID string) ([]domain.Destination, error) {
	if !uuidRe.MatchString(facilityID) {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT id::text, name FROM lab_destinations WHERE facility_id = $1 ORDER BY lower(name), id`, facilityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Destination
	for rows.Next() {
		d := domain.Destination{Scope: domain.ScopeFacility}
		if err := rows.Scan(&d.ID, &d.Name); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// AddDestination stores an outside lab name for the facility.
func (s *Postgres) AddDestination(ctx context.Context, facilityID, actorID, name string, at time.Time) (domain.Destination, error) {
	d := domain.Destination{Name: name, Scope: domain.ScopeFacility}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO lab_destinations (facility_id, name, created_by, created_at) VALUES ($1, $2, $3, $4) RETURNING id::text`,
		facilityID, name, actorID, at).Scan(&d.ID)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
		return domain.Destination{}, domain.ErrNameTaken
	}
	return d, err
}

// --- orders ---

const orderCols = `o.id::text, o.order_number, o.patient_id::text, p.full_name, p.mrn, COALESCE(o.appointment_id::text, ''),
	o.ordered_by::text, COALESCE(u.full_name, ''), o.priority, o.destination, COALESCE(o.external_lab_name, ''),
	o.wait_for_visit, o.reason, o.status, o.ordered_at`

const orderFrom = `
	FROM lab_orders o
	JOIN patients p ON p.id = o.patient_id AND p.facility_id = o.facility_id
	JOIN facilities f ON f.id = o.facility_id
	LEFT JOIN users u ON u.id = o.ordered_by`

func scanOrder(row pgx.Row) (domain.Order, error) {
	var o domain.Order
	err := row.Scan(&o.ID, &o.OrderNumber, &o.Patient.ID, &o.Patient.FullName, &o.Patient.MRN, &o.VisitID, &o.OrderedBy.ID, &o.OrderedBy.FullName,
		&o.Priority, &o.Destination, &o.ExternalLabName, &o.WaitForVisit, &o.Reason, &o.Status, &o.OrderedAt)
	o.OrderedAt = o.OrderedAt.UTC()
	return o, err
}

// attachItems fills the items of the orders in one query.
func (s *Postgres) attachItems(ctx context.Context, facilityID string, orders []domain.Order) error {
	if len(orders) == 0 {
		return nil
	}
	ids := make([]string, len(orders))
	index := make(map[string]int, len(orders))
	for i := range orders {
		ids[i] = orders[i].ID
		index[orders[i].ID] = i
		orders[i].Items = []domain.Item{}
	}
	rows, err := s.pool.Query(ctx, `
		SELECT r.order_id::text, r.id::text, r.test_code, t.name, r.accession, r.status, r.bpjs_covered, t.fasting_required
		FROM lab_results r JOIN lab_tests t ON t.code = r.test_code
		WHERE r.facility_id = $1 AND r.order_id = ANY($2::uuid[]) ORDER BY r.accession`, facilityID, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var orderID string
		var it domain.Item
		if err := rows.Scan(&orderID, &it.ResultID, &it.TestCode, &it.TestName, &it.Accession, &it.Status, &it.BPJSCovered, &it.Fasting); err != nil {
			return err
		}
		i := index[orderID]
		orders[i].Items = append(orders[i].Items, it)
	}
	return rows.Err()
}

// GetOrder returns one order of the facility.
func (s *Postgres) GetOrder(ctx context.Context, facilityID, id string) (domain.Order, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.Order{}, domain.ErrNotFound
	}
	o, err := scanOrder(s.pool.QueryRow(ctx, `SELECT `+orderCols+orderFrom+` WHERE o.facility_id = $1 AND o.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Order{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Order{}, err
	}
	list := []domain.Order{o}
	if err := s.attachItems(ctx, facilityID, list); err != nil {
		return domain.Order{}, err
	}
	return list[0], nil
}

// nextNumbers reserves n consecutive numbers of a kind for the year and returns the first one. The counter row is
// locked until the transaction ends, so concurrent orders of a facility queue up here instead of drawing duplicates.
func nextNumbers(ctx context.Context, tx pgx.Tx, facilityID, kind string, year, n int) (int, error) {
	var last int
	err := tx.QueryRow(ctx, `
		INSERT INTO lab_counters (facility_id, kind, year, last_value) VALUES ($1, $2, $3, $4)
		ON CONFLICT (facility_id, kind, year) DO UPDATE SET last_value = lab_counters.last_value + EXCLUDED.last_value
		RETURNING last_value`, facilityID, kind, year, n).Scan(&last)
	return last - n + 1, err
}

// CreateOrder inserts an order with one result row per test. Order and accession numbers come from per-facility
// counters inside the same transaction.
func (s *Postgres) CreateOrder(ctx context.Context, facilityID string, in domain.NewOrder) (domain.Order, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(in.PatientID) || (in.VisitID != "" && !uuidRe.MatchString(in.VisitID)) {
		return domain.Order{}, domain.ErrNotFound
	}
	id, err := s.createOrderTx(ctx, facilityID, in)
	if err != nil {
		return domain.Order{}, err
	}
	return s.GetOrder(ctx, facilityID, id) // after the transaction: it uses the pool
}

func (s *Postgres) createOrderTx(ctx context.Context, facilityID string, in domain.NewOrder) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	at := in.At.UTC()
	year := at.Year()
	first, err := nextNumbers(ctx, tx, facilityID, "order", year, 1)
	if err != nil {
		return "", err
	}
	number := fmt.Sprintf("ORD-%02d-%06d", year%100, first)
	var visit any
	if in.VisitID != "" {
		visit = in.VisitID
	}
	var ext any
	if in.ExternalLabName != "" {
		ext = in.ExternalLabName
	}
	// The patient and the visit must belong to the facility: no row is inserted otherwise.
	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO lab_orders (facility_id, order_number, patient_id, appointment_id, ordered_by, priority, destination,
		                        external_lab_name, wait_for_visit, reason, ordered_at)
		SELECT $1, $2, p.id, a.id, $5, $6, $7, $8, $9, $10, $11
		FROM patients p
		LEFT JOIN appointments a ON a.id = $4::uuid AND a.facility_id = $1
		WHERE p.id = $3 AND p.facility_id = $1 AND ($4::uuid IS NULL OR a.id IS NOT NULL)
		RETURNING id::text`,
		facilityID, number, in.PatientID, visit, in.OrderedBy, in.Priority, in.Destination, ext, in.WaitForVisit, in.Reason, at).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	firstAccession, err := nextNumbers(ctx, tx, facilityID, "accession", year, len(in.Tests))
	if err != nil {
		return "", err
	}
	status := domain.ItemWaitingForSample
	if in.Destination == domain.DestExternal {
		status = domain.ItemSentExternal
	}
	for i, t := range in.Tests {
		covered := in.Destination == domain.DestInternal && in.BPJSPatient && t.BPJSCovered
		if _, err := tx.Exec(ctx, `
			INSERT INTO lab_results (facility_id, order_id, patient_id, test_code, accession, status, bpjs_covered, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			facilityID, id, in.PatientID, t.Code, fmt.Sprintf("LAB-%02d-%06d", year%100, firstAccession+i), status, covered, at); err != nil {
			return "", err
		}
	}
	return id, tx.Commit(ctx)
}

// ListOrders returns a page of orders, newest first, with one extra row when there is a next page.
func (s *Postgres) ListOrders(ctx context.Context, facilityID string, f domain.OrderFilter) ([]domain.Order, error) {
	if !uuidRe.MatchString(facilityID) {
		return nil, nil
	}
	var cursorAt *time.Time
	cursorID := "00000000-0000-0000-0000-000000000000"
	if f.Cursor != nil {
		cursorAt, cursorID = &f.Cursor.At, f.Cursor.ID
	}
	rows, err := s.pool.Query(ctx, `SELECT `+orderCols+orderFrom+`
		WHERE o.facility_id = $1
		  AND ($2::text = '' OR o.patient_id = $2::uuid)
		  AND ($3::text = '' OR o.appointment_id = $3::uuid)
		  AND ($4::text = '' OR o.status = $4)
		  AND ($5::text = '' OR o.destination = $5)
		  AND ($6::text = '' OR o.ordered_at >= ($6::date)::timestamp AT TIME ZONE f.timezone)
		  AND ($7::text = '' OR o.ordered_at < (($7::date) + 1)::timestamp AT TIME ZONE f.timezone)
		  AND ($8::timestamptz IS NULL OR (o.ordered_at, o.id) < ($8, $9::uuid))
		ORDER BY o.ordered_at DESC, o.id DESC LIMIT $10`,
		facilityID, f.PatientID, f.VisitID, f.Status, f.Destination, f.From, f.To, cursorAt, cursorID, f.Limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return out, s.attachItems(ctx, facilityID, out)
}

// CancelOrder cancels an open order whose items are all still pending.
func (s *Postgres) CancelOrder(ctx context.Context, facilityID, id, actorID string, at time.Time) (domain.Order, bool, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.Order{}, false, domain.ErrNotFound
	}
	changed, err := s.cancelTx(ctx, facilityID, id, actorID, at)
	if err != nil {
		return domain.Order{}, false, err
	}
	o, err := s.GetOrder(ctx, facilityID, id) // after the transaction: it uses the pool
	return o, changed, err
}

func (s *Postgres) cancelTx(ctx context.Context, facilityID, id, actorID string, at time.Time) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var status string
	err = tx.QueryRow(ctx, `SELECT status FROM lab_orders WHERE facility_id = $1 AND id = $2 FOR UPDATE`, facilityID, id).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, domain.ErrNotFound
	}
	if err != nil {
		return false, err
	}
	switch status {
	case domain.OrderCancelled:
		return false, nil
	case domain.OrderOpen:
	default:
		return false, domain.ErrOrderHasResults
	}
	var resulted bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM lab_results WHERE facility_id = $1 AND order_id = $2 AND status = 'resulted')`,
		facilityID, id).Scan(&resulted); err != nil {
		return false, err
	}
	if resulted {
		return false, domain.ErrOrderHasResults
	}
	if _, err := tx.Exec(ctx, `UPDATE lab_results SET status = 'cancelled' WHERE facility_id = $1 AND order_id = $2`, facilityID, id); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE lab_orders SET status = 'cancelled', cancelled_by = $3, cancelled_at = $4, wait_for_visit = false
		WHERE facility_id = $1 AND id = $2`, facilityID, id, actorID, at); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// SetWaitForVisit changes whether an open order holds its visit at the lab.
func (s *Postgres) SetWaitForVisit(ctx context.Context, facilityID, id string, wait bool) error {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `UPDATE lab_orders SET wait_for_visit = $3 WHERE facility_id = $1 AND id = $2`, facilityID, id, wait)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// HeldOrders counts the open orders that still wait for a sample at the lab and keep the visit there.
func (s *Postgres) HeldOrders(ctx context.Context, facilityID, visitID string) (int, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(visitID) {
		return 0, nil
	}
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM lab_orders o
		WHERE o.facility_id = $1 AND o.appointment_id = $2 AND o.status = 'open' AND o.wait_for_visit
		  AND EXISTS (SELECT 1 FROM lab_results r WHERE r.order_id = o.id AND r.status = 'waiting_for_sample')`, facilityID, visitID).Scan(&n)
	return n, err
}

// VisitCounts counts the live orders of each visit and those that still wait for a result.
func (s *Postgres) VisitCounts(ctx context.Context, facilityID string, visitIDs []string) (map[string]domain.VisitCount, error) {
	out := map[string]domain.VisitCount{}
	ids := make([]string, 0, len(visitIDs))
	for _, id := range visitIDs {
		if uuidRe.MatchString(id) {
			ids = append(ids, id)
		}
	}
	if !uuidRe.MatchString(facilityID) || len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT o.appointment_id::text, count(*)::int,
		       (count(*) FILTER (WHERE EXISTS (SELECT 1 FROM lab_results r WHERE r.order_id = o.id AND r.status IN ('waiting_for_sample', 'sent_external'))))::int
		FROM lab_orders o
		WHERE o.facility_id = $1 AND o.appointment_id = ANY($2::uuid[]) AND o.status <> 'cancelled'
		GROUP BY o.appointment_id`, facilityID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var c domain.VisitCount
		if err := rows.Scan(&id, &c.Total, &c.Pending); err != nil {
			return nil, err
		}
		out[id] = c
	}
	return out, rows.Err()
}

// OrderIDsForVisit lists the live orders of a visit, oldest first.
func (s *Postgres) OrderIDsForVisit(ctx context.Context, facilityID, visitID string) ([]string, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(visitID) {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text FROM lab_orders WHERE facility_id = $1 AND appointment_id = $2 AND status <> 'cancelled'
		ORDER BY ordered_at, id`, facilityID, visitID)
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
