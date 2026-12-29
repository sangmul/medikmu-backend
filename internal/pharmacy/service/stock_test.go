package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

func at(s *Service, now string) {
	t, _ := time.Parse("2006-01-02T15:04:05Z", now)
	s.now = func() time.Time { return t }
}

func seededProduct(t *testing.T, s *Service, controlled bool) domain.Product {
	t.Helper()
	in := goodProduct()
	if controlled {
		in.Controlled, in.ControlledKind = true, "narcotic"
	}
	p, err := s.CreateProduct(context.Background(), who(facA, PH), in)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReceiveStockRules(t *testing.T) {
	ctx := context.Background()
	s, f, a := newSvc()
	at(s, "2026-10-21T03:00:00Z")
	p := seededProduct(t, s, false)
	ok := ReceiveInput{ProductID: p.ID, BatchNo: " AS-1 ", Expiry: "2027-01-31", Qty: 5}
	if _, err := s.ReceiveStock(ctx, who(facA, ST), ok); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff must not receive: %v", err)
	}
	for name, mut := range map[string]func(*ReceiveInput){
		"qty 0": func(i *ReceiveInput) { i.Qty = 0 }, "bad date": func(i *ReceiveInput) { i.Expiry = "31-01-2027" }, "negative cost": func(i *ReceiveInput) { i.UnitCost = new(int64); *i.UnitCost = -1 },
		"empty batch": func(i *ReceiveInput) { i.BatchNo = " " }, "bad product id": func(i *ReceiveInput) { i.ProductID = "x" },
	} {
		in := ok
		mut(&in)
		var ve *domain.ValidationError
		if _, err := s.ReceiveStock(ctx, who(facA, PH), in); !errors.As(err, &ve) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// an expiry in the past (the facility's date, Asia/Jakarta) is refused; today is fine
	in := ok
	in.Expiry = "2026-10-20"
	if _, err := s.ReceiveStock(ctx, who(facA, PH), in); !errors.Is(err, domain.ErrBatchExpired) {
		t.Errorf("expired: %v", err)
	}
	in.Expiry = "2026-10-21"
	if _, err := s.ReceiveStock(ctx, who(facA, PH), in); err != nil {
		t.Errorf("expiring today: %v", err)
	}
	if got := f.received[len(f.received)-1]; got.BatchNo != "AS-1" || got.Reason != "delivery" {
		t.Errorf("normalised input: %+v", got)
	}
	// 20:00 UTC is already the next day in Jakarta
	at(s, "2026-10-21T20:00:00Z")
	if _, err := s.ReceiveStock(ctx, who(facA, PH), in); !errors.Is(err, domain.ErrBatchExpired) {
		t.Errorf("facility date must be used: %v", err)
	}
	if _, err := s.ReceiveStock(ctx, who(facB, AD), ok); !errors.Is(err, domain.ErrProductNotFound) {
		t.Errorf("foreign product: %v", err)
	}
	if acts := a.Actions(); len(acts) < 2 || acts[1] != "stock.receive" {
		t.Errorf("audit: %v", acts)
	}
}

func TestControlledWitness(t *testing.T) {
	ctx := context.Background()
	s, f, _ := newSvc()
	at(s, "2026-10-21T03:00:00Z")
	p := seededProduct(t, s, true)
	f.roles[witnessUser] = PH
	in := ReceiveInput{ProductID: p.ID, BatchNo: "M1", Expiry: "2027-01-31", Qty: 5}
	if _, err := s.ReceiveStock(ctx, who(facA, PH), in); !errors.Is(err, domain.ErrWitnessRequired) {
		t.Errorf("missing witness: %v", err)
	}
	in.WitnessID = usr // the caller themself
	if _, err := s.ReceiveStock(ctx, who(facA, PH), in); !errors.Is(err, domain.ErrWitnessInvalid) {
		t.Errorf("self witness: %v", err)
	}
	in.WitnessID = "00000000-0000-4000-8000-0000000000e9" // not a member
	if _, err := s.ReceiveStock(ctx, who(facA, PH), in); !errors.Is(err, domain.ErrWitnessInvalid) {
		t.Errorf("non-member witness: %v", err)
	}
	for _, role := range []string{AD, ST, FI} {
		f.roles[witnessUser] = role
		in.WitnessID = witnessUser
		if _, err := s.ReceiveStock(ctx, who(facA, PH), in); !errors.Is(err, domain.ErrWitnessInvalid) {
			t.Errorf("%s as witness: %v", role, err)
		}
	}
	for _, role := range []string{PH, NU, DR} {
		f.roles[witnessUser] = role
		if _, err := s.ReceiveStock(ctx, who(facA, PH), in); err != nil {
			t.Errorf("%s as witness: %v", role, err)
		}
	}
	if f.received[len(f.received)-1].WitnessID != witnessUser {
		t.Error("the witness must reach the store")
	}
	// a non-controlled product ignores a witness
	q := seededProductNamed(t, s, "Paracetamol")
	if _, err := s.ReceiveStock(ctx, who(facA, PH), ReceiveInput{ProductID: q.ID, BatchNo: "B", Expiry: "2027-01-31", Qty: 1}); err != nil {
		t.Errorf("plain product: %v", err)
	}
	// adjust and write-off on a controlled batch: pharmacist only, with a witness
	f.controlledBatch[batchID] = true
	if _, err := s.AdjustBatch(ctx, who(facA, AD), batchID, 3, "stock_count", witnessUser); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("admin on a controlled batch: %v", err)
	}
	if _, err := s.AdjustBatch(ctx, who(facA, PH), batchID, 3, "stock_count", ""); !errors.Is(err, domain.ErrWitnessRequired) {
		t.Errorf("adjust without witness: %v", err)
	}
	if _, err := s.WriteOffBatch(ctx, who(facA, PH), batchID, "Expired", witnessUser); err != nil {
		t.Errorf("write-off with witness: %v", err)
	}
	f.controlledBatch[batchID] = false
	if _, err := s.AdjustBatch(ctx, who(facA, AD), batchID, 3, "stock_count", ""); err != nil {
		t.Errorf("admin on a plain batch: %v", err)
	}
}

func seededProductNamed(t *testing.T, s *Service, name string) domain.Product {
	t.Helper()
	in := goodProduct()
	in.Name = name
	p, err := s.CreateProduct(context.Background(), who(facA, PH), in)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBatchActionValidationAndAudit(t *testing.T) {
	ctx := context.Background()
	s, _, a := newSvc()
	var ve *domain.ValidationError
	if _, err := s.AdjustBatch(ctx, who(facA, PH), batchID, -1, "stock_count", ""); !errors.As(err, &ve) {
		t.Errorf("negative count: %v", err)
	}
	if _, err := s.AdjustBatch(ctx, who(facA, PH), batchID, 1, "no", ""); !errors.As(err, &ve) {
		t.Errorf("short reason: %v", err)
	}
	if _, err := s.WriteOffBatch(ctx, who(facA, PH), batchID, "", ""); !errors.As(err, &ve) {
		t.Errorf("empty reason: %v", err)
	}
	if _, err := s.HoldBatch(ctx, who(facA, PH), batchID, " "); !errors.As(err, &ve) {
		t.Errorf("empty hold reason: %v", err)
	}
	if _, err := s.HoldBatch(ctx, who(facA, DR), batchID, "recall"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("doctor must not hold: %v", err)
	}
	if _, err := s.AdjustBatch(ctx, who(facB, PH), batchID, 1, "stock_count", ""); !errors.Is(err, domain.ErrBatchNotFound) {
		t.Errorf("foreign batch: %v", err)
	}
	if _, err := s.ReleaseBatch(ctx, who(facA, AD), "bad"); !errors.Is(err, domain.ErrBatchNotFound) {
		t.Errorf("bad id: %v", err)
	}
	for _, step := range []func() error{
		func() error { _, err := s.AdjustBatch(ctx, who(facA, PH), batchID, 3, "stock_count", ""); return err },
		func() error { _, err := s.WriteOffBatch(ctx, who(facA, PH), batchID, "Expired", ""); return err },
		func() error { _, err := s.HoldBatch(ctx, who(facA, AD), batchID, "recall notice"); return err },
		func() error { _, err := s.ReleaseBatch(ctx, who(facA, AD), batchID); return err },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"stock.adjust", "stock.writeoff", "stock.hold", "stock.release"}
	got := a.Actions()
	if len(got) != 4 {
		t.Fatalf("audit %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("audit %d: %s, want %s", i, got[i], want[i])
		}
	}
}

func TestMovementAccessAndFilters(t *testing.T) {
	ctx := context.Background()
	s, f, _ := newSvc()
	for role, hide := range map[string]bool{AD: false, PH: false, FI: true, ST: true} {
		if _, err := s.ListMovements(ctx, who(facA, role), MovementList{}); err != nil {
			t.Fatalf("%s: %v", role, err)
		}
		if f.lastMovementQuery.HideControlled != hide {
			t.Errorf("%s: HideControlled = %v", role, f.lastMovementQuery.HideControlled)
		}
	}
	if _, err := s.ListMovements(ctx, who(facA, NU), MovementList{}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("nurse: %v", err)
	}
	if _, err := s.ListMovements(ctx, who(facA, AD), MovementList{From: "2026-10-01", To: "2026-10-31"}); err != nil {
		t.Fatal(err)
	}
	q := f.lastMovementQuery
	if q.From == nil || q.To == nil || q.To.Sub(*q.From) != 31*24*time.Hour { // inclusive of the last day
		t.Errorf("date range: %v .. %v", q.From, q.To)
	}
	var ve *domain.ValidationError
	for _, in := range []MovementList{{Type: "steal"}, {From: "yesterday"}, {Cursor: "!"}, {Limit: 500}, {ProductID: "x"}} {
		if _, err := s.ListMovements(ctx, who(facA, AD), in); !errors.As(err, &ve) {
			t.Errorf("%+v: %v", in, err)
		}
	}
	if _, err := s.StockSummary(ctx, who(facA, DR)); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("summary for doctor: %v", err)
	}
	if got, err := s.StockSummary(ctx, who(facA, FI)); err != nil || got.Products != 1 {
		t.Errorf("summary: %+v %v", got, err)
	}
}

func TestBatchListValidation(t *testing.T) {
	ctx := context.Background()
	s, _, _ := newSvc()
	var ve *domain.ValidationError
	for _, in := range []BatchList{{State: "gone"}, {ProductID: "x"}, {WithinDays: 9999}, {Limit: 201}, {Cursor: "zz"}} {
		if _, err := s.ListBatches(ctx, who(facA, AD), in); !errors.As(err, &ve) {
			t.Errorf("%+v: %v", in, err)
		}
	}
	if _, err := s.ListBatches(ctx, who(facA, NU), BatchList{}); err != nil {
		t.Errorf("nurse reads: %v", err)
	}
	if _, err := s.ListQuarantine(ctx, who(facA, FI)); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance on quarantine: %v", err)
	}
}

func TestWitnessesAreOnlyForPharmacistAndAdmin(t *testing.T) {
	ctx := context.Background()
	s, f, _ := newSvc()
	f.roles[witnessUser] = NU
	f.roles["00000000-0000-4000-8000-0000000000e1"] = ST
	f.roles[usr] = PH
	got, err := s.Witnesses(ctx, who(facA, PH))
	if err != nil || len(got) != 1 || got[0].ID != witnessUser || got[0].Role != NU {
		t.Fatalf("the nurse only (not staff, not the caller): %+v %v", got, err)
	}
	for _, role := range []string{ST, FI, NU, DR} {
		if _, err := s.Witnesses(ctx, who(facA, role)); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s must be refused: %v", role, err)
		}
	}
	if _, err := s.Witnesses(ctx, who(facA, AD)); err != nil {
		t.Errorf("admin: %v", err)
	}
}
