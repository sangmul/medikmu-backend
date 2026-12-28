package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/db"
)

// querier is what pgxpool.Pool and pgx.Tx share.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// MemberRole is the user's role in the facility, "" when not a member.
func (s *Postgres) MemberRole(ctx context.Context, facilityID, userID string) (string, error) {
	var role string
	err := s.pool.QueryRow(ctx, `SELECT role FROM memberships WHERE facility_id = $1::uuid AND user_id = $2::uuid
		ORDER BY (role = 'admin') LIMIT 1`, facilityID, userID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("member role: %w", err)
	}
	return role, nil
}

// Witnesses lists the pharmacists, nurses and doctors of the facility except one user, by name.
func (s *Postgres) Witnesses(ctx context.Context, facilityID, exceptUserID string) ([]domain.Witness, error) {
	rows, err := s.pool.Query(ctx, `SELECT u.id::text, u.full_name, m.role FROM memberships m JOIN users u ON u.id = m.user_id
		WHERE m.facility_id = $1::uuid AND m.user_id <> $2::uuid AND m.role IN ('pharmacist', 'nurse', 'doctor')
		ORDER BY lower(u.full_name), u.id`, facilityID, exceptUserID)
	if err != nil {
		return nil, fmt.Errorf("list witnesses: %w", err)
	}
	defer rows.Close()
	out := []domain.Witness{}
	seen := map[string]bool{}
	for rows.Next() {
		var w domain.Witness
		if err := rows.Scan(&w.ID, &w.Name, &w.Role); err != nil {
			return nil, fmt.Errorf("scan witness: %w", err)
		}
		if !seen[w.ID] {
			seen[w.ID] = true
			out = append(out, w)
		}
	}
	return out, rows.Err()
}

func batchWhere(q domain.BatchQuery) (string, []any) {
	args := []any{q.Today}
	where := []string{}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args)+1)))
	}
	if q.ProductID != "" {
		add("b.product_id = ?::uuid", q.ProductID)
	}
	if q.Q != "" {
		add(`b.batch_no ILIKE ? ESCAPE '\'`, like(q.Q))
	}
	switch q.State {
	case domain.StateExpired:
		where = append(where, "b.qty > 0 AND b.expiry < $2::date")
	case domain.StateExpiringSoon:
		add("b.qty > 0 AND b.quarantined_at IS NULL AND b.expiry >= $2::date AND b.expiry <= $2::date + ?::int", q.WithinDays)
	case domain.StateQuarantined:
		where = append(where, "b.qty > 0 AND b.quarantined_at IS NOT NULL")
	case domain.StateEmpty:
		where = append(where, "b.qty = 0")
	default:
		where = append(where, "b.qty > 0")
	}
	if q.Cursor != "" {
		exp, id, _ := strings.Cut(q.Cursor, "\x00")
		args = append(args, exp, id)
		n := len(args) + 1
		where = append(where, fmt.Sprintf("(b.expiry, b.id) > ($%d::date, $%d::uuid)", n-1, n))
	}
	return strings.Join(where, " AND "), args
}

// ListBatches returns up to Limit+1 batches ordered by expiry, id.
func (s *Postgres) ListBatches(ctx context.Context, facilityID string, q domain.BatchQuery) ([]domain.Batch, error) {
	cond, args := batchWhere(q)
	args = append([]any{facilityID}, args...)
	// batchSelect expects $1 facility? It uses $2 for today; the facility filter is added here as $1.
	rows, err := s.pool.Query(ctx, batchSelect+` WHERE b.facility_id = $1::uuid AND `+cond+` ORDER BY b.expiry, b.id LIMIT `+strconv.Itoa(q.Limit+1), args...)
	if err != nil {
		return nil, fmt.Errorf("list batches: %w", err)
	}
	defer rows.Close()
	out := []domain.Batch{}
	for rows.Next() {
		b, err := scanBatch(rows)
		if err != nil {
			return nil, fmt.Errorf("scan batch: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func getBatch(ctx context.Context, q querier, facilityID, id, today string) (domain.Batch, error) {
	b, err := scanBatch(q.QueryRow(ctx, batchSelect+` WHERE b.facility_id = $1::uuid AND b.id = $3::uuid`, facilityID, today, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Batch{}, domain.ErrBatchNotFound
	}
	if err != nil {
		return domain.Batch{}, fmt.Errorf("get batch: %w", err)
	}
	return b, nil
}

// GetBatch returns a batch and whether its product is controlled.
func (s *Postgres) GetBatch(ctx context.Context, facilityID, id, today string) (domain.Batch, bool, error) {
	b, err := getBatch(ctx, s.pool, facilityID, id, today)
	if err != nil {
		return domain.Batch{}, false, err
	}
	var controlled bool
	if err := s.pool.QueryRow(ctx, `SELECT controlled FROM products WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, b.ProductID).Scan(&controlled); err != nil {
		return domain.Batch{}, false, fmt.Errorf("get batch product: %w", err)
	}
	return b, controlled, nil
}

const movementSelect = `SELECT m.id::text, m.product_id::text, p.name, m.batch_id::text, m.batch_no, m.type, m.qty, COALESCE(m.reason, ''), COALESCE(m.ref, ''), m.unit_cost,
	COALESCE(m.witness_user_id::text, ''), COALESCE(w.full_name, ''), COALESCE(m.by_user_id::text, ''), COALESCE(u.full_name, ''), m.at
	FROM stock_movements m JOIN products p ON p.id = m.product_id LEFT JOIN users w ON w.id = m.witness_user_id LEFT JOIN users u ON u.id = m.by_user_id`

func scanMovement(r pgx.Row) (domain.Movement, error) {
	var m domain.Movement
	var wid, wname, uid, uname string
	err := r.Scan(&m.ID, &m.ProductID, &m.ProductName, &m.BatchID, &m.BatchNo, &m.Type, &m.Qty, &m.Reason, &m.Ref, &m.UnitCost, &wid, &wname, &uid, &uname, &m.At)
	if wid != "" {
		m.Witness = &domain.Person{ID: wid, Name: wname}
	}
	m.By = domain.Person{ID: uid, Name: uname}
	return m, err
}

// newMovement is what insertMovement writes.
type newMovement struct {
	productID, batchID, batchNo, typ, reason, ref, witnessID string
	qty                                                      int
	cost                                                     *int64
}

func insertMovement(ctx context.Context, q querier, facilityID, userID string, m newMovement) (domain.Movement, error) {
	var id string
	err := q.QueryRow(ctx, `INSERT INTO stock_movements (facility_id, product_id, batch_id, batch_no, type, qty, reason, ref, unit_cost, witness_user_id, by_user_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7, $8, $9, $10::uuid, $11::uuid) RETURNING id::text`,
		facilityID, m.productID, m.batchID, m.batchNo, m.typ, m.qty, nullIfEmpty(m.reason), nullIfEmpty(m.ref), m.cost, nullUUID(m.witnessID), nullUUID(userID)).Scan(&id)
	if err != nil {
		return domain.Movement{}, fmt.Errorf("insert movement: %w", err)
	}
	mv, err := scanMovement(q.QueryRow(ctx, movementSelect+` WHERE m.facility_id = $1::uuid AND m.id = $2::uuid`, facilityID, id))
	if err != nil {
		return domain.Movement{}, fmt.Errorf("read movement: %w", err)
	}
	return mv, nil
}

// lockedBatch is a batch row held FOR UPDATE.
type lockedBatch struct {
	id, productID, batchNo, expiry, reason string
	qty                                    int
	cost                                   *int64
	held                                   bool
}

func lockBatch(ctx context.Context, tx pgx.Tx, facilityID, id string) (lockedBatch, error) {
	var b lockedBatch
	err := tx.QueryRow(ctx, `SELECT id::text, product_id::text, batch_no, expiry::text, qty, unit_cost, quarantined_at IS NOT NULL, COALESCE(quarantine_reason, '')
		FROM batches WHERE facility_id = $1::uuid AND id = $2::uuid FOR UPDATE`, facilityID, id).Scan(&b.id, &b.productID, &b.batchNo, &b.expiry, &b.qty, &b.cost, &b.held, &b.reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return lockedBatch{}, domain.ErrBatchNotFound
	}
	if err != nil {
		return lockedBatch{}, fmt.Errorf("lock batch: %w", err)
	}
	return b, nil
}

func (s *Postgres) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	if outer, ok := db.TxFrom(ctx); ok {
		return fn(outer) // called from inside another module's transaction (a hand-over): its owner commits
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

// rxOpts is what a delivery against an order adds to a plain receipt.
type rxOpts struct {
	poID      string // the order the batch came from
	hold      string // a delivery problem: the batch is (or must already be) in quarantine
	fromOrder bool   // quarantine state must match instead of refusing a held batch
	ref       string // the delivery note
}

// receiveTx adds stock to a batch (creating it when new) and writes the `receive` movement, inside a transaction.
func receiveTx(ctx context.Context, tx pgx.Tx, facilityID, userID, today string, in domain.ReceiveInput, o rxOpts) (string, domain.Movement, error) {
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM products WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, in.ProductID).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
		return "", domain.Movement{}, domain.ErrProductNotFound
	} else if err != nil {
		return "", domain.Movement{}, fmt.Errorf("check product: %w", err)
	}
	var id, expiry string
	var qty int
	var cost *int64
	var held bool
	err := tx.QueryRow(ctx, `SELECT id::text, qty, unit_cost, expiry::text, quarantined_at IS NOT NULL FROM batches
		WHERE facility_id = $1::uuid AND product_id = $2::uuid AND lower(batch_no) = lower($3) FOR UPDATE`, facilityID, in.ProductID, in.BatchNo).Scan(&id, &qty, &cost, &expiry, &held)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		err = tx.QueryRow(ctx, `INSERT INTO batches (facility_id, product_id, batch_no, expiry, qty, unit_cost, shelf, received_at, po_id, quarantine_reason, quarantined_at, quarantined_by)
			VALUES ($1::uuid, $2::uuid, $3, $4::date, $5, $6, $7, $8::date, $9::uuid, $10, CASE WHEN $10::text IS NULL THEN NULL ELSE now() END, CASE WHEN $10::text IS NULL THEN NULL ELSE $11::uuid END)
			RETURNING id::text`,
			facilityID, in.ProductID, in.BatchNo, in.Expiry, in.Qty, in.UnitCost, nullIfEmpty(in.Shelf), today, nullUUID(o.poID), nullIfEmpty(o.hold), userID).Scan(&id)
		if err != nil {
			return "", domain.Movement{}, fmt.Errorf("insert batch: %w", err)
		}
	case err != nil:
		return "", domain.Movement{}, fmt.Errorf("find batch: %w", err)
	default:
		if expiry != in.Expiry {
			return "", domain.Movement{}, domain.ErrBatchExpiryMismatch
		}
		if o.fromOrder && held != (o.hold != "") {
			return "", domain.Movement{}, domain.ErrBatchStateMismatch
		}
		if held && !o.fromOrder {
			return "", domain.Movement{}, domain.ErrBatchOnHold
		}
		if _, err := tx.Exec(ctx, `UPDATE batches SET qty = $3, unit_cost = $4, shelf = COALESCE($5, shelf), po_id = COALESCE(po_id, $6::uuid), updated_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid`,
			facilityID, id, qty+in.Qty, domain.BlendCost(qty, cost, in.Qty, in.UnitCost), nullIfEmpty(in.Shelf), nullUUID(o.poID)); err != nil {
			return "", domain.Movement{}, fmt.Errorf("update batch: %w", err)
		}
	}
	mv, err := insertMovement(ctx, tx, facilityID, userID, newMovement{productID: in.ProductID, batchID: id, batchNo: in.BatchNo, typ: domain.MoveReceive, qty: in.Qty,
		reason: in.Reason, ref: o.ref, cost: in.UnitCost, witnessID: in.WitnessID})
	return id, mv, err
}

// Receive adds stock to a batch (creating it when new) and writes the `receive` movement.
func (s *Postgres) Receive(ctx context.Context, facilityID, userID, today string, in domain.ReceiveInput) (domain.Batch, domain.Movement, error) {
	var batch domain.Batch
	var mv domain.Movement
	for attempt := 0; ; attempt++ {
		err := s.inTx(ctx, func(tx pgx.Tx) error {
			id, m, err := receiveTx(ctx, tx, facilityID, userID, today, in, rxOpts{})
			if err != nil {
				return err
			}
			mv = m
			batch, err = getBatch(ctx, tx, facilityID, id, today)
			return err
		})
		if code, _ := pgCode(err); code == "23505" && attempt == 0 { // two receipts of a new batch number raced: the second now finds the row
			continue
		}
		return batch, mv, err
	}
}

// Adjust sets a batch to the counted quantity.
func (s *Postgres) Adjust(ctx context.Context, facilityID, userID, batchID, today string, counted int, reason, witnessID string) (domain.Batch, domain.Movement, error) {
	var batch domain.Batch
	var mv domain.Movement
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		b, err := lockBatch(ctx, tx, facilityID, batchID)
		if err != nil {
			return err
		}
		if counted == b.qty {
			return domain.ErrNoChange
		}
		if _, err := tx.Exec(ctx, `UPDATE batches SET qty = $3, updated_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, batchID, counted); err != nil {
			return fmt.Errorf("adjust batch: %w", err)
		}
		if mv, err = insertMovement(ctx, tx, facilityID, userID, newMovement{productID: b.productID, batchID: b.id, batchNo: b.batchNo, typ: domain.MoveAdjust, qty: counted - b.qty,
			reason: reason, cost: b.cost, witnessID: witnessID}); err != nil {
			return err
		}
		batch, err = getBatch(ctx, tx, facilityID, batchID, today)
		return err
	})
	return batch, mv, err
}

// WriteOff removes the whole remaining quantity.
func (s *Postgres) WriteOff(ctx context.Context, facilityID, userID, batchID, today, reason, witnessID string) (domain.Batch, domain.Movement, error) {
	var batch domain.Batch
	var mv domain.Movement
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		b, err := lockBatch(ctx, tx, facilityID, batchID)
		if err != nil {
			return err
		}
		if b.qty == 0 {
			return domain.ErrBatchEmpty
		}
		if _, err := tx.Exec(ctx, `UPDATE batches SET qty = 0, updated_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, batchID); err != nil {
			return fmt.Errorf("write off batch: %w", err)
		}
		if mv, err = insertMovement(ctx, tx, facilityID, userID, newMovement{productID: b.productID, batchID: b.id, batchNo: b.batchNo, typ: domain.MoveWriteOff, qty: -b.qty,
			reason: reason, cost: b.cost, witnessID: witnessID}); err != nil {
			return err
		}
		batch, err = getBatch(ctx, tx, facilityID, batchID, today)
		return err
	})
	return batch, mv, err
}

// holdTx puts a batch in quarantine inside a transaction.
func holdTx(ctx context.Context, tx pgx.Tx, facilityID, userID, batchID, reason string) error {
	b, err := lockBatch(ctx, tx, facilityID, batchID)
	if err != nil {
		return err
	}
	if b.held {
		return domain.ErrBatchAlreadyHeld
	}
	if _, err := tx.Exec(ctx, `UPDATE batches SET quarantine_reason = $3, quarantined_at = now(), quarantined_by = $4::uuid, updated_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid`,
		facilityID, batchID, reason, userID); err != nil {
		return fmt.Errorf("hold batch: %w", err)
	}
	_, err = insertMovement(ctx, tx, facilityID, userID, newMovement{productID: b.productID, batchID: b.id, batchNo: b.batchNo, typ: domain.MoveAdjust, qty: 0,
		reason: "Put on hold: " + reason, cost: b.cost})
	return err
}

// Hold puts a batch in quarantine.
func (s *Postgres) Hold(ctx context.Context, facilityID, userID, batchID, today, reason string) (domain.Batch, error) {
	var batch domain.Batch
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if err := holdTx(ctx, tx, facilityID, userID, batchID, reason); err != nil {
			return err
		}
		var err error
		batch, err = getBatch(ctx, tx, facilityID, batchID, today)
		return err
	})
	return batch, err
}

// Release takes a batch out of quarantine.
func (s *Postgres) Release(ctx context.Context, facilityID, userID, batchID, today string) (domain.Batch, error) {
	var batch domain.Batch
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		b, err := lockBatch(ctx, tx, facilityID, batchID)
		if err != nil {
			return err
		}
		if !b.held {
			return domain.ErrBatchNotHeld
		}
		if _, err := tx.Exec(ctx, `UPDATE batches SET quarantine_reason = NULL, quarantined_at = NULL, quarantined_by = NULL, updated_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid`,
			facilityID, batchID); err != nil {
			return fmt.Errorf("release batch: %w", err)
		}
		if _, err := insertMovement(ctx, tx, facilityID, userID, newMovement{productID: b.productID, batchID: b.id, batchNo: b.batchNo, typ: domain.MoveAdjust, qty: 0,
			reason: "Released from quarantine (" + b.reason + ")", cost: b.cost}); err != nil {
			return err
		}
		batch, err = getBatch(ctx, tx, facilityID, batchID, today)
		return err
	})
	return batch, err
}

// ListMovements returns up to Limit+1 movements, newest first.
func (s *Postgres) ListMovements(ctx context.Context, facilityID string, q domain.MovementQuery) ([]domain.Movement, error) {
	args := []any{facilityID}
	where := []string{"m.facility_id = $1::uuid"}
	add := func(cond string, vals ...any) {
		for _, v := range vals {
			args = append(args, v)
			cond = strings.Replace(cond, "?", "$"+strconv.Itoa(len(args)), 1)
		}
		where = append(where, cond)
	}
	if q.ProductID != "" {
		add("m.product_id = ?::uuid", q.ProductID)
	}
	if q.BatchNo != "" {
		add("lower(m.batch_no) = lower(?)", q.BatchNo)
	}
	if q.Type != "" {
		add("m.type = ?", q.Type)
	}
	if q.Ref != "" {
		add("m.ref = ?", q.Ref)
	}
	if q.From != nil {
		add("m.at >= ?", *q.From)
	}
	if q.To != nil {
		add("m.at < ?", *q.To)
	}
	if q.Q != "" {
		pat := like(q.Q)
		add(`(p.name ILIKE ? ESCAPE '\' OR m.batch_no ILIKE ? ESCAPE '\' OR m.ref ILIKE ? ESCAPE '\')`, pat, pat, pat)
	}
	if q.HideControlled {
		where = append(where, "NOT p.controlled")
	}
	if q.Cursor != "" {
		at, id, _ := strings.Cut(q.Cursor, "\x00")
		ts, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return nil, fmt.Errorf("movement cursor: %w", err)
		}
		add("(m.at, m.id) < (?::timestamptz, ?::uuid)", ts, id)
	}
	rows, err := s.pool.Query(ctx, movementSelect+` WHERE `+strings.Join(where, " AND ")+` ORDER BY m.at DESC, m.id DESC LIMIT `+strconv.Itoa(q.Limit+1), args...)
	if err != nil {
		return nil, fmt.Errorf("list movements: %w", err)
	}
	defer rows.Close()
	out := []domain.Movement{}
	for rows.Next() {
		m, err := scanMovement(rows)
		if err != nil {
			return nil, fmt.Errorf("scan movement: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// StockSummary counts products and batches and values the live stock (not expired, not quarantined).
func (s *Postgres) StockSummary(ctx context.Context, facilityID, today string, warnDays int) (domain.StockSummary, error) {
	var out domain.StockSummary
	err := s.pool.QueryRow(ctx, `WITH live AS (
			SELECT product_id, sum(qty) AS sellable FROM batches WHERE facility_id = $1::uuid AND expiry >= $2::date AND quarantined_at IS NULL GROUP BY product_id)
		SELECT count(*)::int, (count(*) FILTER (WHERE COALESCE(l.sellable, 0) <= 0))::int,
		       (count(*) FILTER (WHERE COALESCE(l.sellable, 0) > 0 AND COALESCE(l.sellable, 0) < p.min_stock))::int
		FROM products p LEFT JOIN live l ON l.product_id = p.id WHERE p.facility_id = $1::uuid AND p.active`, facilityID, today).Scan(&out.Products, &out.Out, &out.Low)
	if err != nil {
		return out, fmt.Errorf("stock summary products: %w", err)
	}
	err = s.pool.QueryRow(ctx, `SELECT
			(count(*) FILTER (WHERE b.qty > 0 AND b.quarantined_at IS NULL AND b.expiry >= $2::date AND b.expiry <= $2::date + $3::int))::int,
			(count(*) FILTER (WHERE b.qty > 0 AND b.expiry < $2::date))::int,
			(count(*) FILTER (WHERE b.qty > 0 AND b.quarantined_at IS NOT NULL))::int,
			COALESCE(sum(b.qty::bigint * b.unit_cost) FILTER (WHERE b.qty > 0 AND b.quarantined_at IS NULL AND b.expiry >= $2::date), 0)::bigint,
			COALESCE(bool_or(b.unit_cost IS NULL) FILTER (WHERE b.qty > 0 AND b.quarantined_at IS NULL AND b.expiry >= $2::date), false),
			COALESCE(sum(b.qty::bigint * p.price) FILTER (WHERE b.qty > 0 AND b.quarantined_at IS NULL AND b.expiry >= $2::date), 0)::bigint
		FROM batches b JOIN products p ON p.id = b.product_id WHERE b.facility_id = $1::uuid`, facilityID, today, warnDays).
		Scan(&out.ExpiringSoonBatches, &out.ExpiredBatches, &out.QuarantinedBatches, &out.ValueAtCost, &out.CostUnknown, &out.ValueAtPrice)
	if err != nil {
		return out, fmt.Errorf("stock summary batches: %w", err)
	}
	return out, nil
}

// --- inventory engine ---

// loadForPlan reads the batches of the products that have stock; lock=true takes row locks in id order (deadlock-free).
func loadForPlan(ctx context.Context, q querier, facilityID string, productIDs []string, lock bool) (map[string][]domain.BatchStock, error) {
	sql := `SELECT id::text, product_id::text, batch_no, expiry::text, received_at::text, qty, quarantined_at IS NOT NULL, unit_cost FROM batches
		WHERE facility_id = $1::uuid AND product_id = ANY($2::uuid[]) AND qty > 0 ORDER BY id`
	if lock {
		sql += " FOR UPDATE"
	}
	rows, err := q.Query(ctx, sql, facilityID, productIDs)
	if err != nil {
		return nil, fmt.Errorf("load batches: %w", err)
	}
	defer rows.Close()
	out := map[string][]domain.BatchStock{}
	for rows.Next() {
		var b domain.BatchStock
		var pid string
		if err := rows.Scan(&b.ID, &pid, &b.BatchNo, &b.Expiry, &b.Received, &b.Qty, &b.Held, &b.UnitCost); err != nil {
			return nil, fmt.Errorf("scan batch: %w", err)
		}
		out[pid] = append(out[pid], b)
	}
	return out, rows.Err()
}

// plan serves the lines in order from the loaded batches; lines for the same product share what is left.
func plan(stock map[string][]domain.BatchStock, lines []domain.Line, today string) ([]domain.Allocation, []domain.Shortage) {
	var allocs []domain.Allocation
	var short []domain.Shortage
	for i, l := range lines {
		picks, missing := domain.PlanFEFO(stock[l.ProductID], l.Qty, today)
		if missing > 0 {
			short = append(short, domain.Shortage{ProductID: l.ProductID, Name: l.Name, Need: l.Qty, Have: l.Qty - missing})
			continue
		}
		for _, p := range picks {
			allocs = append(allocs, domain.Allocation{Line: i, ProductID: l.ProductID, BatchID: p.BatchID, BatchNo: p.BatchNo, Expiry: p.Expiry, Qty: p.Qty, UnitCost: p.Cost})
			for j := range stock[l.ProductID] {
				if stock[l.ProductID][j].ID == p.BatchID {
					stock[l.ProductID][j].Qty -= p.Qty
				}
			}
		}
	}
	return allocs, short
}

func productIDs(lines []domain.Line) []string {
	seen := map[string]bool{}
	var ids []string
	for _, l := range lines {
		if !seen[l.ProductID] {
			seen[l.ProductID] = true
			ids = append(ids, l.ProductID)
		}
	}
	sort.Strings(ids)
	return ids
}

func checkLines(lines []domain.Line) error {
	if len(lines) == 0 {
		return &domain.ValidationError{Fields: map[string]string{"lines": "minimal satu baris"}}
	}
	for _, l := range lines {
		if l.Qty < 1 {
			return &domain.ValidationError{Fields: map[string]string{"lines": "jumlah minimal 1"}}
		}
	}
	return nil
}

// Allocate plans FEFO without changing anything.
func (s *Postgres) Allocate(ctx context.Context, facilityID string, lines []domain.Line, today string) ([]domain.Allocation, error) {
	if err := checkLines(lines); err != nil {
		return nil, err
	}
	stock, err := loadForPlan(ctx, s.pool, facilityID, productIDs(lines), false)
	if err != nil {
		return nil, err
	}
	allocs, short := plan(stock, lines, today)
	if len(short) > 0 {
		return nil, &domain.ShortageError{Items: short}
	}
	return allocs, nil
}

// Deduct plans FEFO under row locks and writes batches and movements in one transaction; on a shortage nothing changes.
func (s *Postgres) Deduct(ctx context.Context, facilityID, userID string, in domain.DeductInput) ([]domain.Allocation, error) {
	if err := checkLines(in.Lines); err != nil {
		return nil, err
	}
	if in.Type != domain.MoveDispense && in.Type != domain.MoveSale {
		return nil, &domain.ValidationError{Fields: map[string]string{"type": "harus dispense atau sale"}}
	}
	var allocs []domain.Allocation
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		var witness map[string]string
		if in.WitnessID != "" {
			witness = map[string]string{}
			for _, l := range in.Lines {
				witness[l.ProductID] = in.WitnessID
			}
		}
		allocs, err = deductTx(ctx, tx, facilityID, userID, in, witness)
		return err
	})
	if err != nil {
		return nil, err
	}
	return allocs, nil
}

// deductTx is the FEFO deduction inside a transaction. witness maps a product to the witness booked on its movements
// (controlled products only).
func deductTx(ctx context.Context, tx pgx.Tx, facilityID, userID string, in domain.DeductInput, witness map[string]string) ([]domain.Allocation, error) {
	stock, err := loadForPlan(ctx, tx, facilityID, productIDs(in.Lines), true)
	if err != nil {
		return nil, err
	}
	allocs, short := plan(stock, in.Lines, in.Today)
	if len(short) > 0 {
		return nil, &domain.ShortageError{Items: short}
	}
	for _, a := range allocs {
		tag, err := tx.Exec(ctx, `UPDATE batches SET qty = qty - $3, updated_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid AND qty >= $3`, facilityID, a.BatchID, a.Qty)
		if err != nil {
			return nil, fmt.Errorf("deduct batch: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return nil, &domain.ShortageError{Items: []domain.Shortage{{ProductID: a.ProductID}}}
		}
		if _, err := insertMovement(ctx, tx, facilityID, userID, newMovement{productID: a.ProductID, batchID: a.BatchID, batchNo: a.BatchNo, typ: in.Type, qty: -a.Qty, reason: in.Reason, ref: in.Ref, cost: a.UnitCost, witnessID: witness[a.ProductID]}); err != nil {
			return nil, err
		}
	}
	return allocs, nil
}

// Restore adds quantities back to their batches and writes `return` movements.
func (s *Postgres) Restore(ctx context.Context, facilityID, userID, ref string, items []domain.RestoreItem) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		sorted := append([]domain.RestoreItem(nil), items...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].BatchID < sorted[j].BatchID })
		for _, it := range sorted {
			if it.Qty < 1 {
				return &domain.ValidationError{Fields: map[string]string{"qty": "minimal 1"}}
			}
			b, err := lockBatch(ctx, tx, facilityID, it.BatchID)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE batches SET qty = qty + $3, updated_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, b.id, it.Qty); err != nil {
				return fmt.Errorf("restore batch: %w", err)
			}
			if _, err := insertMovement(ctx, tx, facilityID, userID, newMovement{productID: b.productID, batchID: b.id, batchNo: b.batchNo, typ: domain.MoveReturn, qty: it.Qty, ref: ref, cost: b.cost}); err != nil {
				return err
			}
		}
		return nil
	})
}
