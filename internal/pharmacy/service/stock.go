package service

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// MaxStockLimit is the largest page of batches or movements.
const MaxStockLimit = 200

// DefaultStockLimit is the default page of batches or movements.
const DefaultStockLimit = 50

// Inventory is the stock engine other use cases (dispensing, sales, ER, ward) call after they have authorised the caller.
func (s *Service) Inventory() domain.InventoryStore { return s.store }

// Today is the facility's calendar date, for callers that plan stock.
func (s *Service) Today() string { return s.today() }

// checkWitness enforces the controlled-drug rule: a witness is required, is another member of the facility, and is a pharmacist, nurse or doctor.
func (s *Service) checkWitness(ctx context.Context, who authctx.Principal, witnessID string) error {
	if witnessID == "" {
		return domain.ErrWitnessRequired
	}
	if !uuidRe.MatchString(witnessID) || witnessID == who.UserID {
		return domain.ErrWitnessInvalid
	}
	role, err := s.store.MemberRole(ctx, who.FacilityID, witnessID)
	if err != nil {
		return err
	}
	if role != PH && role != NU && role != DR {
		return domain.ErrWitnessInvalid
	}
	return nil
}

func reasonOK(r string, f map[string]string) string {
	r = strings.TrimSpace(r)
	if n := utf8.RuneCountInString(r); n < 3 || n > 120 {
		f["reason"] = "3 sampai 120 karakter"
	}
	return r
}

func parseDate(v string) (time.Time, bool) {
	t, err := time.Parse("2006-01-02", v)
	return t, err == nil
}

// BatchList is GET /pharmacy/batches.
type BatchList struct {
	ProductID, State, Q string
	WithinDays          int
	Limit               int
	Cursor              string
}

// BatchPage is a page; Next is "" on the last page.
type BatchPage struct {
	Batches []domain.Batch
	Next    string
}

// StockChange is a batch with the movement that changed it.
type StockChange struct {
	Batch    domain.Batch
	Movement domain.Movement
}

// ListBatches returns a page of batches.
func (s *Service) ListBatches(ctx context.Context, who authctx.Principal, in BatchList) (BatchPage, error) {
	if err := s.access(ctx, who, AD, PH, ST, FI, DR, NU); err != nil {
		return BatchPage{}, err
	}
	return s.listBatches(ctx, who, in)
}

// ListQuarantine returns the batches on hold that still have stock.
func (s *Service) ListQuarantine(ctx context.Context, who authctx.Principal) (BatchPage, error) {
	if err := s.access(ctx, who, AD, PH, ST); err != nil {
		return BatchPage{}, err
	}
	return s.listBatches(ctx, who, BatchList{State: domain.StateQuarantined, Limit: MaxStockLimit})
}

// Witnesses lists who can witness a controlled-drug action for the caller: the other pharmacists, nurses and doctors of the facility.
// A pharmacist cannot read the team list (admin only), and picking a witness needs only a name.
func (s *Service) Witnesses(ctx context.Context, who authctx.Principal) ([]domain.Witness, error) {
	if err := s.access(ctx, who, AD, PH); err != nil {
		return nil, err
	}
	return s.store.Witnesses(ctx, who.FacilityID, who.UserID)
}

func (s *Service) listBatches(ctx context.Context, who authctx.Principal, in BatchList) (BatchPage, error) {
	f := map[string]string{}
	switch in.State {
	case "", domain.StateActive, domain.StateExpired, domain.StateExpiringSoon, domain.StateQuarantined, domain.StateEmpty:
	default:
		f["state"] = "harus active, expired, expiring_soon, quarantined, atau empty"
	}
	if in.ProductID != "" && !uuidRe.MatchString(in.ProductID) {
		f["product_id"] = "tidak valid"
	}
	if in.WithinDays < 0 || in.WithinDays > 730 {
		f["expiring_within_days"] = "antara 1 dan 730"
	}
	if in.Limit < 0 || in.Limit > MaxStockLimit {
		f["limit"] = "antara 1 dan 200"
	}
	if utf8.RuneCountInString(in.Q) > 60 {
		f["q"] = "maksimal 60 karakter"
	}
	cursor := ""
	if in.Cursor != "" {
		if parts, ok := decodeCursor(in.Cursor, 2); ok && uuidRe.MatchString(parts[1]) {
			if _, ok := parseDate(parts[0]); ok {
				cursor = parts[0] + "\x00" + parts[1]
			}
		}
		if cursor == "" {
			f["cursor"] = "tidak valid"
		}
	}
	if len(f) > 0 {
		return BatchPage{}, &domain.ValidationError{Fields: f}
	}
	limit, within := in.Limit, in.WithinDays
	if limit == 0 {
		limit = DefaultStockLimit
	}
	if within == 0 {
		within = domain.ExpiryWarnDays
	}
	rows, err := s.store.ListBatches(ctx, who.FacilityID, domain.BatchQuery{ProductID: in.ProductID, State: in.State, WithinDays: within, Q: strings.TrimSpace(in.Q), Limit: limit, Cursor: cursor, Today: s.today()})
	if err != nil {
		return BatchPage{}, err
	}
	page := BatchPage{Batches: rows}
	if len(rows) > limit {
		page.Batches = rows[:limit]
		last := rows[limit-1]
		page.Next = encodeCursor(last.Expiry, last.ID)
	}
	return page, nil
}

// ReceiveInput is POST /pharmacy/stock-receipts.
type ReceiveInput struct {
	ProductID, BatchNo, Expiry string
	Qty                        int
	UnitCost                   *int64
	Shelf, Reason, WitnessID   string
}

// ReceiveStock adds stock without a purchase order (pharmacist, admin) and audits it.
func (s *Service) ReceiveStock(ctx context.Context, who authctx.Principal, in ReceiveInput) (StockChange, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return StockChange{}, err
	}
	f := map[string]string{}
	if !uuidRe.MatchString(in.ProductID) {
		f["product_id"] = "tidak valid"
	}
	batchNo := strings.TrimSpace(in.BatchNo)
	if n := utf8.RuneCountInString(batchNo); n < 1 || n > 60 {
		f["batch_no"] = "wajib diisi, maksimal 60 karakter"
	}
	exp, okDate := parseDate(in.Expiry)
	if !okDate {
		f["expiry"] = "format YYYY-MM-DD"
	}
	if in.Qty < 1 {
		f["qty"] = "minimal 1"
	}
	if in.UnitCost != nil && *in.UnitCost < 0 {
		f["unit_cost"] = "tidak boleh negatif"
	}
	shelf := strings.TrimSpace(in.Shelf)
	if utf8.RuneCountInString(shelf) > 30 {
		f["shelf"] = "maksimal 30 karakter"
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "delivery"
	}
	if utf8.RuneCountInString(reason) > 120 {
		f["reason"] = "maksimal 120 karakter"
	}
	if len(f) > 0 {
		return StockChange{}, &domain.ValidationError{Fields: f}
	}
	if exp.Format("2006-01-02") < s.today() {
		return StockChange{}, domain.ErrBatchExpired
	}
	p, err := s.store.GetProduct(ctx, who.FacilityID, in.ProductID, s.today())
	if err != nil {
		return StockChange{}, err
	}
	witness := ""
	if p.Controlled {
		if err := s.checkWitness(ctx, who, in.WitnessID); err != nil {
			return StockChange{}, err
		}
		witness = in.WitnessID
	}
	b, m, err := s.store.Receive(ctx, who.FacilityID, who.UserID, s.today(), domain.ReceiveInput{ProductID: in.ProductID, BatchNo: batchNo, Expiry: in.Expiry, Qty: in.Qty,
		UnitCost: in.UnitCost, Shelf: shelf, Reason: reason, WitnessID: witness})
	if err != nil {
		return StockChange{}, err
	}
	if err := s.rec(ctx, who, "stock.receive", "batch", b.ID, map[string]any{"product_id": b.ProductID, "qty": in.Qty}); err != nil {
		return StockChange{}, err
	}
	return StockChange{Batch: b, Movement: m}, nil
}

// batchAndRule loads a batch of the facility and applies the controlled-product rule (pharmacist only, with a witness).
func (s *Service) batchAndRule(ctx context.Context, who authctx.Principal, id, witnessID string) (domain.Batch, string, error) {
	if !uuidRe.MatchString(id) {
		return domain.Batch{}, "", domain.ErrBatchNotFound
	}
	b, controlled, err := s.store.GetBatch(ctx, who.FacilityID, id, s.today())
	if err != nil {
		return domain.Batch{}, "", err
	}
	if !controlled {
		return b, "", nil
	}
	if who.Role != PH {
		return domain.Batch{}, "", domain.ErrForbidden
	}
	if err := s.checkWitness(ctx, who, witnessID); err != nil {
		return domain.Batch{}, "", err
	}
	return b, witnessID, nil
}

// AdjustBatch sets a batch to the counted quantity and audits it.
func (s *Service) AdjustBatch(ctx context.Context, who authctx.Principal, id string, counted int, reason, witnessID string) (StockChange, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return StockChange{}, err
	}
	f := map[string]string{}
	if counted < 0 {
		f["counted"] = "tidak boleh negatif"
	}
	reason = reasonOK(reason, f)
	if len(f) > 0 {
		return StockChange{}, &domain.ValidationError{Fields: f}
	}
	_, witness, err := s.batchAndRule(ctx, who, id, witnessID)
	if err != nil {
		return StockChange{}, err
	}
	b, m, err := s.store.Adjust(ctx, who.FacilityID, who.UserID, id, s.today(), counted, reason, witness)
	if err != nil {
		return StockChange{}, err
	}
	if err := s.rec(ctx, who, "stock.adjust", "batch", id, map[string]any{"product_id": b.ProductID, "delta": m.Qty, "reason": reason}); err != nil {
		return StockChange{}, err
	}
	return StockChange{Batch: b, Movement: m}, nil
}

// WriteOffBatch removes the whole remaining quantity of a batch and audits it.
func (s *Service) WriteOffBatch(ctx context.Context, who authctx.Principal, id, reason, witnessID string) (StockChange, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return StockChange{}, err
	}
	f := map[string]string{}
	reason = reasonOK(reason, f)
	if len(f) > 0 {
		return StockChange{}, &domain.ValidationError{Fields: f}
	}
	_, witness, err := s.batchAndRule(ctx, who, id, witnessID)
	if err != nil {
		return StockChange{}, err
	}
	b, m, err := s.store.WriteOff(ctx, who.FacilityID, who.UserID, id, s.today(), reason, witness)
	if err != nil {
		return StockChange{}, err
	}
	if err := s.rec(ctx, who, "stock.writeoff", "batch", id, map[string]any{"product_id": b.ProductID, "qty": -m.Qty, "reason": reason}); err != nil {
		return StockChange{}, err
	}
	return StockChange{Batch: b, Movement: m}, nil
}

// HoldBatch puts a batch in quarantine and audits it.
func (s *Service) HoldBatch(ctx context.Context, who authctx.Principal, id, reason string) (domain.Batch, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return domain.Batch{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Batch{}, domain.ErrBatchNotFound
	}
	reason = strings.TrimSpace(reason)
	if n := utf8.RuneCountInString(reason); n < 3 || n > 200 {
		return domain.Batch{}, &domain.ValidationError{Fields: map[string]string{"reason": "3 sampai 200 karakter"}}
	}
	b, err := s.store.Hold(ctx, who.FacilityID, who.UserID, id, s.today(), reason)
	if err != nil {
		return domain.Batch{}, err
	}
	if err := s.rec(ctx, who, "stock.hold", "batch", id, map[string]any{"product_id": b.ProductID}); err != nil {
		return domain.Batch{}, err
	}
	return b, nil
}

// ReleaseBatch takes a batch out of quarantine and audits it.
func (s *Service) ReleaseBatch(ctx context.Context, who authctx.Principal, id string) (domain.Batch, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return domain.Batch{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Batch{}, domain.ErrBatchNotFound
	}
	b, err := s.store.Release(ctx, who.FacilityID, who.UserID, id, s.today())
	if err != nil {
		return domain.Batch{}, err
	}
	if err := s.rec(ctx, who, "stock.release", "batch", id, map[string]any{"product_id": b.ProductID}); err != nil {
		return domain.Batch{}, err
	}
	return b, nil
}

// MovementList is GET /pharmacy/movements.
type MovementList struct {
	ProductID, BatchNo, Type, Ref, From, To, Q string
	Limit                                      int
	Cursor                                     string
}

// MovementPage is a page; Next is "" on the last page.
type MovementPage struct {
	Movements []domain.Movement
	Next      string
}

// ListMovements returns the stock history; finance and staff do not see controlled products.
func (s *Service) ListMovements(ctx context.Context, who authctx.Principal, in MovementList) (MovementPage, error) {
	if err := s.access(ctx, who, AD, PH, FI, ST); err != nil {
		return MovementPage{}, err
	}
	f := map[string]string{}
	if in.ProductID != "" && !uuidRe.MatchString(in.ProductID) {
		f["product_id"] = "tidak valid"
	}
	if in.Type != "" && !domain.MovementTypes[in.Type] {
		f["type"] = "tipe tidak dikenal"
	}
	if in.Limit < 0 || in.Limit > MaxStockLimit {
		f["limit"] = "antara 1 dan 200"
	}
	q := domain.MovementQuery{ProductID: in.ProductID, BatchNo: strings.TrimSpace(in.BatchNo), Type: in.Type, Ref: strings.TrimSpace(in.Ref), Q: strings.TrimSpace(in.Q),
		Limit: in.Limit, HideControlled: who.Role != PH && who.Role != AD}
	if in.From != "" {
		if d, ok := parseDate(in.From); ok {
			t := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, s.zone)
			q.From = &t
		} else {
			f["from"] = "format YYYY-MM-DD"
		}
	}
	if in.To != "" {
		if d, ok := parseDate(in.To); ok {
			t := time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, s.zone)
			q.To = &t
		} else {
			f["to"] = "format YYYY-MM-DD"
		}
	}
	if in.Cursor != "" {
		parts, ok := decodeCursor(in.Cursor, 2)
		if _, err := time.Parse(time.RFC3339Nano, firstOf(parts)); !ok || err != nil || !uuidRe.MatchString(parts[1]) {
			f["cursor"] = "tidak valid"
		} else {
			q.Cursor = parts[0] + "\x00" + parts[1]
		}
	}
	if len(f) > 0 {
		return MovementPage{}, &domain.ValidationError{Fields: f}
	}
	if q.Limit == 0 {
		q.Limit = DefaultStockLimit
	}
	rows, err := s.store.ListMovements(ctx, who.FacilityID, q)
	if err != nil {
		return MovementPage{}, err
	}
	page := MovementPage{Movements: rows}
	if len(rows) > q.Limit {
		page.Movements = rows[:q.Limit]
		last := rows[q.Limit-1]
		page.Next = encodeCursor(last.At.UTC().Format(time.RFC3339Nano), last.ID)
	}
	return page, nil
}

func firstOf(p []string) string {
	if len(p) == 0 {
		return ""
	}
	return p[0]
}

// StockSummary returns the counters and values of the shelf.
func (s *Service) StockSummary(ctx context.Context, who authctx.Principal) (domain.StockSummary, error) {
	if err := s.access(ctx, who, AD, PH, FI, ST); err != nil {
		return domain.StockSummary{}, err
	}
	return s.store.StockSummary(ctx, who.FacilityID, s.today(), domain.ExpiryWarnDays)
}
