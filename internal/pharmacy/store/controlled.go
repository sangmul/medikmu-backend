package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

// ControlledProducts lists the controlled products with their shelf balance and latest count line.
func (s *Postgres) ControlledProducts(ctx context.Context, facilityID string) ([]domain.ControlledProduct, error) {
	rows, err := s.pool.Query(ctx, `SELECT p.id::text, p.name, p.strength, p.unit, p.controlled_kind,
		COALESCE((SELECT sum(b.qty) FROM batches b WHERE b.facility_id = p.facility_id AND b.product_id = p.id), 0)::int, lc.at, lc.counted, lc.expected
		FROM products p LEFT JOIN LATERAL (
			SELECT c.at, l.counted, l.expected FROM controlled_count_lines l JOIN controlled_counts c ON c.id = l.count_id
			WHERE l.facility_id = p.facility_id AND l.product_id = p.id ORDER BY c.at DESC, c.id DESC LIMIT 1) lc ON true
		WHERE p.facility_id = $1::uuid AND p.controlled ORDER BY lower(p.name), p.id`, facilityID)
	if err != nil {
		return nil, fmt.Errorf("controlled products: %w", err)
	}
	defer rows.Close()
	var out []domain.ControlledProduct
	for rows.Next() {
		var p domain.ControlledProduct
		var at *time.Time
		var counted, expected *int
		if err := rows.Scan(&p.ProductID, &p.Name, &p.Strength, &p.Unit, &p.Kind, &p.Balance, &at, &counted, &expected); err != nil {
			return nil, fmt.Errorf("scan controlled product: %w", err)
		}
		if at != nil {
			p.LastCount = &domain.LastCount{At: *at, Counted: *counted, Expected: *expected}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func scanBookRow(r pgx.Row) (domain.BookRow, error) {
	var b domain.BookRow
	var byID, byName, wID, wName string
	var bal int64
	err := r.Scan(&b.MovementID, &b.At, &b.Type, &b.Qty, &bal, &b.Ref, &b.Reason, &b.BatchNo, &b.Product, &byID, &byName, &wID, &wName)
	b.Balance = int(bal)
	if byID != "" {
		b.By = &domain.Person{ID: byID, Name: byName}
	}
	if wID != "" {
		b.Witness = &domain.Person{ID: wID, Name: wName}
	}
	return b, err
}

// bookCols reads a movement with the running balance `bal` computed by the inner query.
const bookCols = `m.id::text, m.at, m.type, m.qty, m.bal, COALESCE(m.ref, ''), COALESCE(m.reason, ''), m.batch_no, m.product,
	COALESCE(m.by_user_id::text, ''), COALESCE(bu.full_name, ''), COALESCE(m.witness_user_id::text, ''), COALESCE(wu.full_name, '')`

// StockBook returns a window of the register with true running balances (computed over the whole history).
func (s *Postgres) StockBook(ctx context.Context, facilityID, productID string, q domain.BookQuery) (domain.StockBook, error) {
	var out domain.StockBook
	var opening, closing int64
	if q.From != nil {
		if err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(qty), 0) FROM stock_movements WHERE facility_id = $1::uuid AND product_id = $2::uuid AND at < $3`, facilityID, productID, *q.From).Scan(&opening); err != nil {
			return out, fmt.Errorf("opening balance: %w", err)
		}
	}
	if q.To != nil {
		if err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(qty), 0) FROM stock_movements WHERE facility_id = $1::uuid AND product_id = $2::uuid AND at < $3`, facilityID, productID, *q.To).Scan(&closing); err != nil {
			return out, fmt.Errorf("closing balance: %w", err)
		}
	} else if err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(qty), 0) FROM stock_movements WHERE facility_id = $1::uuid AND product_id = $2::uuid`, facilityID, productID).Scan(&closing); err != nil {
		return out, fmt.Errorf("closing balance: %w", err)
	}
	out.Opening, out.Closing = int(opening), int(closing)
	rows, err := s.pool.Query(ctx, `SELECT `+bookCols+` FROM (
			SELECT x.*, '' AS product, sum(x.qty) OVER (ORDER BY x.at, x.id) AS bal FROM stock_movements x WHERE x.facility_id = $1::uuid AND x.product_id = $2::uuid) m
		LEFT JOIN users bu ON bu.id = m.by_user_id LEFT JOIN users wu ON wu.id = m.witness_user_id
		WHERE ($3::timestamptz IS NULL OR m.at >= $3) AND ($4::timestamptz IS NULL OR m.at < $4) AND ($5::timestamptz IS NULL OR (m.at, m.id) > ($5, $6::uuid))
		ORDER BY m.at, m.id LIMIT $7`, facilityID, productID, q.From, q.To, q.AfterAt, nullUUID(q.AfterID), q.Limit+1)
	if err != nil {
		return out, fmt.Errorf("stock book: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		b, err := scanBookRow(rows)
		if err != nil {
			return out, fmt.Errorf("scan book row: %w", err)
		}
		out.Rows = append(out.Rows, b)
	}
	return out, rows.Err()
}

// SipnapRows lists the controlled movements of [from, to), balance per product over the whole history.
func (s *Postgres) SipnapRows(ctx context.Context, facilityID string, from, to time.Time) ([]domain.BookRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+bookCols+` FROM (
			SELECT x.*, p.name || CASE WHEN p.strength = '' THEN '' ELSE ' ' || p.strength END AS product,
				sum(x.qty) OVER (PARTITION BY x.product_id ORDER BY x.at, x.id) AS bal
			FROM stock_movements x JOIN products p ON p.id = x.product_id WHERE x.facility_id = $1::uuid AND p.controlled) m
		LEFT JOIN users bu ON bu.id = m.by_user_id LEFT JOIN users wu ON wu.id = m.witness_user_id
		WHERE m.at >= $2 AND m.at < $3 ORDER BY m.at, m.id`, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("sipnap rows: %w", err)
	}
	defer rows.Close()
	var out []domain.BookRow
	for rows.Next() {
		b, err := scanBookRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan sipnap row: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

type countBatch struct {
	id, no, order string
	qty           int
	cost          *int64
}

// CreateCount books a daily count of all controlled products.
func (s *Postgres) CreateCount(ctx context.Context, facilityID, userID, witnessID string, lines []domain.CountLine) (domain.Count, error) {
	var out domain.Count
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		// every controlled batch is locked, so a dispense during the count waits and expected is exact
		byProduct := map[string][]countBatch{}
		prows, err := tx.Query(ctx, `SELECT id::text FROM products WHERE facility_id = $1::uuid AND controlled`, facilityID)
		if err != nil {
			return fmt.Errorf("controlled products: %w", err)
		}
		var pids []string
		for prows.Next() {
			var id string
			if err := prows.Scan(&id); err != nil {
				prows.Close()
				return fmt.Errorf("scan product: %w", err)
			}
			pids = append(pids, id)
			byProduct[id] = nil
		}
		prows.Close()
		if err := prows.Err(); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT product_id::text, id::text, batch_no, qty, unit_cost, received_at::text || created_at::text FROM batches
			WHERE facility_id = $1::uuid AND product_id = ANY($2::uuid[]) ORDER BY id FOR UPDATE`, facilityID, pids)
		if err != nil {
			return fmt.Errorf("lock controlled batches: %w", err)
		}
		for rows.Next() {
			var pid, bid, no, ord string
			var qty int
			var cost *int64
			if err := rows.Scan(&pid, &bid, &no, &qty, &cost, &ord); err != nil {
				rows.Close()
				return fmt.Errorf("scan batch: %w", err)
			}
			byProduct[pid] = append(byProduct[pid], countBatch{bid, no, ord, qty, cost})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, bs := range byProduct { // newest first; locked in id order above so it cannot deadlock with a dispense
			sort.Slice(bs, func(i, j int) bool { return bs[i].order > bs[j].order })
		}
		if len(lines) != len(byProduct) {
			return domain.ErrCountIncomplete
		}
		var countID string
		if err := tx.QueryRow(ctx, `INSERT INTO controlled_counts (facility_id, by_user_id, witness_user_id) VALUES ($1::uuid, $2::uuid, $3::uuid) RETURNING id::text, at`,
			facilityID, userID, witnessID).Scan(&countID, &out.At); err != nil {
			return fmt.Errorf("insert count: %w", err)
		}
		out.ID, out.Lines, out.Differences = countID, nil, 0
		for _, l := range lines {
			batches, ok := byProduct[l.ProductID]
			if !ok {
				return domain.ErrCountIncomplete
			}
			expected := 0
			for _, b := range batches {
				expected += b.qty
			}
			if l.Counted != expected {
				if l.Reason == "" {
					return &domain.DifferenceUnexplainedError{ProductID: l.ProductID}
				}
				out.Differences++
				if err := bookDifference(ctx, tx, facilityID, userID, witnessID, l, expected, batches); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO controlled_count_lines (count_id, facility_id, product_id, expected, counted, reason) VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6)`,
				countID, facilityID, l.ProductID, expected, l.Counted, nullIfEmpty(l.Reason)); err != nil {
				return fmt.Errorf("insert count line: %w", err)
			}
			out.Lines = append(out.Lines, domain.CountResultLine{ProductID: l.ProductID, Expected: expected, Counted: l.Counted, Reason: l.Reason})
		}
		out.By, out.Witness = personOf(ctx, tx, userID), personOf(ctx, tx, witnessID)
		return nil
	})
	return out, err
}

// bookDifference writes the witnessed adjust movements of one product: a surplus goes to the newest batch with stock (else the newest batch),
// a deficit is taken from the newest batches first, never below 0.
func bookDifference(ctx context.Context, tx pgx.Tx, facilityID, userID, witnessID string, l domain.CountLine, expected int, batches []countBatch) error {
	reason := "Count difference: " + l.Reason
	apply := func(b countBatch, delta int) error {
		if _, err := tx.Exec(ctx, `UPDATE batches SET qty = qty + $3, updated_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, b.id, delta); err != nil {
			return fmt.Errorf("adjust batch: %w", err)
		}
		_, err := insertMovement(ctx, tx, facilityID, userID, newMovement{productID: l.ProductID, batchID: b.id, batchNo: b.no, typ: domain.MoveAdjust, qty: delta, reason: reason, cost: b.cost, witnessID: witnessID})
		return err
	}
	if l.Counted > expected {
		if len(batches) == 0 {
			return domain.ErrCountNoBatch
		}
		target := batches[0]
		for _, b := range batches {
			if b.qty > 0 {
				target = b
				break
			}
		}
		return apply(target, l.Counted-expected)
	}
	deficit := expected - l.Counted
	for _, b := range batches {
		if deficit == 0 {
			break
		}
		take := min(b.qty, deficit)
		if take == 0 {
			continue
		}
		if err := apply(b, -take); err != nil {
			return err
		}
		deficit -= take
	}
	return nil
}

// ListCounts returns up to Limit+1 counts, newest first.
func (s *Postgres) ListCounts(ctx context.Context, facilityID string, q domain.CountQuery) ([]domain.Count, error) {
	rows, err := s.pool.Query(ctx, `SELECT c.id::text, c.at, c.by_user_id::text, COALESCE(bu.full_name, ''), c.witness_user_id::text, COALESCE(wu.full_name, '')
		FROM controlled_counts c LEFT JOIN users bu ON bu.id = c.by_user_id LEFT JOIN users wu ON wu.id = c.witness_user_id
		WHERE c.facility_id = $1::uuid AND ($2::timestamptz IS NULL OR c.at >= $2) AND ($3::timestamptz IS NULL OR c.at < $3) AND ($4::timestamptz IS NULL OR (c.at, c.id) < ($4, $5::uuid))
		ORDER BY c.at DESC, c.id DESC LIMIT $6`, facilityID, q.From, q.To, q.AfterAt, nullUUID(q.AfterID), q.Limit+1)
	if err != nil {
		return nil, fmt.Errorf("list counts: %w", err)
	}
	defer rows.Close()
	var out []domain.Count
	at := map[string]int{}
	var ids []string
	for rows.Next() {
		var c domain.Count
		if err := rows.Scan(&c.ID, &c.At, &c.By.ID, &c.By.Name, &c.Witness.ID, &c.Witness.Name); err != nil {
			return nil, fmt.Errorf("scan count: %w", err)
		}
		at[c.ID] = len(out)
		ids = append(ids, c.ID)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return out, nil
	}
	lr, err := s.pool.Query(ctx, `SELECT count_id::text, product_id::text, expected, counted, COALESCE(reason, '') FROM controlled_count_lines WHERE facility_id = $1::uuid AND count_id = ANY($2::uuid[]) ORDER BY count_id, product_id`, facilityID, ids)
	if err != nil {
		return nil, fmt.Errorf("count lines: %w", err)
	}
	defer lr.Close()
	for lr.Next() {
		var cid string
		var l domain.CountResultLine
		if err := lr.Scan(&cid, &l.ProductID, &l.Expected, &l.Counted, &l.Reason); err != nil {
			return nil, fmt.Errorf("scan count line: %w", err)
		}
		c := &out[at[cid]]
		c.Lines = append(c.Lines, l)
		if l.Expected != l.Counted {
			c.Differences++
		}
	}
	return out, lr.Err()
}

// fillForms loads the order forms of the controlled orders in the slice.
func fillForms(ctx context.Context, q querier, facilityID string, orders []domain.PurchaseOrder) error {
	at := map[string]int{}
	var ids []string
	for i, o := range orders {
		if o.Kind == domain.KindControlled {
			at[o.ID] = i
			ids = append(ids, o.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT f.po_id::text, f.id::text, f.kind, f.number, f.copies, f.signed_at, COALESCE(f.signed_by::text, ''), COALESCE(u.full_name, ''), COALESCE(f.sipa, ''),
			COALESCE(array_agg(fp.product_id::text ORDER BY fp.product_id) FILTER (WHERE fp.product_id IS NOT NULL), '{}')
		FROM order_forms f LEFT JOIN users u ON u.id = f.signed_by LEFT JOIN order_form_products fp ON fp.form_id = f.id
		WHERE f.facility_id = $1::uuid AND f.po_id = ANY($2::uuid[]) GROUP BY f.id, u.full_name ORDER BY f.po_id, f.number`, facilityID, ids)
	if err != nil {
		return fmt.Errorf("order forms: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var po, by, byName string
		var f domain.Form
		if err := rows.Scan(&po, &f.ID, &f.Kind, &f.Number, &f.Copies, &f.SignedAt, &by, &byName, &f.SIPA, &f.ProductIDs); err != nil {
			return fmt.Errorf("scan form: %w", err)
		}
		if by != "" {
			f.SignedBy = &domain.Person{ID: by, Name: byName}
		}
		orders[at[po]].Forms = append(orders[at[po]].Forms, f)
	}
	return rows.Err()
}

func insertForms(ctx context.Context, tx pgx.Tx, facilityID, poID string, year int, lines []domain.LineInput) error {
	ids := make([]string, len(lines))
	for i, l := range lines {
		ids[i] = l.ProductID
	}
	rows, err := tx.Query(ctx, `SELECT id::text, controlled_kind FROM products WHERE facility_id = $1::uuid AND id = ANY($2::uuid[])`, facilityID, ids)
	if err != nil {
		return fmt.Errorf("product kinds: %w", err)
	}
	kinds := map[string]string{}
	for rows.Next() {
		var id, k string
		if err := rows.Scan(&id, &k); err != nil {
			rows.Close()
			return fmt.Errorf("scan kind: %w", err)
		}
		kinds[id] = k
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range domain.PlanForms(lines, kinds) {
		var seq int64
		if err := tx.QueryRow(ctx, `INSERT INTO form_counters (facility_id, kind, year, last_seq) VALUES ($1::uuid, $2, $3, 1)
			ON CONFLICT (facility_id, kind, year) DO UPDATE SET last_seq = form_counters.last_seq + 1 RETURNING last_seq`, facilityID, p.Kind, year).Scan(&seq); err != nil {
			return fmt.Errorf("form counter: %w", err)
		}
		letter := "N"
		if p.Kind == domain.KindPsychotropic {
			letter = "P"
		}
		var formID string
		if err := tx.QueryRow(ctx, `INSERT INTO order_forms (facility_id, po_id, kind, number, copies) VALUES ($1::uuid, $2::uuid, $3, $4, $5) RETURNING id::text`,
			facilityID, poID, p.Kind, fmt.Sprintf("SP-%s-%d-%03d", letter, year, seq), p.Copies).Scan(&formID); err != nil {
			return fmt.Errorf("insert form: %w", err)
		}
		for _, pid := range p.ProductIDs {
			if _, err := tx.Exec(ctx, `INSERT INTO order_form_products (form_id, product_id) VALUES ($1::uuid, $2::uuid)`, formID, pid); err != nil {
				return fmt.Errorf("insert form product: %w", err)
			}
		}
	}
	return nil
}

func getForm(ctx context.Context, q querier, facilityID, poID, formID string) (domain.Form, error) {
	orders := []domain.PurchaseOrder{{ID: poID, Kind: domain.KindControlled}}
	if err := fillForms(ctx, q, facilityID, orders); err != nil {
		return domain.Form{}, err
	}
	for _, f := range orders[0].Forms {
		if f.ID == formID {
			return f, nil
		}
	}
	return domain.Form{}, domain.ErrFormNotFound
}

// SignForm records that a form was signed. The form and the order are locked; only a draft order has forms to sign.
func (s *Postgres) SignForm(ctx context.Context, facilityID, userID, poID, formID, sipa string) (domain.Form, error) {
	var out domain.Form
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var signed *time.Time
		err := tx.QueryRow(ctx, `SELECT signed_at FROM order_forms WHERE facility_id = $1::uuid AND po_id = $2::uuid AND id = $3::uuid FOR UPDATE`, facilityID, poID, formID).Scan(&signed)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrFormNotFound
		}
		if err != nil {
			return fmt.Errorf("lock form: %w", err)
		}
		status, _, _, _, err := lockOrder(ctx, tx, facilityID, poID)
		if err != nil {
			return err
		}
		if status != domain.PODraft {
			return domain.ErrPOAlreadySent
		}
		if signed != nil {
			return domain.ErrFormSigned
		}
		if _, err := tx.Exec(ctx, `UPDATE order_forms SET signed_at = now(), signed_by = $3::uuid, sipa = $4 WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, formID, userID, sipa); err != nil {
			return fmt.Errorf("sign form: %w", err)
		}
		out, err = getForm(ctx, tx, facilityID, poID, formID)
		return err
	})
	return out, err
}

// FormPrint returns what the print view needs.
func (s *Postgres) FormPrint(ctx context.Context, facilityID, formID string) (domain.FormPrint, error) {
	var out domain.FormPrint
	var poID string
	err := s.pool.QueryRow(ctx, `SELECT f.po_id::text, o.number, sp.name, fa.name FROM order_forms f JOIN purchase_orders o ON o.id = f.po_id JOIN suppliers sp ON sp.id = o.supplier_id
		JOIN facilities fa ON fa.id = f.facility_id WHERE f.facility_id = $1::uuid AND f.id = $2::uuid`, facilityID, formID).Scan(&poID, &out.PONumber, &out.Supplier, &out.Facility)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, domain.ErrFormNotFound
	}
	if err != nil {
		return out, fmt.Errorf("form print: %w", err)
	}
	if out.Form, err = getForm(ctx, s.pool, facilityID, poID, formID); err != nil {
		return out, err
	}
	if out.Form.SignedBy != nil {
		out.Pharmacist = out.Form.SignedBy.Name
	}
	o, err := getOrder(ctx, s.pool, facilityID, poID)
	if err != nil {
		return out, err
	}
	in := map[string]bool{}
	for _, id := range out.Form.ProductIDs {
		in[id] = true
	}
	for _, l := range o.Lines {
		if in[l.ProductID] {
			out.Lines = append(out.Lines, l)
		}
	}
	return out, nil
}

// Sipa reads the SIPA licence number from the practitioner credentials (owned by the settings module).
func (s *Postgres) Sipa(ctx context.Context, userID string) (string, error) {
	var n string
	err := s.pool.QueryRow(ctx, `SELECT sipa_number FROM practitioner_credentials WHERE user_id = $1::uuid`, userID).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("sipa: %w", err)
	}
	return n, nil
}
