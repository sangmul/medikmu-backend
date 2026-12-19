package service

import (
	"context"
	"errors"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

func ptr[T any](v T) *T { return &v }

func TestSettingsRolesAndModes(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		who  authctx.Principal
		want error
	}{
		{"admin reads", who(facA, AD), nil}, {"nurse reads", who(facA, NU), nil}, {"doctor reads", who(facA, DR), nil},
		{"no facility", authctx.Principal{UserID: usr}, domain.ErrForbidden},
		{"unknown role", who(facA, "patient"), domain.ErrForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _, _ := newSvc()
			if _, err := s.GetSettings(ctx, c.who); !errors.Is(err, c.want) {
				t.Errorf("err = %v, want %v", err, c.want)
			}
		})
	}
	s, f, _ := newSvc()
	got, err := s.GetSettings(ctx, who(facA, PH))
	if err != nil || got.Mode != domain.ModeInClinic || got.Billing != "separate" || !got.UpdatedAt.IsZero() {
		t.Fatalf("defaults: %+v %v", got, err)
	}
	if got, _ = s.GetSettings(ctx, who(facB, PH)); got.Mode != domain.ModeStandalone {
		t.Errorf("pharmacy kind must be standalone: %+v", got)
	}
	f.kinds[facA] = domain.KindSoloDoctor
	if _, err := s.GetSettings(ctx, who(facA, AD)); !errors.Is(err, domain.ErrNotEnabled) {
		t.Errorf("solo doctor: %v", err)
	}
}

func TestUpdateSettings(t *testing.T) {
	ctx := context.Background()
	s, f, a := newSvc()
	if _, err := s.UpdateSettings(ctx, who(facA, PH), SettingsInput{Billing: ptr("combined")}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("only admin may change: %v", err)
	}
	var ve *domain.ValidationError
	if _, err := s.UpdateSettings(ctx, who(facA, AD), SettingsInput{Billing: ptr("weird")}); !errors.As(err, &ve) || ve.Fields["pharmacy_billing"] == "" {
		t.Errorf("billing validation: %v", err)
	}
	got, err := s.UpdateSettings(ctx, who(facA, AD), SettingsInput{Billing: ptr("combined"), PharmacistRequired: ptr(true)})
	if err != nil || got.Billing != "combined" || !got.PharmacistRequired {
		t.Fatalf("update: %+v %v", got, err)
	}
	// a field left out keeps its value
	if got, _ = s.UpdateSettings(ctx, who(facA, AD), SettingsInput{PharmacistRequired: ptr(false)}); got.Billing != "combined" {
		t.Errorf("billing must be kept: %+v", got)
	}
	// standalone pharmacy always stores false
	if got, _ = s.UpdateSettings(ctx, who(facB, AD), SettingsInput{PharmacistRequired: ptr(true)}); got.PharmacistRequired || f.required[facB] {
		t.Errorf("standalone must store false: %+v", got)
	}
	if acts := a.Actions(); len(acts) != 3 || acts[0] != "pharmacy.settings.update" {
		t.Errorf("audit: %v", acts)
	}
}

func TestRequirePharmacist(t *testing.T) {
	ctx := context.Background()
	s, f, _ := newSvc()
	if err := s.RequirePharmacist(ctx, who(facA, ST)); err != nil {
		t.Errorf("not required by default: %v", err)
	}
	f.billing[facA], f.required[facA] = "separate", true
	if err := s.RequirePharmacist(ctx, who(facA, ST)); !errors.Is(err, domain.ErrPharmacistRequired) {
		t.Errorf("staff must be refused: %v", err)
	}
	if err := s.RequirePharmacist(ctx, who(facA, PH)); err != nil {
		t.Errorf("pharmacist allowed: %v", err)
	}
}

func TestSupplierValidation(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		in    SupplierInput
		field string
	}{
		{"empty name", SupplierInput{}, "name"},
		{"plus in whatsapp", SupplierInput{Name: "A", WhatsApp: "+6281211110002"}, "whatsapp"},
		{"letters in whatsapp", SupplierInput{Name: "A", WhatsApp: "62812abc"}, "whatsapp"},
		{"negative credit", SupplierInput{Name: "A", CreditLimit: -1}, "credit_limit"},
		{"discount over 100", SupplierInput{Name: "A", DiscountPct: 100.5}, "discount.pct"},
		{"negative discount", SupplierInput{Name: "A", DiscountPct: -1}, "discount.pct"},
		{"negative above", SupplierInput{Name: "A", DiscountAbove: -5}, "discount.above"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _, _ := newSvc()
			var ve *domain.ValidationError
			if _, err := s.CreateSupplier(ctx, who(facA, AD), c.in); !errors.As(err, &ve) || ve.Fields[c.field] == "" {
				t.Errorf("want validation error on %s, got %v", c.field, err)
			}
		})
	}
}

func TestSupplierLifecycle(t *testing.T) {
	ctx := context.Background()
	s, f, a := newSvc()
	if _, err := s.CreateSupplier(ctx, who(facA, ST), SupplierInput{Name: "X"}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff must not create: %v", err)
	}
	one, err := s.CreateSupplier(ctx, who(facA, PH), SupplierInput{Name: " PBF Karya ", WhatsApp: "6281211110001", DiscountPct: 3})
	if err != nil || one.Name != "PBF Karya" {
		t.Fatalf("create: %+v %v", one, err)
	}
	if _, err := s.CreateSupplier(ctx, who(facA, AD), SupplierInput{Name: "pbf karya"}); !errors.Is(err, domain.ErrSupplierExists) {
		t.Errorf("duplicate: %v", err)
	}
	// another facility: 404 on every verb
	if _, err := s.UpdateSupplier(ctx, who(facB, AD), one.ID, SupplierInput{Name: "Y"}); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("update foreign: %v", err)
	}
	if err := s.DeleteSupplier(ctx, who(facB, AD), one.ID); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("delete foreign: %v", err)
	}
	if err := s.DeleteSupplier(ctx, who(facA, "nope"), one.ID); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("delete role: %v", err)
	}
	if err := s.DeleteSupplier(ctx, who(facA, PH), one.ID); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("only admin deletes: %v", err)
	}
	if err := s.DeleteSupplier(ctx, who(facA, AD), "not-a-uuid"); !errors.Is(err, domain.ErrSupplierNotFound) {
		t.Errorf("bad id: %v", err)
	}
	f.inUse[one.ID] = true
	if err := s.DeleteSupplier(ctx, who(facA, AD), one.ID); !errors.Is(err, domain.ErrSupplierInUse) {
		t.Errorf("in use: %v", err)
	}
	f.inUse[one.ID] = false
	if err := s.DeleteSupplier(ctx, who(facA, AD), one.ID); err != nil {
		t.Errorf("delete: %v", err)
	}
	want := []string{"supplier.create", "supplier.delete"}
	got := a.Actions()
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("audit %v, want %v", got, want)
	}
}

func TestSupplierPaging(t *testing.T) {
	ctx := context.Background()
	s, _, _ := newSvc()
	for _, n := range []string{"Alpha", "Bravo", "Charlie"} {
		if _, err := s.CreateSupplier(ctx, who(facA, AD), SupplierInput{Name: n}); err != nil {
			t.Fatal(err)
		}
	}
	p, err := s.ListSuppliers(ctx, who(facA, FI), SupplierList{Limit: 2})
	if err != nil || len(p.Suppliers) != 2 || p.Next == "" {
		t.Fatalf("page 1: %+v %v", p, err)
	}
	p2, err := s.ListSuppliers(ctx, who(facA, FI), SupplierList{Limit: 2, Cursor: p.Next})
	if err != nil || len(p2.Suppliers) != 1 || p2.Suppliers[0].Name != "Charlie" || p2.Next != "" {
		t.Fatalf("page 2: %+v %v", p2, err)
	}
	var ve *domain.ValidationError
	if _, err := s.ListSuppliers(ctx, who(facA, FI), SupplierList{Cursor: "zzz"}); !errors.As(err, &ve) {
		t.Errorf("bad cursor: %v", err)
	}
	if _, err := s.ListSuppliers(ctx, who(facA, DR), SupplierList{}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("doctor must not list suppliers: %v", err)
	}
	if got, _ := s.ListSuppliers(ctx, who(facB, AD), SupplierList{}); len(got.Suppliers) != 0 {
		t.Errorf("another facility sees %d", len(got.Suppliers))
	}
}
