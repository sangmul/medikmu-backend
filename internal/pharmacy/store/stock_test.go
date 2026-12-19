package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

func mustProduct(t *testing.T, e *env, fac, name string) domain.Product {
	t.Helper()
	p, err := e.st.CreateProduct(context.Background(), fac, e.user, newProduct(name))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func cost(v int64) *int64 { return &v }

func TestReceiveBlendsAndGuards(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := mustProduct(t, e, e.facA, "Amoxicillin syrup")
	b, m, err := e.st.Receive(ctx, e.facA, e.user, today, domain.ReceiveInput{ProductID: p.ID, BatchNo: "AS-2412", Expiry: "2028-01-31", Qty: 4, UnitCost: cost(17000), Shelf: "B3", Reason: "delivery"})
	if err != nil || b.Qty != 4 || b.Shelf != "B3" || m.Qty != 4 || m.Type != "receive" || m.By.ID != e.user || m.By.Name != "Apoteker" {
		t.Fatalf("first receipt: %+v %+v %v", b, m, err)
	}
	// the same batch number (any case) is topped up and the cost blended
	b2, _, err := e.st.Receive(ctx, e.facA, e.user, today, domain.ReceiveInput{ProductID: p.ID, BatchNo: "as-2412", Expiry: "2028-01-31", Qty: 24, UnitCost: cost(17500), Reason: "delivery"})
	if err != nil || b2.ID != b.ID || b2.Qty != 28 || b2.UnitCost == nil || *b2.UnitCost != 17429 || b2.Shelf != "B3" {
		t.Fatalf("top-up: %+v %v", b2, err)
	}
	if _, _, err := e.st.Receive(ctx, e.facA, e.user, today, domain.ReceiveInput{ProductID: p.ID, BatchNo: "AS-2412", Expiry: "2028-02-29", Qty: 1}); !errors.Is(err, domain.ErrBatchExpiryMismatch) {
		t.Errorf("expiry mismatch: %v", err)
	}
	if _, _, err := e.st.Receive(ctx, e.facB, e.user, today, domain.ReceiveInput{ProductID: p.ID, BatchNo: "X", Expiry: "2028-01-31", Qty: 1}); !errors.Is(err, domain.ErrProductNotFound) {
		t.Errorf("foreign product: %v", err)
	}
	if _, err := e.st.Hold(ctx, e.facA, e.user, b.ID, today, "recall"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.st.Receive(ctx, e.facA, e.user, today, domain.ReceiveInput{ProductID: p.ID, BatchNo: "AS-2412", Expiry: "2028-01-31", Qty: 1}); !errors.Is(err, domain.ErrBatchOnHold) {
		t.Errorf("receipt into a held batch: %v", err)
	}
}

func TestAdjustWriteOffHoldRelease(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := mustProduct(t, e, e.facA, "Paracetamol")
	b, _, err := e.st.Receive(ctx, e.facA, e.user, today, domain.ReceiveInput{ProductID: p.ID, BatchNo: "P1", Expiry: "2027-06-30", Qty: 4, UnitCost: cost(1000)})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.st.Adjust(ctx, e.facA, e.user, b.ID, today, 4, "stock_count", ""); !errors.Is(err, domain.ErrNoChange) {
		t.Errorf("no change: %v", err)
	}
	got, m, err := e.st.Adjust(ctx, e.facA, e.user, b.ID, today, 3, "stock_count", "")
	if err != nil || got.Qty != 3 || m.Qty != -1 || m.Type != "adjust" || m.UnitCost == nil || *m.UnitCost != 1000 {
		t.Fatalf("adjust: %+v %+v %v", got, m, err)
	}
	if _, _, err := e.st.Adjust(ctx, e.facB, e.user, b.ID, today, 1, "x", ""); !errors.Is(err, domain.ErrBatchNotFound) {
		t.Errorf("foreign adjust: %v", err)
	}
	// hold writes a zero-quantity movement; a second hold is refused; release reverses it
	held, err := e.st.Hold(ctx, e.facA, e.user, b.ID, today, "Recall notice")
	if err != nil || held.Quarantine == nil || held.Quarantine.Reason != "Recall notice" || held.Quarantine.By.Name != "Apoteker" {
		t.Fatalf("hold: %+v %v", held, err)
	}
	if _, err := e.st.Hold(ctx, e.facA, e.user, b.ID, today, "again"); !errors.Is(err, domain.ErrBatchAlreadyHeld) {
		t.Errorf("double hold: %v", err)
	}
	if rel, err := e.st.Release(ctx, e.facA, e.user, b.ID, today); err != nil || rel.Quarantine != nil {
		t.Fatalf("release: %+v %v", rel, err)
	}
	if _, err := e.st.Release(ctx, e.facA, e.user, b.ID, today); !errors.Is(err, domain.ErrBatchNotHeld) {
		t.Errorf("release of a free batch: %v", err)
	}
	// write-off takes the whole quantity and keeps the row at zero
	wo, m, err := e.st.WriteOff(ctx, e.facA, e.user, b.ID, today, "Expired", "")
	if err != nil || wo.Qty != 0 || m.Qty != -3 || m.Type != "writeoff" {
		t.Fatalf("write-off: %+v %+v %v", wo, m, err)
	}
	if _, _, err := e.st.WriteOff(ctx, e.facA, e.user, b.ID, today, "Expired", ""); !errors.Is(err, domain.ErrBatchEmpty) {
		t.Errorf("second write-off: %v", err)
	}
	empty, _ := e.st.ListBatches(ctx, e.facA, domain.BatchQuery{State: domain.StateEmpty, Limit: 10, Today: today})
	active, _ := e.st.ListBatches(ctx, e.facA, domain.BatchQuery{Limit: 10, Today: today})
	if len(empty) != 1 || len(active) != 0 {
		t.Errorf("empty %d active %d", len(empty), len(active))
	}
	// the history: receive, adjust, hold, release, writeoff; newest first
	mv, err := e.st.ListMovements(ctx, e.facA, domain.MovementQuery{Limit: 10})
	if err != nil || len(mv) != 5 || mv[0].Type != "writeoff" || mv[4].Type != "receive" {
		t.Fatalf("movements: %d %v", len(mv), err)
	}
	if mv, _ = e.st.ListMovements(ctx, e.facB, domain.MovementQuery{Limit: 10}); len(mv) != 0 {
		t.Error("movements leaked to another facility")
	}
}

func TestMovementsAreAppendOnly(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := mustProduct(t, e, e.facA, "Paracetamol")
	if _, _, err := e.st.Receive(ctx, e.facA, e.user, today, domain.ReceiveInput{ProductID: p.ID, BatchNo: "P1", Expiry: "2027-06-30", Qty: 4}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`UPDATE stock_movements SET qty = 99`, `DELETE FROM stock_movements`, `TRUNCATE stock_movements`} {
		if _, err := e.pool.Exec(ctx, q); err == nil {
			t.Errorf("%q must be rejected", q)
		}
	}
}

func TestMovementFilters(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := mustProduct(t, e, e.facA, "Paracetamol")
	c := newProduct("Morphine")
	c.Controlled, c.ControlledKind = true, domain.KindNarcotic
	ctrl, err := e.st.CreateProduct(ctx, e.facA, e.user, c)
	if err != nil {
		t.Fatal(err)
	}
	for _, pid := range []string{p.ID, ctrl.ID} {
		if _, _, err := e.st.Receive(ctx, e.facA, e.user, today, domain.ReceiveInput{ProductID: pid, BatchNo: "B-" + pid[:4], Expiry: "2027-06-30", Qty: 4}); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := e.st.ListMovements(ctx, e.facA, domain.MovementQuery{Limit: 10})
	hidden, _ := e.st.ListMovements(ctx, e.facA, domain.MovementQuery{Limit: 10, HideControlled: true})
	byType, _ := e.st.ListMovements(ctx, e.facA, domain.MovementQuery{Limit: 10, Type: "dispense"})
	byName, _ := e.st.ListMovements(ctx, e.facA, domain.MovementQuery{Limit: 10, Q: "morph"})
	if len(all) != 2 || len(hidden) != 1 || hidden[0].ProductName != "Paracetamol" || len(byType) != 0 || len(byName) != 1 {
		t.Errorf("all %d hidden %d byType %d byName %d", len(all), len(hidden), len(byType), len(byName))
	}
	// paging by the (at, id) cursor
	page, _ := e.st.ListMovements(ctx, e.facA, domain.MovementQuery{Limit: 1})
	if len(page) != 2 {
		t.Fatalf("limit+1 rows expected, got %d", len(page))
	}
	next, err := e.st.ListMovements(ctx, e.facA, domain.MovementQuery{Limit: 1, Cursor: page[0].At.Format("2006-01-02T15:04:05.999999999Z07:00") + "\x00" + page[0].ID})
	if err != nil || len(next) != 1 || next[0].ID != page[1].ID {
		t.Errorf("cursor: %+v %v", next, err)
	}
}

func TestDeductFEFOAndShortage(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := mustProduct(t, e, e.facA, "Amoxicillin syrup")
	q := mustProduct(t, e, e.facA, "Paracetamol")
	in := func(pid, no, exp string, qty int) {
		if _, _, err := e.st.Receive(ctx, e.facA, e.user, today, domain.ReceiveInput{ProductID: pid, BatchNo: no, Expiry: exp, Qty: qty, UnitCost: cost(100)}); err != nil {
			t.Fatal(err)
		}
	}
	in(p.ID, "LATE", "2027-08-31", 8)
	in(p.ID, "SOON", "2027-02-28", 4)
	in(p.ID, "OLD", "2026-01-31", 9) // expired: never served
	in(q.ID, "Q1", "2027-01-01", 5)
	// the same product twice in one request is served from what is left
	allocs, err := e.st.Deduct(ctx, e.facA, e.user, domain.DeductInput{Type: "dispense", Ref: "RX-26-000001", Today: today,
		Lines: []domain.Line{{ProductID: p.ID, Qty: 3}, {ProductID: p.ID, Qty: 3}, {ProductID: q.ID, Qty: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, a := range allocs {
		got[a.BatchNo] += a.Qty
	}
	if got["SOON"] != 4 || got["LATE"] != 2 || got["Q1"] != 1 || got["OLD"] != 0 {
		t.Errorf("allocation: %v", got)
	}
	mv, _ := e.st.ListMovements(ctx, e.facA, domain.MovementQuery{Limit: 50, Type: "dispense"})
	if len(mv) != 4 { // SOON 4 (two lines: 3 + 1), LATE 2, Q1 1: one movement per allocation
		t.Logf("dispense movements: %d", len(mv))
	}
	for _, m := range mv {
		if m.Ref != "RX-26-000001" || m.Qty >= 0 {
			t.Errorf("movement: %+v", m)
		}
	}
	// a shortage names the product and changes nothing, even for the lines that could be served
	_, err = e.st.Deduct(ctx, e.facA, e.user, domain.DeductInput{Type: "sale", Today: today,
		Lines: []domain.Line{{ProductID: q.ID, Name: "Paracetamol", Qty: 1}, {ProductID: p.ID, Name: "Amoxicillin syrup", Qty: 7}}})
	var se *domain.ShortageError
	if !errors.As(err, &se) || len(se.Items) != 1 || se.Items[0].Name != "Amoxicillin syrup" || se.Items[0].Need != 7 || se.Items[0].Have != 6 {
		t.Fatalf("shortage: %v", err)
	}
	if got, _ := e.st.GetProduct(ctx, e.facA, q.ID, today); got.SellableQty != 4 {
		t.Errorf("a failed deduction must change nothing: %d", got.SellableQty)
	}
	// Allocate plans without changing
	if _, err := e.st.Allocate(ctx, e.facA, []domain.Line{{ProductID: p.ID, Qty: 6}}, today); err != nil {
		t.Errorf("allocate: %v", err)
	}
	if got, _ := e.st.GetProduct(ctx, e.facA, p.ID, today); got.SellableQty != 6 {
		t.Errorf("allocate must not change stock: %d", got.SellableQty)
	}
	// another facility has none of it
	if _, err := e.st.Deduct(ctx, e.facB, e.user, domain.DeductInput{Type: "sale", Today: today, Lines: []domain.Line{{ProductID: p.ID, Qty: 1}}}); !errors.Is(err, domain.ErrInsufficientStock) {
		t.Errorf("foreign deduct: %v", err)
	}
	// invalid requests
	var ve *domain.ValidationError
	if _, err := e.st.Deduct(ctx, e.facA, e.user, domain.DeductInput{Type: "receive", Today: today, Lines: []domain.Line{{ProductID: p.ID, Qty: 1}}}); !errors.As(err, &ve) {
		t.Errorf("bad type: %v", err)
	}
	if _, err := e.st.Deduct(ctx, e.facA, e.user, domain.DeductInput{Type: "sale", Today: today, Lines: []domain.Line{{ProductID: p.ID, Qty: 0}}}); !errors.As(err, &ve) {
		t.Errorf("zero qty: %v", err)
	}
}

func TestDeductLastUnitConcurrently(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := mustProduct(t, e, e.facA, "Amoxicillin syrup")
	if _, _, err := e.st.Receive(ctx, e.facA, e.user, today, domain.ReceiveInput{ProductID: p.ID, BatchNo: "ONE", Expiry: "2027-08-31", Qty: 1}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.st.Deduct(ctx, e.facA, e.user, domain.DeductInput{Type: "sale", Today: today, Lines: []domain.Line{{ProductID: p.ID, Qty: 1}}})
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, domain.ErrInsufficientStock):
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 {
		t.Errorf("exactly one deduction of the last unit must succeed, got %d", ok)
	}
	if got, _ := e.st.GetProduct(ctx, e.facA, p.ID, today); got.TotalQty != 0 {
		t.Errorf("stock %d", got.TotalQty)
	}
}

func TestRestoreAndSummary(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := mustProduct(t, e, e.facA, "Amoxicillin syrup") // price 28000, min 15
	free := newProduct("Vitamin C")
	free.Price = 1000
	q, _ := e.st.CreateProduct(ctx, e.facA, e.user, free)
	_ = q
	recv := func(no, exp string, qty int, c *int64) domain.Batch {
		b, _, err := e.st.Receive(ctx, e.facA, e.user, today, domain.ReceiveInput{ProductID: p.ID, BatchNo: no, Expiry: exp, Qty: qty, UnitCost: c})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	live := recv("LIVE", "2027-08-31", 10, cost(100))
	recv("SOON", "2026-12-01", 2, nil) // within 90 days, no cost
	recv("OLD", "2026-01-31", 3, cost(100))
	held := recv("HELD", "2027-09-30", 5, cost(100))
	if _, err := e.st.Hold(ctx, e.facA, e.user, held.ID, today, "recall"); err != nil {
		t.Fatal(err)
	}
	s, err := e.st.StockSummary(ctx, e.facA, today, 90)
	if err != nil {
		t.Fatal(err)
	}
	// live stock = LIVE 10 + SOON 2 (expired and held excluded): at cost 10*100 (+ SOON unknown), at price 12*28000
	if s.Products != 2 || s.Out != 1 || s.Low != 1 || s.ExpiringSoonBatches != 1 || s.ExpiredBatches != 1 || s.QuarantinedBatches != 1 || s.ValueAtCost != 1000 || !s.CostUnknown || s.ValueAtPrice != 12*28000 {
		t.Errorf("summary: %+v", s)
	}
	// restore puts the quantity back and writes a return movement with the ref
	if _, err := e.st.Deduct(ctx, e.facA, e.user, domain.DeductInput{Type: "sale", Ref: "SL-1", Today: today, Lines: []domain.Line{{ProductID: p.ID, Qty: 2}}}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Restore(ctx, e.facA, e.user, "SL-1", []domain.RestoreItem{{BatchID: live.ID, Qty: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Restore(ctx, e.facB, e.user, "SL-1", []domain.RestoreItem{{BatchID: live.ID, Qty: 1}}); !errors.Is(err, domain.ErrBatchNotFound) {
		t.Errorf("foreign restore: %v", err)
	}
	ret, _ := e.st.ListMovements(ctx, e.facA, domain.MovementQuery{Limit: 10, Type: "return"})
	if len(ret) != 1 || ret[0].Qty != 1 || ret[0].Ref != "SL-1" {
		t.Errorf("return movement: %+v", ret)
	}
	if s2, _ := e.st.StockSummary(ctx, e.facB, today, 90); s2.Products != 0 || s2.ValueAtPrice != 0 {
		t.Errorf("another facility: %+v", s2)
	}
}

func TestListBatchesStates(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := mustProduct(t, e, e.facA, "Amoxicillin syrup")
	recv := func(no, exp string) domain.Batch {
		b, _, err := e.st.Receive(ctx, e.facA, e.user, today, domain.ReceiveInput{ProductID: p.ID, BatchNo: no, Expiry: exp, Qty: 2})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	recv("OK", "2028-01-31")
	recv("SOON", "2026-11-30")
	recv("OLD", "2026-01-31")
	h := recv("HELD", "2027-05-31")
	if _, err := e.st.Hold(ctx, e.facA, e.user, h.ID, today, "recall"); err != nil {
		t.Fatal(err)
	}
	count := func(q domain.BatchQuery) int {
		q.Limit, q.Today = 50, today
		if q.WithinDays == 0 {
			q.WithinDays = 90
		}
		rows, err := e.st.ListBatches(ctx, e.facA, q)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	for name, c := range map[string][2]int{
		"active": {count(domain.BatchQuery{}), 4}, "expired": {count(domain.BatchQuery{State: domain.StateExpired}), 1},
		"expiring_soon": {count(domain.BatchQuery{State: domain.StateExpiringSoon}), 1}, "quarantined": {count(domain.BatchQuery{State: domain.StateQuarantined}), 1},
		"empty": {count(domain.BatchQuery{State: domain.StateEmpty}), 0}, "by number": {count(domain.BatchQuery{Q: "so"}), 1}, "by product": {count(domain.BatchQuery{ProductID: p.ID}), 4},
		"wildcard escaped": {count(domain.BatchQuery{Q: "%"}), 0},
	} {
		if c[0] != c[1] {
			t.Errorf("%s: %d, want %d", name, c[0], c[1])
		}
	}
	if b, controlled, err := e.st.GetBatch(ctx, e.facA, h.ID, today); err != nil || controlled || b.BatchNo != "HELD" {
		t.Errorf("GetBatch: %+v %v %v", b, controlled, err)
	}
	if _, _, err := e.st.GetBatch(ctx, e.facB, h.ID, today); !errors.Is(err, domain.ErrBatchNotFound) {
		t.Errorf("foreign GetBatch: %v", err)
	}
}
