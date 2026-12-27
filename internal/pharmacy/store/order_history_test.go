package store_test

import (
	"context"
	"testing"
)

// The order carries its deliveries and delivery problems, oldest first, and only its own.
func TestOrderCarriesReceiptsAndProblems(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	one := func(dst *string, q string, args ...any) {
		t.Helper()
		if err := e.pool.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var sup, prod, po, other string
	one(&sup, `INSERT INTO suppliers (facility_id, name) VALUES ($1, 'PBF Sehat') RETURNING id::text`, e.facA)
	one(&prod, `INSERT INTO products (facility_id, name, strength, grp, unit, price) VALUES ($1, 'Amoxicillin', '125 mg', 'Antibiotic', 'bottle', 28000) RETURNING id::text`, e.facA)
	one(&po, `INSERT INTO purchase_orders (facility_id, number, supplier_id, status) VALUES ($1, 'PO-1', $2, 'partly') RETURNING id::text`, e.facA, sup)
	one(&other, `INSERT INTO purchase_orders (facility_id, number, supplier_id, status) VALUES ($1, 'PO-2', $2, 'partly') RETURNING id::text`, e.facA, sup)
	for _, p := range []string{po, other} {
		if _, err := e.pool.Exec(ctx, `INSERT INTO purchase_order_lines (po_id, facility_id, position, product_id, qty, unit_cost) VALUES ($1, $2, 0, $3, 10, 1000)`, p, e.facA, prod); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO po_receipts (facility_id, po_id, delivery_note, by_user_id, at) VALUES ($1, $2, 'SJ-2', $3, now())`, e.facA, po, e.user)
	exec(`INSERT INTO po_receipts (facility_id, po_id, delivery_note, by_user_id, at) VALUES ($1, $2, 'SJ-1', $3, now() - interval '1 day')`, e.facA, po, e.user)
	exec(`INSERT INTO po_receipts (facility_id, po_id, delivery_note, at) VALUES ($1, $2, 'OTHER', now())`, e.facA, other)
	exec(`INSERT INTO delivery_problems (facility_id, po_id, type, product_id, qty, choice, by_user_id) VALUES ($1, $2, 'short', $3, 4, 'later', $4)`, e.facA, po, prod, e.user)

	exec(`UPDATE purchase_orders SET reply = jsonb_build_object('lines', '[]'::jsonb, 'text', 'ok', 'at', now(), 'by_user_id', $2::text), reply_kind = 'full' WHERE id = $1`, po, e.user)

	got, err := e.st.GetOrder(ctx, e.facA, po)
	if err != nil {
		t.Fatal(err)
	}
	if got.Receipts[0].ByName != "Apoteker" || got.Problems[0].ByName != "Apoteker" || got.Reply == nil || got.Reply.ByUserID != e.user || got.Reply.ByName != "Apoteker" {
		t.Errorf("names: receipt %q problem %q reply %+v", got.Receipts[0].ByName, got.Problems[0].ByName, got.Reply)
	}
	if len(got.Receipts) != 2 || got.Receipts[0].DeliveryNote != "SJ-1" || got.Receipts[1].DeliveryNote != "SJ-2" || got.Receipts[0].ByUserID != e.user {
		t.Errorf("receipts (oldest first, own only): %+v", got.Receipts)
	}
	if len(got.Problems) != 1 || got.Problems[0].Type != "short" || got.Problems[0].Choice != "later" || got.Problems[0].Qty == nil || *got.Problems[0].Qty != 4 {
		t.Errorf("problems: %+v", got.Problems)
	}
	// another facility cannot see the order at all
	if _, err := e.st.GetOrder(ctx, e.facB, po); err == nil {
		t.Error("order of another facility must not be found")
	}
}

// Witnesses are the other pharmacists, nurses and doctors of the facility, not staff, not the caller, not another facility's members.
func TestWitnessesOfTheFacility(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	add := func(email, name, fac, role string) string {
		t.Helper()
		var id string
		if err := e.pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, email, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, fac, role); err != nil {
			t.Fatal(err)
		}
		return id
	}
	nurse := add("n@a.test", "Ns. Dewi", e.facA, "nurse")
	add("s@a.test", "Staf Depan", e.facA, "staff")
	add("o@b.test", "Dokter Lain", e.facB, "doctor")
	ws, err := e.st.Witnesses(ctx, e.facA, e.user)
	if err != nil || len(ws) != 1 || ws[0].ID != nurse || ws[0].Role != "nurse" {
		t.Fatalf("witnesses: %+v %v", ws, err)
	}
}
