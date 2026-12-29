package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

// Reorder reads the active, non-controlled products under their minimum with what is already on order.
func (s *Postgres) Reorder(ctx context.Context, facilityID, today string) ([]domain.ReorderCandidate, error) {
	rows, err := s.pool.Query(ctx, `SELECT p.id::text, p.name, p.strength, COALESCE(p.supplier_id::text, ''), COALESCE(s.name, ''), p.price, p.min_stock,
			COALESCE(b.sellable, 0)::int, COALESCE(oo.on_order, 0)::int, COALESCE(oo.on_order_draft, 0)::int, b.latest_cost
		FROM products p
		LEFT JOIN suppliers s ON s.id = p.supplier_id
		LEFT JOIN LATERAL (
			SELECT sum(qty) FILTER (WHERE expiry >= $2::date AND quarantined_at IS NULL) AS sellable,
			       (array_agg(unit_cost ORDER BY received_at DESC, created_at DESC) FILTER (WHERE unit_cost IS NOT NULL))[1] AS latest_cost
			FROM batches WHERE facility_id = p.facility_id AND product_id = p.id) b ON true
		LEFT JOIN LATERAL (
			SELECT sum(l.qty - l.received) AS on_order, sum(l.qty - l.received) FILTER (WHERE o.status = 'draft') AS on_order_draft FROM purchase_order_lines l JOIN purchase_orders o ON o.id = l.po_id
			WHERE o.facility_id = p.facility_id AND l.product_id = p.id AND o.status IN ('draft', 'sent', 'partly')) oo ON true
		WHERE p.facility_id = $1::uuid AND p.active AND NOT p.controlled AND COALESCE(b.sellable, 0) < p.min_stock
		ORDER BY lower(COALESCE(s.name, '')), lower(p.name), p.id`, facilityID, today)
	if err != nil {
		return nil, fmt.Errorf("reorder candidates: %w", err)
	}
	defer rows.Close()
	var out []domain.ReorderCandidate
	for rows.Next() {
		var c domain.ReorderCandidate
		if err := rows.Scan(&c.ProductID, &c.Name, &c.Strength, &c.SupplierID, &c.SupplierName, &c.Price, &c.MinStock, &c.Sellable, &c.OnOrder, &c.OnOrderDraft, &c.LatestCost); err != nil {
			return nil, fmt.Errorf("scan candidate: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const orderSelect = `SELECT o.id::text, o.number, o.supplier_id::text, s.name, COALESCE(s.whatsapp, ''), o.status, o.kind, o.discount, o.discount_pct::float8, o.discount_above,
	o.created_at, o.sent_at, COALESCE(o.rep_name, ''), COALESCE(o.rep_phone, ''), COALESCE(o.rep_delivery, ''), COALESCE(o.rep_note, ''), o.rep_taken_at, o.reply, COALESCE(o.reply_kind, '')
	FROM purchase_orders o JOIN suppliers s ON s.id = o.supplier_id`

// replyDoc is how a reply is stored.
type replyDoc struct {
	Lines []struct {
		ProductID string `json:"product_id"`
		CanSupply int    `json:"can_supply"`
		Price     *int64 `json:"price"`
		Note      string `json:"note"`
	} `json:"lines"`
	DeliveryDate string    `json:"delivery_date"`
	DeliveryTime string    `json:"delivery_time"`
	Courier      string    `json:"courier"`
	Text         string    `json:"text"`
	At           time.Time `json:"at"`
	ByUserID     string    `json:"by_user_id,omitempty"`
}

func scanOrder(r pgx.Row) (domain.PurchaseOrder, error) {
	var o domain.PurchaseOrder
	var repName, repPhone, repDelivery, repNote string
	var repAt *time.Time
	var raw []byte
	err := r.Scan(&o.ID, &o.Number, &o.SupplierID, &o.SupplierName, &o.SupplierWA, &o.Status, &o.Kind, &o.Discount, &o.DiscountPct, &o.DiscountAbove, &o.CreatedAt, &o.SentAt,
		&repName, &repPhone, &repDelivery, &repNote, &repAt, &raw, &o.ReplyKind)
	if err != nil {
		return o, err
	}
	if o.Kind == domain.KindRep {
		o.Rep = &domain.Rep{Name: repName, Phone: repPhone, Delivery: repDelivery, Note: repNote}
		if repAt != nil {
			o.Rep.TakenAt = *repAt
		}
	}
	if raw != nil {
		var d replyDoc
		if err := json.Unmarshal(raw, &d); err != nil {
			return o, fmt.Errorf("decode reply: %w", err)
		}
		r := &domain.Reply{DeliveryDate: d.DeliveryDate, DeliveryTime: d.DeliveryTime, Courier: d.Courier, Text: d.Text, At: d.At, ByUserID: d.ByUserID}
		for _, l := range d.Lines {
			r.Lines = append(r.Lines, domain.ReplyLine{ProductID: l.ProductID, CanSupply: l.CanSupply, Price: l.Price, Note: l.Note})
		}
		o.Reply = r
	}
	return o, nil
}

// fillLines loads the lines of all the orders in one query.
func fillLines(ctx context.Context, q querier, facilityID string, orders []domain.PurchaseOrder) error {
	if len(orders) == 0 {
		return nil
	}
	ids := make([]string, len(orders))
	at := map[string]int{}
	for i, o := range orders {
		ids[i], at[o.ID] = o.ID, i
	}
	rows, err := q.Query(ctx, `SELECT l.po_id::text, l.product_id::text, p.name, p.strength, p.unit, l.qty, l.unit_cost, l.received, COALESCE(l.note, '')
		FROM purchase_order_lines l JOIN products p ON p.id = l.product_id
		WHERE l.facility_id = $1::uuid AND l.po_id = ANY($2::uuid[]) ORDER BY l.po_id, l.position`, facilityID, ids)
	if err != nil {
		return fmt.Errorf("order lines: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var po string
		var l domain.POLine
		if err := rows.Scan(&po, &l.ProductID, &l.Name, &l.Strength, &l.Unit, &l.Qty, &l.UnitCost, &l.Received, &l.Note); err != nil {
			return fmt.Errorf("scan line: %w", err)
		}
		orders[at[po]].Lines = append(orders[at[po]].Lines, l)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := fillHistory(ctx, q, facilityID, orders); err != nil {
		return err
	}
	return fillForms(ctx, q, facilityID, orders)
}

func getOrder(ctx context.Context, q querier, facilityID, id string) (domain.PurchaseOrder, error) {
	o, err := scanOrder(q.QueryRow(ctx, orderSelect+` WHERE o.facility_id = $1::uuid AND o.id = $2::uuid`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return o, domain.ErrPONotFound
	}
	if err != nil {
		return o, fmt.Errorf("get order: %w", err)
	}
	list := []domain.PurchaseOrder{o}
	if err := fillLines(ctx, q, facilityID, list); err != nil {
		return o, err
	}
	return list[0], nil
}

// GetOrder returns one order of the facility with its lines.
func (s *Postgres) GetOrder(ctx context.Context, facilityID, id string) (domain.PurchaseOrder, error) {
	return getOrder(ctx, s.pool, facilityID, id)
}

// ListOrders returns up to Limit+1 orders, newest first.
func (s *Postgres) ListOrders(ctx context.Context, facilityID string, q domain.POQuery) ([]domain.PurchaseOrder, error) {
	args := []any{facilityID}
	where := []string{"o.facility_id = $1::uuid"}
	add := func(cond string, vals ...any) {
		for _, v := range vals {
			args = append(args, v)
			cond = strings.Replace(cond, "?", "$"+strconv.Itoa(len(args)), 1)
		}
		where = append(where, cond)
	}
	if len(q.Statuses) > 0 {
		add("o.status = ANY(?::text[])", q.Statuses)
	}
	if q.SupplierID != "" {
		add("o.supplier_id = ?::uuid", q.SupplierID)
	}
	if q.From != nil {
		add("o.created_at >= ?", *q.From)
	}
	if q.To != nil {
		add("o.created_at < ?", *q.To)
	}
	if q.Q != "" {
		add(`o.number ILIKE ? ESCAPE '\'`, like(q.Q))
	}
	if q.Cursor != "" {
		at, id, _ := strings.Cut(q.Cursor, "\x00")
		ts, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return nil, fmt.Errorf("order cursor: %w", err)
		}
		add("(o.created_at, o.id) < (?::timestamptz, ?::uuid)", ts, id)
	}
	rows, err := s.pool.Query(ctx, orderSelect+` WHERE `+strings.Join(where, " AND ")+` ORDER BY o.created_at DESC, o.id DESC LIMIT `+strconv.Itoa(q.Limit+1), args...)
	if err != nil {
		return nil, fmt.Errorf("list orders: %w", err)
	}
	defer rows.Close()
	out := []domain.PurchaseOrder{}
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, fmt.Errorf("scan order: %w", err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, fillLines(ctx, s.pool, facilityID, out)
}

// checkProducts makes sure every product is in the facility's catalogue and, unless the order is a controlled one, not controlled.
func checkProducts(ctx context.Context, tx pgx.Tx, facilityID, kind string, lines []domain.LineInput) error {
	ids := make([]string, len(lines))
	for i, l := range lines {
		ids[i] = l.ProductID
	}
	rows, err := tx.Query(ctx, `SELECT id::text, controlled FROM products WHERE facility_id = $1::uuid AND id = ANY($2::uuid[])`, facilityID, ids)
	if err != nil {
		return fmt.Errorf("check products: %w", err)
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var id string
		var controlled bool
		if err := rows.Scan(&id, &controlled); err != nil {
			return fmt.Errorf("scan product: %w", err)
		}
		if controlled && kind != domain.KindControlled {
			return domain.ErrControlledNotAllowed
		}
		if !controlled && kind == domain.KindControlled {
			return domain.ErrNotControlledProduct
		}
		found[id] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if !found[id] {
			if kind == domain.KindRep {
				return domain.ErrLineProductUnknown
			}
			return domain.ErrProductNotFound
		}
	}
	return nil
}

func insertLines(ctx context.Context, tx pgx.Tx, facilityID, poID string, lines []domain.LineInput) error {
	for i, l := range lines {
		if _, err := tx.Exec(ctx, `INSERT INTO purchase_order_lines (po_id, facility_id, position, product_id, qty, unit_cost) VALUES ($1::uuid, $2::uuid, $3, $4::uuid, $5, $6)`,
			poID, facilityID, i, l.ProductID, l.Qty, l.UnitCost); err != nil {
			return fmt.Errorf("insert line: %w", err)
		}
	}
	return nil
}

func subtotal(lines []domain.LineInput) int64 {
	var n int64
	for _, l := range lines {
		n += int64(l.Qty) * l.UnitCost
	}
	return n
}

// CreateOrder inserts an order and its lines, numbering it from the per-facility counter (first number 1001).
func (s *Postgres) CreateOrder(ctx context.Context, facilityID, userID string, in domain.NewOrder) (domain.PurchaseOrder, error) {
	var out domain.PurchaseOrder
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var pct float64
		var above int64
		err := tx.QueryRow(ctx, `SELECT discount_pct::float8, discount_above FROM suppliers WHERE facility_id = $1::uuid AND id = $2::uuid AND archived_at IS NULL`, facilityID, in.SupplierID).Scan(&pct, &above)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrSupplierNotFound
		}
		if err != nil {
			return fmt.Errorf("find supplier: %w", err)
		}
		if err := checkProducts(ctx, tx, facilityID, in.Kind, in.Lines); err != nil {
			return err
		}
		var seq int64
		if err := tx.QueryRow(ctx, `INSERT INTO po_counters (facility_id, last_seq) VALUES ($1::uuid, 1001)
			ON CONFLICT (facility_id) DO UPDATE SET last_seq = po_counters.last_seq + 1 RETURNING last_seq`, facilityID).Scan(&seq); err != nil {
			return fmt.Errorf("next order number: %w", err)
		}
		var discount int64
		if in.Kind == domain.KindRep {
			discount = domain.DiscountFor(subtotal(in.Lines), pct, above)
		}
		var repName, repPhone, repDelivery, repNote any
		var repAt any
		if in.Rep != nil {
			repName, repPhone, repDelivery, repNote, repAt = in.Rep.Name, nullIfEmpty(in.Rep.Phone), nullIfEmpty(in.Rep.Delivery), nullIfEmpty(in.Rep.Note), time.Now().UTC()
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO purchase_orders (facility_id, number, supplier_id, status, kind, discount, discount_pct, discount_above, created_by, rep_name, rep_phone, rep_taken_at, rep_delivery, rep_note)
			VALUES ($1::uuid, $2, $3::uuid, $4, $5, $6, $7, $8, $9::uuid, $10, $11, $12, $13, $14) RETURNING id::text`,
			facilityID, "PO-"+strconv.FormatInt(seq, 10), in.SupplierID, in.Status, in.Kind, discount, pct, above, userID, repName, repPhone, repAt, repDelivery, repNote).Scan(&id); err != nil {
			return fmt.Errorf("insert order: %w", err)
		}
		if err := insertLines(ctx, tx, facilityID, id, in.Lines); err != nil {
			return err
		}
		if in.Kind == domain.KindControlled {
			if err := insertForms(ctx, tx, facilityID, id, in.FormYear, in.Lines); err != nil {
				return err
			}
		}
		out, err = getOrder(ctx, tx, facilityID, id)
		return err
	})
	return out, err
}

// lockOrder locks the order row and returns what the state machine needs.
func lockOrder(ctx context.Context, tx pgx.Tx, facilityID, id string) (status, kind string, pct float64, above int64, err error) {
	err = tx.QueryRow(ctx, `SELECT status, kind, discount_pct::float8, discount_above FROM purchase_orders WHERE facility_id = $1::uuid AND id = $2::uuid FOR UPDATE`, facilityID, id).Scan(&status, &kind, &pct, &above)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", 0, 0, domain.ErrPONotFound
	}
	if err != nil {
		return "", "", 0, 0, fmt.Errorf("lock order: %w", err)
	}
	return status, kind, pct, above, nil
}

// ReplaceLines swaps the lines of a draft order or of an awaiting rep order.
func (s *Postgres) ReplaceLines(ctx context.Context, facilityID, id string, lines []domain.LineInput) (domain.PurchaseOrder, error) {
	var out domain.PurchaseOrder
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		status, kind, pct, above, err := lockOrder(ctx, tx, facilityID, id)
		if err != nil {
			return err
		}
		if kind == domain.KindControlled {
			return domain.ErrControlledOrderLocked // the signed forms belong to these lines
		}
		if (kind == domain.KindRep || status != domain.PODraft) && (kind != domain.KindRep || status != domain.POAwaiting) {
			return &domain.InvalidTransitionError{From: status, To: domain.ActEdit}
		}
		if err := checkProducts(ctx, tx, facilityID, kind, lines); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM purchase_order_lines WHERE facility_id = $1::uuid AND po_id = $2::uuid`, facilityID, id); err != nil {
			return fmt.Errorf("clear lines: %w", err)
		}
		if err := insertLines(ctx, tx, facilityID, id, lines); err != nil {
			return err
		}
		if kind == domain.KindRep {
			if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET discount = $3 WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, id, domain.DiscountFor(subtotal(lines), pct, above)); err != nil {
				return fmt.Errorf("update discount: %w", err)
			}
		}
		out, err = getOrder(ctx, tx, facilityID, id)
		return err
	})
	return out, err
}

// Move applies an action of the state machine under the row lock.
func (s *Postgres) Move(ctx context.Context, facilityID, id, action string, ch domain.Change) (domain.PurchaseOrder, error) {
	tr := domain.Transitions[action]
	var out domain.PurchaseOrder
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		status, _, _, _, err := lockOrder(ctx, tx, facilityID, id)
		if err != nil {
			return err
		}
		if !tr.Allows(status) {
			to := tr.To
			if to == "" {
				to = action
			}
			return &domain.InvalidTransitionError{From: status, To: to}
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET status = CASE WHEN $3 = '' THEN status ELSE $3 END, sent_at = CASE WHEN $4 THEN now() ELSE sent_at END,
			closed_at = CASE WHEN $5 THEN now() ELSE closed_at END WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, id, tr.To, ch.SetSentAt, ch.SetClosed); err != nil {
			return fmt.Errorf("move order: %w", err)
		}
		if ch.Note != "" && (ch.NoteAll || ch.NoteOpen) {
			if _, err := tx.Exec(ctx, `UPDATE purchase_order_lines SET note = $3 WHERE facility_id = $1::uuid AND po_id = $2::uuid AND note IS NULL AND ($4 OR received < qty)`,
				facilityID, id, ch.Note, ch.NoteAll); err != nil {
				return fmt.Errorf("note lines: %w", err)
			}
		}
		out, err = getOrder(ctx, tx, facilityID, id)
		return err
	})
	return out, err
}

// DeleteDraft removes a draft order (its lines cascade).
func (s *Postgres) DeleteDraft(ctx context.Context, facilityID, id string) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		status, _, _, _, err := lockOrder(ctx, tx, facilityID, id)
		if err != nil {
			return err
		}
		if !domain.Transitions[domain.ActDelete].Allows(status) {
			return &domain.InvalidTransitionError{From: status, To: domain.ActDelete}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM purchase_orders WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, id); err != nil {
			return fmt.Errorf("delete order: %w", err)
		}
		return nil
	})
}

// SaveReply stores the supplier's reply on a sent order and replaces the ordered unit cost of the lines it prices.
func (s *Postgres) SaveReply(ctx context.Context, facilityID, id string, r domain.Reply, kind string) (domain.PurchaseOrder, error) {
	doc := replyDoc{DeliveryDate: r.DeliveryDate, DeliveryTime: r.DeliveryTime, Courier: r.Courier, Text: r.Text, At: r.At, ByUserID: r.ByUserID}
	for _, l := range r.Lines {
		doc.Lines = append(doc.Lines, struct {
			ProductID string `json:"product_id"`
			CanSupply int    `json:"can_supply"`
			Price     *int64 `json:"price"`
			Note      string `json:"note"`
		}{l.ProductID, l.CanSupply, l.Price, l.Note})
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return domain.PurchaseOrder{}, fmt.Errorf("encode reply: %w", err)
	}
	var out domain.PurchaseOrder
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		status, _, _, _, err := lockOrder(ctx, tx, facilityID, id)
		if err != nil {
			return err
		}
		if !domain.Transitions[domain.ActReply].Allows(status) {
			return &domain.InvalidTransitionError{From: status, To: domain.ActReply}
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET reply = $3::jsonb, reply_kind = $4, replied_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, id, string(raw), kind); err != nil {
			return fmt.Errorf("save reply: %w", err)
		}
		for _, l := range r.Lines {
			if l.Price == nil {
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE purchase_order_lines SET unit_cost = $4 WHERE facility_id = $1::uuid AND po_id = $2::uuid AND product_id = $3::uuid`, facilityID, id, l.ProductID, *l.Price); err != nil {
				return fmt.Errorf("apply reply price: %w", err)
			}
		}
		out, err = getOrder(ctx, tx, facilityID, id)
		return err
	})
	return out, err
}

const zeroUUID = "00000000-0000-0000-0000-000000000000"

// LastPrices returns the last known unit cost per product.
func (s *Postgres) LastPrices(ctx context.Context, facilityID, excludeOrderID string, productIDs []string) (map[string]int64, error) {
	if excludeOrderID == "" {
		excludeOrderID = zeroUUID
	}
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT ON (product_id) product_id::text, unit_cost FROM (
			SELECT b.product_id, b.unit_cost, b.received_at::timestamptz AS ts, 1 AS pri FROM batches b
			WHERE b.facility_id = $1::uuid AND b.product_id = ANY($2::uuid[]) AND b.unit_cost IS NOT NULL
			UNION ALL
			SELECT l.product_id, l.unit_cost, o.created_at, 2 FROM purchase_order_lines l JOIN purchase_orders o ON o.id = l.po_id
			WHERE l.facility_id = $1::uuid AND l.product_id = ANY($2::uuid[]) AND o.id <> $3::uuid AND o.status <> 'awaiting') x
		ORDER BY product_id, pri, ts DESC`, facilityID, productIDs, excludeOrderID)
	if err != nil {
		return nil, fmt.Errorf("last prices: %w", err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var c int64
		if err := rows.Scan(&id, &c); err != nil {
			return nil, fmt.Errorf("scan price: %w", err)
		}
		out[id] = c
	}
	return out, rows.Err()
}

// ProductGroups returns the group of each product.
func (s *Postgres) ProductGroups(ctx context.Context, facilityID string, productIDs []string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT id::text, grp FROM products WHERE facility_id = $1::uuid AND id = ANY($2::uuid[])`, facilityID, productIDs)
	if err != nil {
		return nil, fmt.Errorf("product groups: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, g string
		if err := rows.Scan(&id, &g); err != nil {
			return nil, fmt.Errorf("scan group: %w", err)
		}
		out[id] = g
	}
	return out, rows.Err()
}

// SupplierOwed is what the facility owes the supplier on unpaid invoices .
func (s *Postgres) SupplierOwed(ctx context.Context, facilityID, supplierID string) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::bigint FROM supplier_invoices WHERE facility_id = $1::uuid AND supplier_id = $2::uuid AND status = 'unpaid'`, facilityID, supplierID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("supplier owed: %w", err)
	}
	return n, nil
}

// OpenOrdersTotal is the total of the supplier's sent and partly received orders.
func (s *Postgres) OpenOrdersTotal(ctx context.Context, facilityID, supplierID, excludeOrderID string) (int64, error) {
	if excludeOrderID == "" {
		excludeOrderID = zeroUUID
	}
	var n int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(t.sub - t.discount), 0)::bigint FROM (
			SELECT o.id, o.discount, COALESCE(sum(l.qty::bigint * l.unit_cost), 0) AS sub FROM purchase_orders o LEFT JOIN purchase_order_lines l ON l.po_id = o.id
			WHERE o.facility_id = $1::uuid AND o.supplier_id = $2::uuid AND o.status IN ('sent', 'partly') AND o.id <> $3::uuid GROUP BY o.id) t`,
		facilityID, supplierID, excludeOrderID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("open orders total: %w", err)
	}
	return n, nil
}

// PinHash returns the user's PIN hash and lock.
func (s *Postgres) PinHash(ctx context.Context, facilityID, userID string) (string, *time.Time, bool, error) {
	var h string
	var until *time.Time
	err := s.pool.QueryRow(ctx, `SELECT pin_hash, locked_until FROM pharmacist_pins WHERE facility_id = $1::uuid AND user_id = $2::uuid`, facilityID, userID).Scan(&h, &until)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, fmt.Errorf("get pin: %w", err)
	}
	return h, until, true, nil
}

// SetPin stores a new PIN hash and clears the lockout.
func (s *Postgres) SetPin(ctx context.Context, facilityID, userID, hash string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO pharmacist_pins (facility_id, user_id, pin_hash) VALUES ($1::uuid, $2::uuid, $3)
		ON CONFLICT (facility_id, user_id) DO UPDATE SET pin_hash = EXCLUDED.pin_hash, failed_tries = 0, locked_until = NULL, updated_at = now()`, facilityID, userID, hash)
	if err != nil {
		return fmt.Errorf("set pin: %w", err)
	}
	return nil
}

// PinFailed counts a wrong PIN atomically; at the limit it locks the PIN until `until` and starts the count again.
func (s *Postgres) PinFailed(ctx context.Context, facilityID, userID string, until time.Time) (int, error) {
	var tries int
	err := s.pool.QueryRow(ctx, `UPDATE pharmacist_pins SET failed_tries = CASE WHEN failed_tries + 1 >= $3 THEN 0 ELSE failed_tries + 1 END,
			locked_until = CASE WHEN failed_tries + 1 >= $3 THEN $4::timestamptz ELSE locked_until END, updated_at = now()
		WHERE facility_id = $1::uuid AND user_id = $2::uuid RETURNING failed_tries`, facilityID, userID, domain.PinMaxTries, until).Scan(&tries)
	if err != nil {
		return 0, fmt.Errorf("record pin failure: %w", err)
	}
	if tries == 0 {
		return 0, nil
	}
	return domain.PinMaxTries - tries, nil
}

// PinOK clears the failure count after a correct PIN.
func (s *Postgres) PinOK(ctx context.Context, facilityID, userID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE pharmacist_pins SET failed_tries = 0, locked_until = NULL WHERE facility_id = $1::uuid AND user_id = $2::uuid AND (failed_tries <> 0 OR locked_until IS NOT NULL)`, facilityID, userID)
	if err != nil {
		return fmt.Errorf("reset pin failures: %w", err)
	}
	return nil
}

// fillHistory loads the deliveries and the delivery problems of the orders, oldest first.
func fillHistory(ctx context.Context, q querier, facilityID string, orders []domain.PurchaseOrder) error {
	if len(orders) == 0 {
		return nil
	}
	ids := make([]string, len(orders))
	at := map[string]int{}
	for i, o := range orders {
		ids[i], at[o.ID] = o.ID, i
	}
	rows, err := q.Query(ctx, `SELECT r.po_id::text, r.id::text, r.at, COALESCE(r.delivery_note, ''), COALESCE(r.by_user_id::text, ''), COALESCE(bu.full_name, ''), COALESCE(r.witness_user_id::text, ''), COALESCE(wu.full_name, '')
		FROM po_receipts r LEFT JOIN users bu ON bu.id = r.by_user_id LEFT JOIN users wu ON wu.id = r.witness_user_id
		WHERE r.facility_id = $1::uuid AND r.po_id = ANY($2::uuid[]) ORDER BY r.po_id, r.at, r.id`, facilityID, ids)
	if err != nil {
		return fmt.Errorf("order receipts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var po string
		var r domain.POReceipt
		if err := rows.Scan(&po, &r.ID, &r.At, &r.DeliveryNote, &r.ByUserID, &r.ByName, &r.WitnessID, &r.WitnessName); err != nil {
			return fmt.Errorf("scan receipt: %w", err)
		}
		orders[at[po]].Receipts = append(orders[at[po]].Receipts, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	prows, err := q.Query(ctx, `SELECT p.po_id::text, p.id::text, p.at, p.type, p.product_id::text, COALESCE(p.batch_id::text, ''), p.qty, COALESCE(p.choice, ''), COALESCE(p.note, ''),
		COALESCE(p.credit_id::text, ''), COALESCE(p.by_user_id::text, ''), COALESCE(u.full_name, '')
		FROM delivery_problems p LEFT JOIN users u ON u.id = p.by_user_id
		WHERE p.facility_id = $1::uuid AND p.po_id = ANY($2::uuid[]) ORDER BY p.po_id, p.at, p.id`, facilityID, ids)
	if err != nil {
		return fmt.Errorf("order problems: %w", err)
	}
	defer prows.Close()
	for prows.Next() {
		var po string
		var p domain.POProblem
		if err := prows.Scan(&po, &p.ID, &p.At, &p.Type, &p.ProductID, &p.BatchID, &p.Qty, &p.Choice, &p.Note, &p.CreditID, &p.ByUserID, &p.ByName); err != nil {
			return fmt.Errorf("scan problem: %w", err)
		}
		orders[at[po]].Problems = append(orders[at[po]].Problems, p)
	}
	if err := prows.Err(); err != nil {
		return err
	}
	return fillReplyNames(ctx, q, orders)
}

// fillReplyNames resolves the display name of whoever recorded each order's reply.
func fillReplyNames(ctx context.Context, q querier, orders []domain.PurchaseOrder) error {
	var ids []string
	for _, o := range orders {
		if o.Reply != nil && o.Reply.ByUserID != "" {
			ids = append(ids, o.Reply.ByUserID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT id::text, full_name FROM users WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return fmt.Errorf("reply names: %w", err)
	}
	defer rows.Close()
	names := map[string]string{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return fmt.Errorf("scan reply name: %w", err)
		}
		names[id] = name
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range orders {
		if r := orders[i].Reply; r != nil {
			r.ByName = names[r.ByUserID]
		}
	}
	return nil
}
