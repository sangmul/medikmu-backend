package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

func TestSettingsRoundTripAndKind(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, _, _, found, err := e.st.GetSettings(ctx, e.facA); err != nil || found {
		t.Fatalf("fresh facility: found=%v err=%v", found, err)
	}
	if _, err := e.st.SaveSettings(ctx, e.facA, e.user, "combined", true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.SaveSettings(ctx, e.facA, e.user, "combined", false); err != nil {
		t.Fatal(err)
	}
	b, req, at, found, err := e.st.GetSettings(ctx, e.facA)
	if err != nil || !found || b != "combined" || req || at.IsZero() {
		t.Fatalf("got %q %v %v %v %v", b, req, at, found, err)
	}
	if _, _, _, found, _ := e.st.GetSettings(ctx, e.facB); found {
		t.Error("settings leaked to another facility")
	}
	if k, err := e.st.FacilityKind(ctx, e.facA); err != nil || k != "clinic" {
		t.Errorf("kind %q %v", k, err)
	}
}

func TestSuppliersIsolationAndRules(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	s, err := e.st.CreateSupplier(ctx, e.facA, e.user, domain.Supplier{Name: "PBF Karya Medika", WhatsApp: "6281211110001", CreditLimit: 25000000, Verified: true, DiscountPct: 2.5, DiscountAbove: 5000000})
	if err != nil || s.DiscountPct != 2.5 || s.Outstanding != 0 || !s.Verified {
		t.Fatalf("create: %+v %v", s, err)
	}
	if _, err := e.st.CreateSupplier(ctx, e.facA, e.user, domain.Supplier{Name: "pbf karya medika"}); !errors.Is(err, domain.ErrSupplierExists) {
		t.Errorf("duplicate name: %v", err)
	}
	if _, err := e.st.CreateSupplier(ctx, e.facB, e.user, domain.Supplier{Name: "PBF Karya Medika"}); err != nil {
		t.Errorf("same name in another facility must work: %v", err)
	}
	// facility B cannot see, change or delete A's supplier
	if _, err := e.st.GetSupplier(ctx, e.facB, s.ID); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("get foreign: %v", err)
	}
	if _, err := e.st.UpdateSupplier(ctx, e.facB, s.ID, domain.Supplier{Name: "X"}); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("update foreign: %v", err)
	}
	if err := e.st.DeleteSupplier(ctx, e.facB, s.ID); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("delete foreign: %v", err)
	}
	up, err := e.st.UpdateSupplier(ctx, e.facA, s.ID, domain.Supplier{Name: "PBF Karya", Contact: "Andi"})
	if err != nil || up.Name != "PBF Karya" || up.Contact != "Andi" || up.Verified {
		t.Fatalf("update: %+v %v", up, err)
	}
	// paging and filters
	for _, n := range []string{"Bravo", "Alpha", "Charlie"} {
		if _, err := e.st.CreateSupplier(ctx, e.facA, e.user, domain.Supplier{Name: n, Verified: n == "Alpha"}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := e.st.ListSuppliers(ctx, e.facA, domain.SupplierQuery{Limit: 2})
	if err != nil || len(rows) != 3 || rows[0].Name != "Alpha" {
		t.Fatalf("list: %+v %v", rows, err)
	}
	yes := true
	if rows, _ = e.st.ListSuppliers(ctx, e.facA, domain.SupplierQuery{Limit: 10, Verified: &yes}); len(rows) != 1 {
		t.Errorf("verified filter: %d", len(rows))
	}
	if rows, _ = e.st.ListSuppliers(ctx, e.facA, domain.SupplierQuery{Limit: 10, Q: "50%"}); len(rows) != 0 {
		t.Errorf("wildcard must be escaped: %d", len(rows))
	}
	if err := e.st.DeleteSupplier(ctx, e.facA, s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.GetSupplier(ctx, e.facA, s.ID); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("after delete: %v", err)
	}
}
