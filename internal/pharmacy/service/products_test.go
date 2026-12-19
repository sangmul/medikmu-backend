package service

import (
	"context"
	"errors"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

func goodProduct() ProductInput {
	return ProductInput{Name: "Cefixime syrup", Strength: "100 mg / 5 mL", Group: "Antibiotic", Unit: "bottle", Price: 65000, MinStock: 5, RxOnly: true}
}

func TestProductValidation(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		mutate func(*ProductInput)
		field  string
	}{
		{"short name", func(p *ProductInput) { p.Name = "A" }, "name"},
		{"no group", func(p *ProductInput) { p.Group = " " }, "group"},
		{"bad unit", func(p *ProductInput) { p.Unit = "pallet" }, "unit"},
		{"negative price", func(p *ProductInput) { p.Price = -1 }, "price"},
		{"negative min stock", func(p *ProductInput) { p.MinStock = -1 }, "min_stock"},
		{"controlled without kind", func(p *ProductInput) { p.Controlled = true }, "controlled_kind"},
		{"kind without controlled", func(p *ProductInput) { p.ControlledKind = "narcotic" }, "controlled_kind"},
		{"bad kind", func(p *ProductInput) { p.Controlled, p.ControlledKind = true, "opioid" }, "controlled_kind"},
		{"bad supplier id", func(p *ProductInput) { p.SupplierID = "x" }, "supplier_id"},
		{"bad medicine code", func(p *ProductInput) { p.MedicineID = "amox cillin" }, "medicine_id"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _, _ := newSvc()
			in := goodProduct()
			c.mutate(&in)
			var ve *domain.ValidationError
			if _, err := s.CreateProduct(ctx, who(facA, AD), in); !errors.As(err, &ve) || ve.Fields[c.field] == "" {
				t.Errorf("want validation error on %s, got %v", c.field, err)
			}
		})
	}
}

func TestProductRulesAndAudit(t *testing.T) {
	ctx := context.Background()
	s, f, a := newSvc()
	if _, err := s.CreateProduct(ctx, who(facA, ST), goodProduct()); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff must not create: %v", err)
	}
	if _, err := s.CreateProduct(ctx, who(facA, PH), ProductInput{Name: "Paracetamol", Group: "Analgesic", Unit: "strip", SupplierID: "00000000-0000-4000-8000-0000000000ff"}); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("unknown supplier: %v", err)
	}
	// controlled forces rx_only
	m, err := s.CreateProduct(ctx, who(facA, PH), ProductInput{Name: "Morphine", Group: "Opioid", Unit: "vial", Controlled: true, ControlledKind: "narcotic"})
	if err != nil || !m.RxOnly || !m.Controlled || !m.Active {
		t.Fatalf("controlled: %+v %v", m, err)
	}
	if _, err := s.CreateProduct(ctx, who(facA, AD), ProductInput{Name: "MORPHINE", Group: "Opioid", Unit: "vial"}); !errors.Is(err, domain.ErrProductExists) {
		t.Errorf("duplicate: %v", err)
	}
	// another facility: 404
	if _, err := s.GetProduct(ctx, who(facB, AD), m.ID); !errors.Is(err, domain.ErrProductNotFound) {
		t.Errorf("foreign get: %v", err)
	}
	if _, err := s.UpdateProduct(ctx, who(facB, AD), m.ID, goodProduct()); !errors.Is(err, domain.ErrProductNotFound) {
		t.Errorf("foreign update: %v", err)
	}
	// controlled flag cannot change with stock on hand
	f.stock[m.ID] = 3
	if _, err := s.UpdateProduct(ctx, who(facA, PH), m.ID, ProductInput{Name: "Morphine", Group: "Opioid", Unit: "vial"}); !errors.Is(err, domain.ErrControlledHasStock) {
		t.Errorf("controlled with stock: %v", err)
	}
	// update without `active` keeps it; deactivating is its own audit action with old and new value
	f.stock[m.ID] = 0
	off := false
	if _, err := s.UpdateProduct(ctx, who(facA, PH), m.ID, ProductInput{Name: "Morphine", Group: "Opioid", Unit: "vial", Controlled: true, ControlledKind: "narcotic", Active: &off}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.UpdateProduct(ctx, who(facA, PH), m.ID, ProductInput{Name: "Morphine", Group: "Opioid", Unit: "vial", Controlled: true, ControlledKind: "narcotic"}); got.Active {
		t.Error("an update without active must keep it inactive")
	}
	if _, err := s.UpdateProduct(ctx, who(facA, PH), m.ID, ProductInput{Name: "Morphine", Group: "Opioid", Unit: "vial"}); err != nil {
		t.Fatal(err)
	}
	last := a.Entries[len(a.Entries)-1]
	if last.Action != "product.update" || last.Metadata["controlled_from"] != true || last.Metadata["controlled_to"] != false {
		t.Errorf("audit of the controlled change: %+v", last)
	}
	if a.Entries[1].Action != "product.deactivate" {
		t.Errorf("deactivate audit: %v", a.Actions())
	}
	// delete: only admin; in use is 409
	f.stock[m.ID] = 1
	if err := s.DeleteProduct(ctx, who(facA, PH), m.ID); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("only admin deletes: %v", err)
	}
	if err := s.DeleteProduct(ctx, who(facA, AD), m.ID); !errors.Is(err, domain.ErrProductInUse) {
		t.Errorf("in use: %v", err)
	}
}

func TestProductListRolesAndPaging(t *testing.T) {
	ctx := context.Background()
	s, _, _ := newSvc()
	for _, n := range []string{"Alpha", "Bravo", "Charlie"} {
		in := goodProduct()
		in.Name = n
		if _, err := s.CreateProduct(ctx, who(facA, AD), in); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{AD, PH, ST, FI, DR, NU} {
		if _, err := s.ListProducts(ctx, who(facA, role), ProductList{}); err != nil {
			t.Errorf("%s must read: %v", role, err)
		}
	}
	p, err := s.ListProducts(ctx, who(facA, DR), ProductList{Limit: 2})
	if err != nil || len(p.Products) != 2 || p.Next == "" {
		t.Fatalf("page: %+v %v", p, err)
	}
	var ve *domain.ValidationError
	for _, in := range []ProductList{{Limit: 201}, {Status: "full"}, {SupplierID: "x"}, {Cursor: "!"}} {
		if _, err := s.ListProducts(ctx, who(facA, AD), in); !errors.As(err, &ve) {
			t.Errorf("%+v: %v", in, err)
		}
	}
	if got, _ := s.ListProducts(ctx, who(facB, AD), ProductList{}); len(got.Products) != 0 {
		t.Error("another facility sees products")
	}
}
