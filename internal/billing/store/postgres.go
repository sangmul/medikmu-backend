// Package store persists bills. Every query filters by facility_id.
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
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/billing/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/db"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const billCols = `b.id::text, b.facility_id::text, b.number, b.visit_id::text, b.visit_ref_type, COALESCE(b.patient_id::text, ''), b.patient_name, b.patient_age_label,
	b.doctor_id::text, b.doctor_name, to_char(b.bill_date, 'YYYY-MM-DD'), b.status, (b.payer = 'bpjs'), b.created_at, b.paid_at`

func scanBill(r pgx.Row) (domain.Bill, error) {
	var b domain.Bill
	err := r.Scan(&b.ID, &b.FacilityID, &b.Number, &b.VisitID, &b.RefType, &b.PatientID, &b.PatientName, &b.AgeLabel, &b.DoctorID, &b.DoctorName, &b.Date, &b.Status, &b.BPJS, &b.CreatedAt, &b.PaidAt)
	return b, err
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

const lineCols = `id::text, kind, label, amount, covered, COALESCE(ref, ''), COALESCE(note, ''), COALESCE(to_char(line_date, 'YYYY-MM-DD'), ''),
	COALESCE(source_module, ''), COALESCE(source_id, ''), created_at`

func loadLines(ctx context.Context, q queryer, facilityID, billID string) ([]domain.Line, error) {
	rows, err := q.Query(ctx, `SELECT `+lineCols+` FROM bill_lines WHERE bill_id = $1 AND facility_id = $2 ORDER BY created_at, id`, billID, facilityID)
	if err != nil {
		return nil, fmt.Errorf("bill lines: %w", err)
	}
	defer rows.Close()
	out := []domain.Line{}
	for rows.Next() {
		var l domain.Line
		if err := rows.Scan(&l.ID, &l.Kind, &l.Label, &l.Amount, &l.Covered, &l.Ref, &l.Note, &l.Date, &l.SourceModule, &l.SourceID, &l.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan bill line: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func loadPayment(ctx context.Context, q queryer, facilityID, billID string) (*domain.Payment, error) {
	var p domain.Payment
	err := q.QueryRow(ctx, `SELECT p.id::text, p.method, p.due, p.received, p.change_amount, p.paid_at, COALESCE(p.paid_by::text, ''), COALESCE(u.full_name, '')
		FROM bill_payments p LEFT JOIN users u ON u.id = p.paid_by WHERE p.bill_id = $1 AND p.facility_id = $2`, billID, facilityID).
		Scan(&p.ID, &p.Method, &p.Due, &p.Received, &p.Change, &p.PaidAt, &p.PaidByID, &p.PaidByName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("bill payment: %w", err)
	}
	return &p, nil
}

func full(ctx context.Context, q queryer, facilityID string, b domain.Bill) (domain.Bill, error) {
	lines, err := loadLines(ctx, q, facilityID, b.ID)
	if err != nil {
		return domain.Bill{}, err
	}
	b.Lines, b.LineCount = lines, len(lines)
	b.Payment, err = loadPayment(ctx, q, facilityID, b.ID)
	return b, err
}

// Get returns a bill with lines and payment.
func (s *Postgres) Get(ctx context.Context, facilityID, id string) (domain.Bill, error) {
	b, err := scanBill(s.pool.QueryRow(ctx, `SELECT `+billCols+` FROM bills b WHERE b.id::text = $1 AND b.facility_id = $2::uuid`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Bill{}, domain.ErrBillNotFound
	}
	if err != nil {
		return domain.Bill{}, fmt.Errorf("get bill: %w", err)
	}
	return full(ctx, s.pool, facilityID, b)
}

// ByVisit returns a visit's bill.
func (s *Postgres) ByVisit(ctx context.Context, facilityID, visitID string) (domain.Bill, error) {
	b, err := scanBill(s.pool.QueryRow(ctx, `SELECT `+billCols+` FROM bills b WHERE b.visit_id::text = $1 AND b.facility_id = $2::uuid`, visitID, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Bill{}, domain.ErrBillNotFound
	}
	if err != nil {
		return domain.Bill{}, fmt.Errorf("bill by visit: %w", err)
	}
	return full(ctx, s.pool, facilityID, b)
}

// Open creates the visit's bill with the next number of the year, or returns the existing one.
func (s *Postgres) Open(ctx context.Context, facilityID string, n domain.NewBill) (domain.Bill, bool, error) {
	if b, err := s.ByVisit(ctx, facilityID, n.VisitID); err == nil {
		return b, false, nil
	} else if !errors.Is(err, domain.ErrBillNotFound) {
		return domain.Bill{}, false, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Bill{}, false, fmt.Errorf("open bill: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Serialise per visit so two racing opens produce one bill and one number.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "bill-open:"+facilityID+":"+n.VisitID); err != nil {
		return domain.Bill{}, false, fmt.Errorf("open bill lock: %w", err)
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bills WHERE visit_id::text = $1 AND facility_id = $2::uuid)`, n.VisitID, facilityID).Scan(&exists); err != nil {
		return domain.Bill{}, false, fmt.Errorf("open bill: %w", err)
	}
	if exists {
		_ = tx.Rollback(ctx)
		b, err := s.ByVisit(ctx, facilityID, n.VisitID)
		return b, false, err
	}
	year := time.Now().UTC().Year()
	if len(n.Date) >= 4 {
		if y, err := strconv.Atoi(n.Date[:4]); err == nil {
			year = y
		}
	}
	var seq int64
	if err := tx.QueryRow(ctx, `INSERT INTO bill_counters (facility_id, year, value) VALUES ($1::uuid, $2, 1)
		ON CONFLICT (facility_id, year) DO UPDATE SET value = bill_counters.value + 1 RETURNING value`, facilityID, year).Scan(&seq); err != nil {
		return domain.Bill{}, false, fmt.Errorf("bill number: %w", err)
	}
	number := fmt.Sprintf("BIL-%02d-%05d", year%100, seq)
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO bills (facility_id, visit_id, number, patient_id, patient_name, patient_age_label, doctor_id, doctor_name, bill_date, created_by, payer, visit_ref_type)
		VALUES ($1::uuid, $2::uuid, $3, NULLIF($4, '')::uuid, $5, $6, $7::uuid, $8, $9::date, NULLIF($10, '')::uuid, $11, $12) RETURNING id::text`,
		facilityID, n.VisitID, number, n.PatientID, n.PatientName, n.AgeLabel, n.DoctorID, n.DoctorName, n.Date, n.CreatedBy, payerOf(n.BPJS), refType(n.RefType)).Scan(&id); err != nil {
		return domain.Bill{}, false, fmt.Errorf("insert bill: %w", err)
	}
	if l := n.Consultation; l != nil {
		if err := insertLine(ctx, tx, facilityID, id, *l); err != nil {
			return domain.Bill{}, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Bill{}, false, fmt.Errorf("open bill: %w", err)
	}
	b, err := s.Get(ctx, facilityID, id)
	return b, true, err
}

func refType(t string) string {
	if t == "" {
		return "visit"
	}
	return t
}

func nullStr(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func insertLine(ctx context.Context, tx pgx.Tx, facilityID, billID string, l domain.Line) error {
	_, err := tx.Exec(ctx, `INSERT INTO bill_lines (bill_id, facility_id, kind, label, amount, covered, ref, note, line_date, source_module, source_id)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9::date, $10, $11)`,
		billID, facilityID, l.Kind, l.Label, l.Amount, l.Covered, nullStr(l.Ref), nullStr(l.Note), nullStr(l.Date), nullStr(l.SourceModule), nullStr(l.SourceID))
	if err != nil {
		return fmt.Errorf("insert bill line: %w", err)
	}
	return nil
}

// lock loads an open or paid bill row FOR UPDATE inside tx.
func lock(ctx context.Context, tx pgx.Tx, facilityID, id string) (domain.Bill, error) {
	b, err := scanBill(tx.QueryRow(ctx, `SELECT `+billCols+` FROM bills b WHERE b.id::text = $1 AND b.facility_id = $2::uuid FOR UPDATE`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Bill{}, domain.ErrBillNotFound
	}
	if err != nil {
		return domain.Bill{}, fmt.Errorf("lock bill: %w", err)
	}
	return b, nil
}

// AddLine adds a line to an open bill. A line from a module (source set) is added once: a repeat returns the bill unchanged. When the
// context carries a transaction (platform/db.WithTx) the line joins it and the owner commits (a ward dose books stock, the dose and its
// charge together); otherwise the call is its own transaction.
func (s *Postgres) AddLine(ctx context.Context, facilityID, billID string, l domain.Line) (domain.Bill, error) {
	var out domain.Bill
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		b, err := lock(ctx, tx, facilityID, billID)
		if err != nil {
			return err
		}
		if b.Status == domain.StatusPaid {
			return domain.ErrAlreadyPaid
		}
		if l.SourceModule != "" {
			var dup bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bill_lines WHERE bill_id = $1::uuid AND source_module = $2 AND source_id = $3)`, billID, l.SourceModule, l.SourceID).Scan(&dup); err != nil {
				return fmt.Errorf("add line: %w", err)
			}
			if dup {
				out, err = full(ctx, tx, facilityID, b)
				return err
			}
		}
		if err := insertLine(ctx, tx, facilityID, billID, l); err != nil {
			return err
		}
		out, err = full(ctx, tx, facilityID, b)
		return err
	})
	if err != nil {
		return domain.Bill{}, err
	}
	return out, nil
}

func (s *Postgres) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	if outer, ok := db.TxFrom(ctx); ok {
		return fn(outer)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// RemoveLine removes a line of an open bill if removable allows its kind.
func (s *Postgres) RemoveLine(ctx context.Context, facilityID, billID, lineID string, removable func(domain.Line) bool) (domain.Bill, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Bill{}, fmt.Errorf("remove line: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b, err := lock(ctx, tx, facilityID, billID)
	if err != nil {
		return domain.Bill{}, err
	}
	if b.Status == domain.StatusPaid {
		return domain.Bill{}, domain.ErrAlreadyPaid
	}
	lines, err := loadLines(ctx, tx, facilityID, billID)
	if err != nil {
		return domain.Bill{}, err
	}
	var target *domain.Line
	for i := range lines {
		if lines[i].ID == lineID {
			target = &lines[i]
		}
	}
	if target == nil {
		return domain.Bill{}, domain.ErrLineNotFound
	}
	if !removable(*target) {
		return domain.Bill{}, domain.ErrLineNotRemovable
	}
	if _, err := tx.Exec(ctx, `DELETE FROM bill_lines WHERE id::text = $1 AND bill_id = $2::uuid AND facility_id = $3::uuid`, lineID, billID, facilityID); err != nil {
		return domain.Bill{}, fmt.Errorf("remove line: %w", err)
	}
	out, err := full(ctx, tx, facilityID, b)
	if err != nil {
		return domain.Bill{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Bill{}, fmt.Errorf("remove line: %w", err)
	}
	return out, nil
}

// Pay locks the bill, lets decide build the payment from its current lines, and stores payment and status together.
func (s *Postgres) Pay(ctx context.Context, facilityID, billID, key string, decide func(domain.Bill) (domain.Payment, error)) (domain.Bill, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Bill{}, fmt.Errorf("pay: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b, err := lock(ctx, tx, facilityID, billID)
	if err != nil {
		return domain.Bill{}, err
	}
	if b.Status == domain.StatusPaid {
		return domain.Bill{}, domain.ErrAlreadyPaid
	}
	if b, err = full(ctx, tx, facilityID, b); err != nil {
		return domain.Bill{}, err
	}
	p, err := decide(b)
	if err != nil {
		return domain.Bill{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO bill_payments (bill_id, facility_id, method, due, received, change_amount, paid_by, paid_at, idempotency_key)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, NULLIF($7, '')::uuid, $8, $9)`,
		billID, facilityID, p.Method, p.Due, p.Received, p.Change, p.PaidByID, p.PaidAt, nullStr(key)); err != nil {
		return domain.Bill{}, fmt.Errorf("insert payment: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE bills SET status = 'paid', paid_at = $3 WHERE id = $1::uuid AND facility_id = $2::uuid`, billID, facilityID, p.PaidAt); err != nil {
		return domain.Bill{}, fmt.Errorf("mark paid: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Bill{}, fmt.Errorf("pay: %w", err)
	}
	return s.Get(ctx, facilityID, billID)
}

func encodeCursor(open bool, number string) string {
	f := "1"
	if open {
		f = "0"
	}
	return base64.RawURLEncoding.EncodeToString([]byte(f + "|" + number))
}

// List returns bills: open first, then newest number first, with totals but no lines.
func (s *Postgres) List(ctx context.Context, facilityID string, f domain.ListFilter) ([]domain.Bill, string, error) {
	args := []any{facilityID}
	where := []string{"b.facility_id = $1::uuid"}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	if f.From != "" {
		add("b.bill_date >= ?::date", f.From)
	}
	if f.To != "" {
		add("b.bill_date <= ?::date", f.To)
	}
	if f.Status != "" {
		add("b.status = ?", f.Status)
	}
	if f.DoctorID != "" {
		add("b.doctor_id = ?::uuid", f.DoctorID)
	}
	if f.PatientID != "" {
		add("b.patient_id = ?::uuid", f.PatientID)
	}
	if f.VisitID != "" {
		add("b.visit_id = ?::uuid", f.VisitID)
	}
	if f.Query != "" {
		r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
		args = append(args, r.Replace(f.Query)+"%", "%"+r.Replace(f.Query)+"%")
		where = append(where, fmt.Sprintf(`(upper(b.number) LIKE upper($%d) ESCAPE '\' OR b.patient_name ILIKE $%d ESCAPE '\')`, len(args)-1, len(args)))
	}
	if f.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(f.Cursor)
		flag, number, ok := strings.Cut(string(raw), "|")
		if err != nil || !ok || (flag != "0" && flag != "1") {
			return nil, "", domain.ErrInvalidCursor
		}
		args = append(args, flag, number)
		// Order is (paid::int ASC, number DESC): the next page holds rows after the cursor in that order.
		where = append(where, fmt.Sprintf(`((b.status = 'paid')::int > $%d::int OR ((b.status = 'paid')::int = $%d::int AND b.number < $%d))`, len(args)-1, len(args)-1, len(args)))
	}
	limit := f.Limit
	if limit < 1 {
		limit = domain.DefaultLimit
	}
	rows, err := s.pool.Query(ctx, `SELECT `+billCols+`,
		(SELECT count(*) FROM bill_lines l WHERE l.bill_id = b.id)::int,
		COALESCE((SELECT sum(amount) FROM bill_lines l WHERE l.bill_id = b.id), 0)::bigint,
		COALESCE((SELECT sum(amount) FROM bill_lines l WHERE l.bill_id = b.id AND l.covered), 0)::bigint
		FROM bills b WHERE `+strings.Join(where, " AND ")+` ORDER BY (b.status = 'paid')::int, b.number DESC LIMIT `+strconv.Itoa(limit+1), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list bills: %w", err)
	}
	defer rows.Close()
	out := []domain.Bill{}
	for rows.Next() {
		var b domain.Bill
		var total, covered int64
		if err := rows.Scan(&b.ID, &b.FacilityID, &b.Number, &b.VisitID, &b.RefType, &b.PatientID, &b.PatientName, &b.AgeLabel, &b.DoctorID, &b.DoctorName, &b.Date, &b.Status, &b.BPJS, &b.CreatedAt, &b.PaidAt,
			&b.LineCount, &total, &covered); err != nil {
			return nil, "", fmt.Errorf("scan bill: %w", err)
		}
		b.ListTotals = &domain.Totals{Total: total, Covered: covered, Payable: total - covered}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("list bills: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = encodeCursor(last.Status == domain.StatusOpen, last.Number)
	}
	return out, next, nil
}

// BilledVisits returns which of the visits already have a bill.
func (s *Postgres) BilledVisits(ctx context.Context, facilityID string, visitIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(visitIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT visit_id::text FROM bills WHERE facility_id = $1::uuid AND visit_id::text = ANY($2)`, facilityID, visitIDs)
	if err != nil {
		return nil, fmt.Errorf("billed visits: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan billed visit: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// Summary counts the day's bills. Collected is what the day's paid bills took (payment.due), by the bill's date.
func (s *Postgres) Summary(ctx context.Context, facilityID, date string) (domain.Summary, error) {
	sum := domain.Summary{Date: date}
	err := s.pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE b.status = 'open')::int,
		COALESCE(sum((SELECT COALESCE(sum(l.amount) FILTER (WHERE NOT l.covered), 0) FROM bill_lines l WHERE l.bill_id = b.id)) FILTER (WHERE b.status = 'open'), 0)::bigint,
		count(*) FILTER (WHERE b.status = 'paid')::int,
		COALESCE(sum(p.due) FILTER (WHERE b.status = 'paid'), 0)::bigint,
		COALESCE(sum((SELECT COALESCE(sum(l.amount) FILTER (WHERE l.covered), 0) FROM bill_lines l WHERE l.bill_id = b.id)) FILTER (WHERE b.status = 'paid'), 0)::bigint
		FROM bills b LEFT JOIN bill_payments p ON p.bill_id = b.id
		WHERE b.facility_id = $1::uuid AND b.bill_date = $2::date`, facilityID, date).
		Scan(&sum.OpenCount, &sum.OpenPayable, &sum.PaidCount, &sum.Collected, &sum.CoveredByBPJS)
	if err != nil {
		return domain.Summary{}, fmt.Errorf("bill summary: %w", err)
	}
	return sum, nil
}

func payerOf(bpjs bool) string {
	if bpjs {
		return "bpjs"
	}
	return "private"
}

// Collected is the money taken in the window: the amount due of the payments recorded in it.
func (s *Postgres) Collected(ctx context.Context, facilityID string, from, to time.Time) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(due), 0)::bigint FROM bill_payments WHERE facility_id = $1 AND paid_at >= $2 AND paid_at < $3`, facilityID, from, to).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("collected: %w", err)
	}
	return n, nil
}

// ForPatient returns the newest bills of a patient with their lines and payments, in three queries however many bills.
func (s *Postgres) ForPatient(ctx context.Context, facilityID, patientID string, limit int) ([]domain.Bill, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+billCols+` FROM bills b WHERE b.facility_id = $1::uuid AND b.patient_id = $2::uuid
		ORDER BY b.bill_date DESC, b.number DESC LIMIT $3`, facilityID, patientID, limit)
	if err != nil {
		return nil, fmt.Errorf("patient bills: %w", err)
	}
	return s.collect(ctx, facilityID, rows)
}

// collect reads bill rows and attaches their lines and payments in two more queries, however many bills.
func (s *Postgres) collect(ctx context.Context, facilityID string, rows pgx.Rows) ([]domain.Bill, error) {
	var out []domain.Bill
	index := map[string]int{}
	var ids []string
	for rows.Next() {
		b, err := scanBill(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan patient bill: %w", err)
		}
		b.Lines = []domain.Line{}
		index[b.ID] = len(out)
		ids = append(ids, b.ID)
		out = append(out, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	lr, err := s.pool.Query(ctx, `SELECT bill_id::text, `+lineCols+` FROM bill_lines WHERE facility_id = $1::uuid AND bill_id::text = ANY($2) ORDER BY created_at, id`, facilityID, ids)
	if err != nil {
		return nil, fmt.Errorf("patient bill lines: %w", err)
	}
	for lr.Next() {
		var billID string
		var l domain.Line
		if err := lr.Scan(&billID, &l.ID, &l.Kind, &l.Label, &l.Amount, &l.Covered, &l.Ref, &l.Note, &l.Date, &l.SourceModule, &l.SourceID, &l.CreatedAt); err != nil {
			lr.Close()
			return nil, fmt.Errorf("scan patient bill line: %w", err)
		}
		b := &out[index[billID]]
		b.Lines = append(b.Lines, l)
	}
	lr.Close()
	if err := lr.Err(); err != nil {
		return nil, err
	}
	pr, err := s.pool.Query(ctx, `SELECT p.bill_id::text, p.id::text, p.method, p.due, p.received, p.change_amount, p.paid_at FROM bill_payments p
		WHERE p.facility_id = $1::uuid AND p.bill_id::text = ANY($2)`, facilityID, ids)
	if err != nil {
		return nil, fmt.Errorf("patient bill payments: %w", err)
	}
	defer pr.Close()
	for pr.Next() {
		var billID string
		var p domain.Payment
		if err := pr.Scan(&billID, &p.ID, &p.Method, &p.Due, &p.Received, &p.Change, &p.PaidAt); err != nil {
			return nil, fmt.Errorf("scan patient bill payment: %w", err)
		}
		out[index[billID]].Payment = &p
	}
	for i := range out {
		out[i].LineCount = len(out[i].Lines)
	}
	return out, pr.Err()
}

// PaidBetween returns the bills paid in [from, to) with lines and payment, oldest payment first (the accounting feed).
func (s *Postgres) PaidBetween(ctx context.Context, facilityID string, from, to time.Time) ([]domain.Bill, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+billCols+` FROM bills b JOIN bill_payments p ON p.bill_id = b.id
		WHERE b.facility_id = $1::uuid AND p.facility_id = $1::uuid AND p.paid_at >= $2 AND p.paid_at < $3 ORDER BY p.paid_at, b.id`, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("paid bills: %w", err)
	}
	return s.collect(ctx, facilityID, rows)
}

// PaidByIDs returns the paid bills among ids with lines and payment.
func (s *Postgres) PaidByIDs(ctx context.Context, facilityID string, ids []string) ([]domain.Bill, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+billCols+` FROM bills b JOIN bill_payments p ON p.bill_id = b.id
		WHERE b.facility_id = $1::uuid AND p.facility_id = $1::uuid AND b.id::text = ANY($2) ORDER BY p.paid_at, b.id`, facilityID, ids)
	if err != nil {
		return nil, fmt.Errorf("paid bills by id: %w", err)
	}
	return s.collect(ctx, facilityID, rows)
}

// OpenCount counts the facility's unpaid bills.
func (s *Postgres) OpenCount(ctx context.Context, facilityID string) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM bills WHERE facility_id = $1::uuid AND status = 'open'`, facilityID).Scan(&n); err != nil {
		return 0, fmt.Errorf("open bills: %w", err)
	}
	return n, nil
}
