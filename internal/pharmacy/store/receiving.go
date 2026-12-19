package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

func personOf(ctx context.Context, q querier, userID string) domain.Person {
	p := domain.Person{ID: userID}
	_ = q.QueryRow(ctx, `SELECT COALESCE(full_name, '') FROM users WHERE id = $1::uuid`, userID).Scan(&p.Name)
	return p
}

type poLine struct {
	qty, received int
	cost          int64
}

func loadPOLines(ctx context.Context, tx pgx.Tx, facilityID, poID string) (map[string]*poLine, error) {
	rows, err := tx.Query(ctx, `SELECT product_id::text, qty, received, unit_cost FROM purchase_order_lines WHERE facility_id = $1::uuid AND po_id = $2::uuid FOR UPDATE`, facilityID, poID)
	if err != nil {
		return nil, fmt.Errorf("lock order lines: %w", err)
	}
	defer rows.Close()
	out := map[string]*poLine{}
	for rows.Next() {
		var pid string
		l := &poLine{}
		if err := rows.Scan(&pid, &l.qty, &l.received, &l.cost); err != nil {
			return nil, fmt.Errorf("scan order line: %w", err)
		}
		out[pid] = l
	}
	return out, rows.Err()
}

func allComplete(ls map[string]*poLine) bool {
	for _, l := range ls {
		if l.received < l.qty {
			return false
		}
	}
	return true
}

// ReceiveOrder books a delivery against an order: batches, `receive` movements, order lines and status, all in one transaction.
func (s *Postgres) ReceiveOrder(ctx context.Context, facilityID, userID, today, poID string, in domain.ReceiptInput, controlled bool) (domain.PurchaseOrder, []domain.Batch, domain.Receipt, error) {
	var order domain.PurchaseOrder
	var batches []domain.Batch
	var rc domain.Receipt
	for attempt := 0; ; attempt++ {
		err := s.inTx(ctx, func(tx pgx.Tx) error {
			status, _, _, _, err := lockOrder(ctx, tx, facilityID, poID)
			if err != nil {
				return err
			}
			if !domain.Transitions[domain.ActReceive].Allows(status) {
				return &domain.InvalidTransitionError{From: status, To: domain.POReceived}
			}
			var number string
			if err := tx.QueryRow(ctx, `SELECT number FROM purchase_orders WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, poID).Scan(&number); err != nil {
				return fmt.Errorf("order number: %w", err)
			}
			lines, err := loadPOLines(ctx, tx, facilityID, poID)
			if err != nil {
				return err
			}
			witness := ""
			if controlled {
				witness = in.WitnessID
			}
			ids := []string{}
			seen := map[string]bool{}
			for _, l := range in.Lines {
				pl, ok := lines[l.ProductID]
				if !ok {
					return domain.ErrReceiptLineNotOnOrder
				}
				if l.Received > pl.qty-pl.received {
					return domain.ErrOverReceipt
				}
				reason := number
				if l.Problem != "" {
					reason += ", held: " + l.Problem
				}
				cost := pl.cost
				id, _, err := receiveTx(ctx, tx, facilityID, userID, today, domain.ReceiveInput{ProductID: l.ProductID, BatchNo: l.BatchNo, Expiry: l.Expiry, Qty: l.Received,
					UnitCost: &cost, Shelf: l.Shelf, Reason: reason, WitnessID: witness}, rxOpts{poID: poID, hold: l.Problem, fromOrder: true, ref: in.DeliveryNote})
				if err != nil {
					return err
				}
				pl.received += l.Received
				if _, err := tx.Exec(ctx, `UPDATE purchase_order_lines SET received = $4 WHERE facility_id = $1::uuid AND po_id = $2::uuid AND product_id = $3::uuid`, facilityID, poID, l.ProductID, pl.received); err != nil {
					return fmt.Errorf("update line: %w", err)
				}
				if !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
			next := domain.POPartly
			if allComplete(lines) {
				next = domain.POReceived
			}
			if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET status = $3 WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, poID, next); err != nil {
				return fmt.Errorf("update order status: %w", err)
			}
			rc = domain.Receipt{DeliveryNote: in.DeliveryNote}
			if err := tx.QueryRow(ctx, `INSERT INTO po_receipts (facility_id, po_id, delivery_note, witness_user_id, by_user_id) VALUES ($1::uuid, $2::uuid, $3, $4::uuid, $5::uuid) RETURNING at`,
				facilityID, poID, nullIfEmpty(in.DeliveryNote), nullUUID(witness), userID).Scan(&rc.At); err != nil {
				return fmt.Errorf("insert receipt: %w", err)
			}
			rc.By = personOf(ctx, tx, userID)
			batches = batches[:0]
			for _, id := range ids {
				b, err := getBatch(ctx, tx, facilityID, id, today)
				if err != nil {
					return err
				}
				batches = append(batches, b)
			}
			order, err = getOrder(ctx, tx, facilityID, poID)
			return err
		})
		if code, _ := pgCode(err); code == "23505" && attempt == 0 { // a racing receipt created the same new batch number
			continue
		}
		return order, batches, rc, err
	}
}

func nextCreditNumber(ctx context.Context, tx pgx.Tx, facilityID string) (string, error) {
	var n int64
	if err := tx.QueryRow(ctx, `INSERT INTO credit_counters (facility_id, last_seq) VALUES ($1::uuid, 1)
		ON CONFLICT (facility_id) DO UPDATE SET last_seq = credit_counters.last_seq + 1 RETURNING last_seq`, facilityID).Scan(&n); err != nil {
		return "", fmt.Errorf("credit counter: %w", err)
	}
	return fmt.Sprintf("CN-%03d", n), nil
}

// #nosec G101 -- SQL text, not a credential
const creditSelect = `SELECT c.id::text, c.number, c.supplier_id::text, COALESCE(po.number, ''), COALESCE(c.product_id::text, ''), c.reason, c.status, c.qty, c.amount, c.asked_at,
	(c.asked_at AT TIME ZONE 'Asia/Jakarta')::date::text, COALESCE((c.received_at AT TIME ZONE 'Asia/Jakarta')::date::text, '')
	FROM supplier_credits c LEFT JOIN purchase_orders po ON po.id = c.po_id`

func scanCredit(r pgx.Row) (domain.Credit, error) {
	var c domain.Credit
	err := r.Scan(&c.ID, &c.Number, &c.SupplierID, &c.PONumber, &c.ProductID, &c.Reason, &c.Status, &c.Qty, &c.Amount, &c.AskedAt, &c.AskedDate, &c.ReceivedDate)
	return c, err
}

// ReportProblem records a delivery problem and its remedy in one transaction.
func (s *Postgres) ReportProblem(ctx context.Context, facilityID, userID, today, poID string, in domain.ProblemInput) (domain.ProblemOutcome, error) {
	var out domain.ProblemOutcome
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		status, _, _, _, err := lockOrder(ctx, tx, facilityID, poID)
		if err != nil {
			return err
		}
		if status != domain.POPartly && status != domain.POReceived && status != domain.POClosed {
			return domain.ErrDeliveryNotBooked
		}
		var number, supplierID string
		if err := tx.QueryRow(ctx, `SELECT number, supplier_id::text FROM purchase_orders WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, poID).Scan(&number, &supplierID); err != nil {
			return fmt.Errorf("order: %w", err)
		}
		lines, err := loadPOLines(ctx, tx, facilityID, poID)
		if err != nil {
			return err
		}
		pl, ok := lines[in.ProductID]
		if !ok {
			return domain.ErrLineNotOnOrder
		}
		var qty *int
		var creditID string
		var credit *domain.Credit
		addCredit := func(amount int64, q int, reason string) error {
			num, err := nextCreditNumber(ctx, tx, facilityID)
			if err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `INSERT INTO supplier_credits (facility_id, number, supplier_id, po_id, product_id, qty, amount, reason) VALUES ($1::uuid, $2, $3::uuid, $4::uuid, $5::uuid, $6, $7, $8) RETURNING id::text`,
				facilityID, num, supplierID, poID, in.ProductID, q, amount, reason).Scan(&creditID); err != nil {
				return fmt.Errorf("insert credit: %w", err)
			}
			c, err := scanCredit(tx.QueryRow(ctx, creditSelect+` WHERE c.facility_id = $1::uuid AND c.id = $2::uuid`, facilityID, creditID))
			if err != nil {
				return fmt.Errorf("read credit: %w", err)
			}
			credit = &c
			return nil
		}
		switch in.Type {
		case domain.ProblemShort:
			if pl.received <= 0 || pl.received >= pl.qty {
				return domain.ErrNothingMissing
			}
			if in.Choice != domain.ChoiceCredit && in.Choice != domain.ChoiceLater && in.Choice != domain.ChoiceCancel {
				return domain.ErrChoiceRequired
			}
			missing := pl.qty - pl.received
			qty = &missing
			out.Missing = missing
			switch in.Choice {
			case domain.ChoiceCredit:
				if err := addCredit(int64(missing)*pl.cost, missing, "Short delivery on "+number); err != nil {
					return err
				}
			case domain.ChoiceCancel:
				if _, err := tx.Exec(ctx, `UPDATE purchase_order_lines SET qty = received, note = $4 WHERE facility_id = $1::uuid AND po_id = $2::uuid AND product_id = $3::uuid`,
					facilityID, poID, in.ProductID, fmt.Sprintf("Missing %d cancelled", missing)); err != nil {
					return fmt.Errorf("cancel missing: %w", err)
				}
				pl.qty = pl.received
				if status == domain.POPartly && allComplete(lines) {
					if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET status = 'received' WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, poID); err != nil {
						return fmt.Errorf("complete order: %w", err)
					}
				}
			}
		case domain.ProblemWrongPrice:
			if in.ChargedPrice == nil || *in.ChargedPrice <= pl.cost {
				return domain.ErrPriceNotHigher
			}
			if pl.received <= 0 {
				return domain.ErrNothingReceived
			}
			q := pl.received
			qty = &q
			if err := addCredit((*in.ChargedPrice-pl.cost)*int64(q), q, "Price difference on "+number); err != nil {
				return err
			}
		default:
			if in.BatchID == "" {
				return domain.ErrBatchRequired
			}
			var batchNo string
			err := tx.QueryRow(ctx, `SELECT batch_no FROM batches WHERE facility_id = $1::uuid AND id = $2::uuid AND po_id = $3::uuid AND product_id = $4::uuid`,
				facilityID, in.BatchID, poID, in.ProductID).Scan(&batchNo)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrBatchRequired
			}
			if err != nil {
				return fmt.Errorf("find batch: %w", err)
			}
			out.BatchNo = batchNo
			reason := domain.ProblemTitles[in.Type]
			if in.Note != "" {
				reason += ": " + in.Note
			}
			if err := holdTx(ctx, tx, facilityID, userID, in.BatchID, reason); err != nil {
				return err
			}
		}
		p := domain.Problem{Type: in.Type, ProductID: in.ProductID, BatchID: in.BatchID, Choice: in.Choice, Note: in.Note, Qty: qty, CreditID: creditID}
		if err := tx.QueryRow(ctx, `INSERT INTO delivery_problems (facility_id, po_id, type, product_id, batch_id, qty, choice, note, credit_id, by_user_id)
			VALUES ($1::uuid, $2::uuid, $3, $4::uuid, $5::uuid, $6, $7, $8, $9::uuid, $10::uuid) RETURNING id::text, at`,
			facilityID, poID, in.Type, in.ProductID, nullUUID(in.BatchID), qty, nullIfEmpty(in.Choice), nullIfEmpty(in.Note), nullUUID(creditID), userID).Scan(&p.ID, &p.At); err != nil {
			return fmt.Errorf("insert problem: %w", err)
		}
		p.By = personOf(ctx, tx, userID)
		_ = tx.QueryRow(ctx, `SELECT COALESCE(delivery_note, '') FROM po_receipts WHERE facility_id = $1::uuid AND po_id = $2::uuid ORDER BY at DESC LIMIT 1`, facilityID, poID).Scan(&out.DeliveryNote)
		out.Problem, out.Credit = p, credit
		out.Order, err = getOrder(ctx, tx, facilityID, poID)
		return err
	})
	return out, err
}

// ListCredits returns up to Limit+1 credit notes (newest first) and the total still asked.
func (s *Postgres) ListCredits(ctx context.Context, facilityID string, q domain.CreditQuery) ([]domain.Credit, int64, error) {
	where := []string{"c.facility_id = $1::uuid"}
	args := []any{facilityID}
	add := func(cond string, v ...any) {
		args = append(args, v...)
		where = append(where, cond)
	}
	if q.SupplierID != "" {
		add(fmt.Sprintf("c.supplier_id = $%d::uuid", len(args)+1), q.SupplierID)
	}
	var open int64
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(c.amount), 0)::bigint FROM supplier_credits c WHERE `+strings.Join(where, " AND ")+` AND c.status = 'asked'`, args...).Scan(&open); err != nil {
		return nil, 0, fmt.Errorf("open credits: %w", err)
	}
	if q.Status != "" {
		add(fmt.Sprintf("c.status = $%d", len(args)+1), q.Status)
	}
	if q.AfterAt != nil {
		add(fmt.Sprintf("(c.asked_at, c.id) < ($%d::timestamptz, $%d::uuid)", len(args)+1, len(args)+2), *q.AfterAt, q.AfterID)
	}
	args = append(args, q.Limit+1)
	rows, err := s.pool.Query(ctx, creditSelect+` WHERE `+strings.Join(where, " AND ")+fmt.Sprintf(` ORDER BY c.asked_at DESC, c.id DESC LIMIT $%d`, len(args)), args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list credits: %w", err)
	}
	defer rows.Close()
	var out []domain.Credit
	for rows.Next() {
		c, err := scanCredit(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan credit: %w", err)
		}
		out = append(out, c)
	}
	return out, open, rows.Err()
}

// ReceiveCredit marks a credit note received; one from a short delivery lowers the order line and may close the order.
func (s *Postgres) ReceiveCredit(ctx context.Context, facilityID, userID, id string) (domain.Credit, error) {
	var out domain.Credit
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var status, number string
		var qty *int
		err := tx.QueryRow(ctx, `SELECT status, number, qty FROM supplier_credits WHERE facility_id = $1::uuid AND id = $2::uuid FOR UPDATE`, facilityID, id).Scan(&status, &number, &qty)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrCreditNotFound
		}
		if err != nil {
			return fmt.Errorf("lock credit: %w", err)
		}
		if status == domain.CreditReceived {
			return domain.ErrCreditReceived
		}
		if _, err := tx.Exec(ctx, `UPDATE supplier_credits SET status = 'received', received_at = now(), received_by = $3::uuid WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, id, userID); err != nil {
			return fmt.Errorf("receive credit: %w", err)
		}
		var poID, productID string
		err = tx.QueryRow(ctx, `SELECT po_id::text, product_id::text FROM delivery_problems WHERE facility_id = $1::uuid AND credit_id = $2::uuid AND type = 'short' AND choice = 'credit'`, facilityID, id).Scan(&poID, &productID)
		if err == nil {
			if _, _, _, _, err := lockOrder(ctx, tx, facilityID, poID); err != nil {
				return err
			}
			n := 0
			if qty != nil {
				n = *qty
			}
			if _, err := tx.Exec(ctx, `UPDATE purchase_order_lines SET qty = received, note = $4 WHERE facility_id = $1::uuid AND po_id = $2::uuid AND product_id = $3::uuid`,
				facilityID, poID, productID, fmt.Sprintf("Credit note %s received for %d", number, n)); err != nil {
				return fmt.Errorf("lower line: %w", err)
			}
			lines, err := loadPOLines(ctx, tx, facilityID, poID)
			if err != nil {
				return err
			}
			if allComplete(lines) {
				if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET status = 'closed', closed_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid AND status = 'partly'`, facilityID, poID); err != nil {
					return fmt.Errorf("close order: %w", err)
				}
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("find problem: %w", err)
		}
		out, err = scanCredit(tx.QueryRow(ctx, creditSelect+` WHERE c.facility_id = $1::uuid AND c.id = $2::uuid`, facilityID, id))
		return err
	})
	return out, err
}

const invoiceSelect = `SELECT i.id::text, i.number, i.supplier_id::text, COALESCE(po.number, ''), i.status, i.date::text, i.due::text, i.amount,
	CASE WHEN i.po_id IS NULL THEN NULL ELSE i.amount - COALESCE((SELECT sum(l.received::bigint * l.unit_cost) FROM purchase_order_lines l WHERE l.po_id = i.po_id), 0) END,
	COALESCE(i.paid_on::text, ''), (i.status = 'unpaid' AND i.due < $2::date), COALESCE(i.paid_by::text, ''), COALESCE(u.full_name, ''), i.created_at
	FROM supplier_invoices i LEFT JOIN purchase_orders po ON po.id = i.po_id LEFT JOIN users u ON u.id = i.paid_by`

func scanInvoice(r pgx.Row) (domain.Invoice, error) {
	var v domain.Invoice
	var paidBy, paidName string
	err := r.Scan(&v.ID, &v.Number, &v.SupplierID, &v.PONumber, &v.Status, &v.Date, &v.Due, &v.Amount, &v.Mismatch, &v.PaidOn, &v.Overdue, &paidBy, &paidName, &v.CreatedAt)
	if paidBy != "" {
		v.PaidBy = &domain.Person{ID: paidBy, Name: paidName}
	}
	return v, err
}

// ListInvoices returns up to Limit+1 invoices (by due date) and the unpaid total.
func (s *Postgres) ListInvoices(ctx context.Context, facilityID, today string, q domain.InvoiceQuery) ([]domain.Invoice, int64, error) {
	where := []string{"i.facility_id = $1::uuid"}
	args := []any{facilityID, today}
	add := func(cond string, v ...any) {
		args = append(args, v...)
		where = append(where, cond)
	}
	if q.SupplierID != "" {
		add(fmt.Sprintf("i.supplier_id = $%d::uuid", len(args)+1), q.SupplierID)
	}
	var unpaid int64
	totalArgs := []any{facilityID}
	totalSQL := `SELECT COALESCE(sum(amount), 0)::bigint FROM supplier_invoices WHERE facility_id = $1::uuid AND status = 'unpaid'`
	if q.SupplierID != "" {
		totalSQL += ` AND supplier_id = $2::uuid`
		totalArgs = append(totalArgs, q.SupplierID)
	}
	if err := s.pool.QueryRow(ctx, totalSQL, totalArgs...).Scan(&unpaid); err != nil {
		return nil, 0, fmt.Errorf("unpaid total: %w", err)
	}
	if q.Status != "" {
		add(fmt.Sprintf("i.status = $%d", len(args)+1), q.Status)
	}
	if q.DueBefore != "" {
		add(fmt.Sprintf("i.due < $%d::date", len(args)+1), q.DueBefore)
	}
	if q.AfterID != "" {
		add(fmt.Sprintf("(i.due, i.id) > ($%d::date, $%d::uuid)", len(args)+1, len(args)+2), q.AfterDue, q.AfterID)
	}
	args = append(args, q.Limit+1)
	rows, err := s.pool.Query(ctx, invoiceSelect+` WHERE `+strings.Join(where, " AND ")+fmt.Sprintf(` ORDER BY i.due, i.id LIMIT $%d`, len(args)), args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list invoices: %w", err)
	}
	defer rows.Close()
	var out []domain.Invoice
	for rows.Next() {
		v, err := scanInvoice(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan invoice: %w", err)
		}
		out = append(out, v)
	}
	return out, unpaid, rows.Err()
}

func getInvoice(ctx context.Context, q querier, facilityID, today, id string) (domain.Invoice, error) {
	v, err := scanInvoice(q.QueryRow(ctx, invoiceSelect+` WHERE i.facility_id = $1::uuid AND i.id = $3::uuid`, facilityID, today, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return v, domain.ErrInvoiceNotFound
	}
	if err != nil {
		return v, fmt.Errorf("get invoice: %w", err)
	}
	return v, nil
}

// CreateInvoice records a supplier invoice.
func (s *Postgres) CreateInvoice(ctx context.Context, facilityID, userID, today string, in domain.InvoiceInput) (domain.Invoice, error) {
	var out domain.Invoice
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var one int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM suppliers WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, in.SupplierID).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrSupplierNotFound
		} else if err != nil {
			return fmt.Errorf("check supplier: %w", err)
		}
		var poID any
		if in.PONumber != "" {
			var id string
			err := tx.QueryRow(ctx, `SELECT id::text FROM purchase_orders WHERE facility_id = $1::uuid AND upper(number) = upper($2)`, facilityID, in.PONumber).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrPONotFound
			}
			if err != nil {
				return fmt.Errorf("find order: %w", err)
			}
			poID = id
		}
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO supplier_invoices (facility_id, supplier_id, number, po_id, date, due, amount, created_by)
			VALUES ($1::uuid, $2::uuid, $3, $4::uuid, $5::date, $6::date, $7, $8::uuid) RETURNING id::text`,
			facilityID, in.SupplierID, in.Number, poID, in.Date, in.Due, in.Amount, userID).Scan(&id)
		if code, _ := pgCode(err); code == "23505" {
			return domain.ErrInvoiceExists
		}
		if err != nil {
			return fmt.Errorf("insert invoice: %w", err)
		}
		out, err = getInvoice(ctx, tx, facilityID, today, id)
		return err
	})
	return out, err
}

// PayInvoice marks an unpaid invoice paid.
func (s *Postgres) PayInvoice(ctx context.Context, facilityID, userID, today, id, paidOn, method, reference string) (domain.Invoice, error) {
	var out domain.Invoice
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx, `SELECT status FROM supplier_invoices WHERE facility_id = $1::uuid AND id = $2::uuid FOR UPDATE`, facilityID, id).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvoiceNotFound
		}
		if err != nil {
			return fmt.Errorf("lock invoice: %w", err)
		}
		if status == domain.InvoicePaid {
			return domain.ErrInvoicePaid
		}
		if _, err := tx.Exec(ctx, `UPDATE supplier_invoices SET status = 'paid', paid_on = $3::date, paid_by = $4::uuid, paid_method = $5, paid_ref = $6 WHERE facility_id = $1::uuid AND id = $2::uuid`,
			facilityID, id, paidOn, userID, nullIfEmpty(method), nullIfEmpty(reference)); err != nil {
			return fmt.Errorf("pay invoice: %w", err)
		}
		out, err = getInvoice(ctx, tx, facilityID, today, id)
		return err
	})
	return out, err
}
