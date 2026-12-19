package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

const today = "2026-10-21"

func newProduct(name string) domain.Product {
	return domain.Product{Name: name, Strength: "125 mg", Group: "Antibiotic", Unit: "bottle", Price: 28000, MinStock: 15, RxOnly: true, Active: true}
}

// addBatch inserts a batch row directly (the stock endpoints come with the batch issue).
func addBatch(t *testing.T, e *env, fac, product, no, expiry string, qty int, cost *int64, received string, quarantined bool) {
	t.Helper()
	q := `INSERT INTO batches (facility_id, product_id, batch_no, expiry, qty, unit_cost, received_at) VALUES ($1, $2, $3, $4::date, $5, $6, $7::date)`
	if quarantined {
		q = `INSERT INTO batches (facility_id, product_id, batch_no, expiry, qty, unit_cost, received_at, quarantine_reason, quarantined_at) VALUES ($1, $2, $3, $4::date, $5, $6, $7::date, 'recall', now())`
	}
	if _, err := e.pool.Exec(context.Background(), q, fac, product, no, expiry, qty, cost, received); err != nil {
		t.Fatal(err)
	}
}

func TestProductStockFigures(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p, err := e.st.CreateProduct(ctx, e.facA, e.user, newProduct("Amoxicillin syrup"))
	if err != nil || p.TotalQty != 0 || p.SellableQty != 0 || p.Status() != domain.StockOut {
		t.Fatalf("fresh product: %+v %v", p, err)
	}
	c17, c18 := int64(17000), int64(18000)
	addBatch(t, e, e.facA, p.ID, "OLD", "2026-01-31", 10, &c17, "2026-01-01", false) // expired: total only
	addBatch(t, e, e.facA, p.ID, "HOLD", "2027-03-31", 5, &c17, "2026-05-01", true)  // quarantined: total only
	addBatch(t, e, e.facA, p.ID, "A1", "2027-08-31", 8, &c17, "2026-09-01", false)   // sellable
	addBatch(t, e, e.facA, p.ID, "A2", "2027-02-28", 4, &c18, "2026-10-01", false)   // sellable, newest cost, nearest expiry
	addBatch(t, e, e.facA, p.ID, "EMPTY", "2026-12-31", 0, nil, "2026-10-02", false) // kept at zero: ignored
	got, err := e.st.GetProduct(ctx, e.facA, p.ID, today)
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalQty != 27 || got.SellableQty != 12 || got.NearestExpiry != "2027-02-28" || got.LatestCost == nil || *got.LatestCost != 18000 || got.Status() != domain.StockLow {
		t.Errorf("figures: %+v (cost %v)", got, got.LatestCost)
	}
	bs, err := e.st.ProductBatches(ctx, e.facA, p.ID, today)
	if err != nil || len(bs) != 4 || bs[0].BatchNo != "OLD" || bs[0].DaysToExp >= 0 || bs[1].BatchNo != "A2" {
		t.Fatalf("batches: %+v %v", bs, err)
	}
	var held *domain.Batch
	for i := range bs {
		if bs[i].BatchNo == "HOLD" {
			held = &bs[i]
		}
	}
	if held == nil || held.Quarantine == nil || held.Quarantine.Reason != "recall" {
		t.Errorf("quarantine not read: %+v", held)
	}
	// stock_status filter
	for status, want := range map[string]int{domain.StockLow: 1, domain.StockOK: 0, domain.StockOut: 0} {
		rows, err := e.st.ListProducts(ctx, e.facA, domain.ProductQuery{Active: true, Status: status, Limit: 10, Today: today})
		if err != nil || len(rows) != want {
			t.Errorf("status %s: %d rows %v", status, len(rows), err)
		}
	}
	// a foreign facility sees nothing of it
	if _, err := e.st.GetProduct(ctx, e.facB, p.ID, today); !errors.Is(err, domain.ErrProductNotFound) {
		t.Errorf("foreign get: %v", err)
	}
	if rows, _ := e.st.ListProducts(ctx, e.facB, domain.ProductQuery{Active: true, Limit: 10, Today: today}); len(rows) != 0 {
		t.Error("foreign list")
	}
	// delete with batches: in use
	if err := e.st.DeleteProduct(ctx, e.facA, p.ID); !errors.Is(err, domain.ErrProductInUse) {
		t.Errorf("delete in use: %v", err)
	}
	// controlled flag cannot flip while stock is on hand
	flip := newProduct("Amoxicillin syrup")
	flip.Controlled, flip.ControlledKind = true, domain.KindNarcotic
	if _, _, err := e.st.UpdateProduct(ctx, e.facA, p.ID, today, flip); !errors.Is(err, domain.ErrControlledHasStock) {
		t.Errorf("controlled with stock: %v", err)
	}
}

func TestProductCrudRules(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p, err := e.st.CreateProduct(ctx, e.facA, e.user, newProduct("Cefixime"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.CreateProduct(ctx, e.facA, e.user, newProduct("CEFIXIME")); !errors.Is(err, domain.ErrProductExists) {
		t.Errorf("duplicate: %v", err)
	}
	other := newProduct("Cefixime")
	other.Strength = "250 mg"
	if _, err := e.st.CreateProduct(ctx, e.facA, e.user, other); err != nil {
		t.Errorf("same name with another strength: %v", err)
	}
	if _, err := e.st.CreateProduct(ctx, e.facB, e.user, newProduct("Cefixime")); err != nil {
		t.Errorf("same product in another facility: %v", err)
	}
	bad := newProduct("Ghost")
	bad.SupplierID = "00000000-0000-4000-8000-0000000000ff"
	if _, err := e.st.CreateProduct(ctx, e.facA, e.user, bad); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("unknown supplier: %v", err)
	}
	bad = newProduct("Ghost")
	bad.MedicineID = "NO_SUCH_CODE"
	var ve *domain.ValidationError
	if _, err := e.st.CreateProduct(ctx, e.facA, e.user, bad); !errors.As(err, &ve) {
		t.Errorf("unknown medicine: %v", err)
	}
	sup, err := e.st.CreateSupplier(ctx, e.facA, e.user, domain.Supplier{Name: "PBF"})
	if err != nil {
		t.Fatal(err)
	}
	up := newProduct("Cefixime")
	up.SupplierID, up.Price, up.Active = sup.ID, 65000, false
	got, prev, err := e.st.UpdateProduct(ctx, e.facA, p.ID, today, up)
	if err != nil || got.SupplierID != sup.ID || got.Price != 65000 || got.Active || !prev.Active {
		t.Fatalf("update: %+v %+v %v", got, prev, err)
	}
	if rows, _ := e.st.ListProducts(ctx, e.facA, domain.ProductQuery{Active: true, Limit: 10, Today: today}); len(rows) != 1 {
		t.Errorf("inactive must be hidden by default: %d", len(rows))
	}
	// the supplier is now referenced by a product
	if err := e.st.DeleteSupplier(ctx, e.facA, sup.ID); !errors.Is(err, domain.ErrSupplierInUse) {
		t.Errorf("supplier with a product: %v", err)
	}
	if _, _, err := e.st.UpdateProduct(ctx, e.facB, p.ID, today, up); !errors.Is(err, domain.ErrProductNotFound) {
		t.Errorf("foreign update: %v", err)
	}
	if err := e.st.DeleteProduct(ctx, e.facB, p.ID); !errors.Is(err, domain.ErrProductNotFound) {
		t.Errorf("foreign delete: %v", err)
	}
	if err := e.st.DeleteProduct(ctx, e.facA, p.ID); err != nil {
		t.Errorf("delete: %v", err)
	}
}

func TestProductPagingAndFilters(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, n := range []string{"Bravo", "Alpha", "Charlie"} {
		p := newProduct(n)
		p.Emergency = n == "Bravo"
		if _, err := e.st.CreateProduct(ctx, e.facA, e.user, p); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := e.st.ListProducts(ctx, e.facA, domain.ProductQuery{Active: true, Limit: 2, Today: today})
	if err != nil || len(rows) != 3 || rows[0].Name != "Alpha" {
		t.Fatalf("page: %+v %v", rows, err)
	}
	cur := "bravo\x00125 mg\x00" + rows[1].ID
	rows, _ = e.st.ListProducts(ctx, e.facA, domain.ProductQuery{Active: true, Limit: 2, Today: today, Cursor: cur})
	if len(rows) != 1 || rows[0].Name != "Charlie" {
		t.Errorf("after cursor: %+v", rows)
	}
	yes := true
	if rows, _ = e.st.ListProducts(ctx, e.facA, domain.ProductQuery{Active: true, Limit: 10, Today: today, Emergency: &yes}); len(rows) != 1 {
		t.Errorf("emergency filter: %d", len(rows))
	}
}
