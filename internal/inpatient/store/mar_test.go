package store_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/store"
	"github.com/sangmul/medikmu-backend/internal/platform/db"
)

func (f fixture) product(t *testing.T, fac, name string) string {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO products (facility_id, name, grp, unit, price) VALUES ($1, $2, 'Antibiotic', 'vial', 25000) RETURNING id::text`, fac, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f fixture) newOrder(t *testing.T, adm, product string) domain.MedOrder {
	t.Helper()
	days := 5
	o, err := f.st.CreateMedOrder(context.Background(), f.fac, domain.NewMedOrder{AdmissionID: adm, ProductID: product, Name: "Ceftriaxone", Strength: "1 g", Unit: "vial", Route: "iv", Freq: "tid",
		QtyPerDose: 1, StartDate: "2026-12-22", Days: &days, NeedsSecondCheck: true, ByName: "dr. Rina", Now: time.Now()})
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	return o
}

func (f fixture) write(adm, order string, slot time.Time) domain.DoseWrite {
	return domain.DoseWrite{AdmissionID: adm, OrderID: order, Slot: slot, Status: domain.StatusGiven, At: time.Now(), By: "Ns. Wulan", EventText: "Given: Ceftriaxone (14:00)."}
}

func (f fixture) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMedOrderLifecycleAndIsolation(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	adm := f.admit(t, 0)
	prod := f.product(t, f.fac, "Ceftriaxone injection")
	o := f.newOrder(t, adm.ID, prod)
	if o.ID == "" || o.StartDate != "2026-12-22" || o.Days == nil || *o.Days != 5 || !o.NeedsSecondCheck || o.Stopped != nil || o.Held != nil {
		t.Fatalf("order = %+v", o)
	}
	days := 5
	dup := domain.NewMedOrder{AdmissionID: adm.ID, ProductID: prod, Name: "x", Unit: "vial", Route: "iv", Freq: "tid", QtyPerDose: 1, StartDate: "2026-12-22", Days: &days, ByName: "n", Now: time.Now()}
	if _, err := f.st.CreateMedOrder(ctx, f.fac, dup); !errors.Is(err, domain.ErrDuplicateOrder) {
		t.Fatalf("duplicate: %v", err)
	}
	h, err := f.st.HoldMedOrder(ctx, f.fac, adm.ID, o.ID, "", "dr. Rina", "BP 88/50", time.Now())
	if err != nil || h.Held == nil || h.Held.Reason != "BP 88/50" {
		t.Fatalf("hold = %+v err=%v", h, err)
	}
	if got, _ := f.st.MedOrder(ctx, f.fac, adm.ID, o.ID); got.Held == nil || got.Held.By != "dr. Rina" {
		t.Fatalf("held not stored: %+v", got)
	}
	if r, err := f.st.HoldMedOrder(ctx, f.fac, adm.ID, o.ID, "", "dr. Rina", "", time.Now()); err != nil || r.Held != nil {
		t.Fatalf("release = %+v err=%v", r, err)
	}
	// Another facility sees nothing and changes nothing.
	if _, err := f.st.MedOrder(ctx, f.other, adm.ID, o.ID); !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("foreign read: %v", err)
	}
	if _, err := f.st.StopMedOrder(ctx, f.other, adm.ID, o.ID, "", "x", "reason", time.Now()); !errors.Is(err, domain.ErrAdmissionNotFound) {
		t.Fatalf("foreign stop: %v", err)
	}
	if l, _ := f.st.MedOrders(ctx, f.other, adm.ID, true); len(l) != 0 {
		t.Fatalf("foreign list: %v", l)
	}
	s, err := f.st.StopMedOrder(ctx, f.fac, adm.ID, o.ID, "", "dr. Rina", "Course changed to oral", time.Now())
	if err != nil || s.Stopped == nil || s.Stopped.Reason != "Course changed to oral" {
		t.Fatalf("stop = %+v err=%v", s, err)
	}
	if _, err := f.st.StopMedOrder(ctx, f.fac, adm.ID, o.ID, "", "dr. Rina", "again please", time.Now()); !errors.Is(err, domain.ErrOrderAlreadyStop) {
		t.Fatalf("second stop: %v", err)
	}
	if _, err := f.st.HoldMedOrder(ctx, f.fac, adm.ID, o.ID, "", "dr. Rina", "no way", time.Now()); !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("hold a stopped order: %v", err)
	}
	if l, _ := f.st.MedOrders(ctx, f.fac, adm.ID, false); len(l) != 0 {
		t.Fatalf("stopped order listed: %v", l)
	}
	if l, _ := f.st.MedOrders(ctx, f.fac, adm.ID, true); len(l) != 1 {
		t.Fatalf("include stopped: %v", l)
	}
	// A new order for the same medicine is allowed once the old one is stopped; the database holds one live order per medicine and stay.
	f.newOrder(t, adm.ID, prod)
	if _, err := f.pool.Exec(ctx, `UPDATE admissions SET status = 'discharged', discharged_at = now() WHERE id = $1`, adm.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateMedOrder(ctx, f.fac, domain.NewMedOrder{AdmissionID: adm.ID, ProductID: f.product(t, f.fac, "Other"), Name: "x", Unit: "vial", Route: "iv", Freq: "qd", QtyPerDose: 1,
		StartDate: "2026-12-22", ByName: "n", Now: time.Now()}); !errors.Is(err, domain.ErrNotAdmitted) {
		t.Fatalf("order on a discharged stay: %v", err)
	}
	var events int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM admission_events WHERE admission_id = $1 AND text LIKE 'Medicine %'`, adm.ID).Scan(&events); err != nil || events != 5 {
		t.Fatalf("timeline events = %d err=%v", events, err)
	}
}

func TestGiveDoseIsAtomicAndUnique(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	adm := f.admit(t, 0)
	o := f.newOrder(t, adm.ID, f.product(t, f.fac, "Ceftriaxone injection"))
	slot := time.Date(2026, 12, 22, 7, 0, 0, 0, time.UTC)
	ok := func(context.Context, domain.MedOrder, string) (domain.DoseGiven, error) {
		return domain.DoseGiven{Qty: 1, Allocations: []domain.DoseAlloc{{BatchID: f.batch(t, o.ProductID), BatchNo: "CX-2409", Expiry: "2027-09-30", Qty: 1}}}, nil
	}
	// A hook that fails after writing inside the transaction leaves nothing behind.
	boom := errors.New("billing down")
	if _, err := f.st.GiveDose(ctx, f.fac, f.write(adm.ID, o.ID, slot), func(ctx context.Context, _ domain.MedOrder, _ string) (domain.DoseGiven, error) {
		tx, has := db.TxFrom(ctx)
		if !has {
			t.Error("the hook's context carries no transaction")
			return domain.DoseGiven{}, boom
		}
		if _, err := tx.Exec(ctx, `INSERT INTO admission_events (facility_id, admission_id, by_name, text) VALUES ($1, $2, 'x', 'side effect')`, f.fac, adm.ID); err != nil {
			t.Error(err)
		}
		return domain.DoseGiven{}, boom
	}); !errors.Is(err, boom) {
		t.Fatalf("failing hook: %v", err)
	}
	if f.count(t, "doses") != 0 || f.count(t, "dose_allocations") != 0 {
		t.Fatal("a failed dose left rows")
	}
	var side int
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM admission_events WHERE text = 'side effect'`).Scan(&side)
	if side != 0 {
		t.Fatal("a write made by the hook survived the rollback")
	}
	d, err := f.st.GiveDose(ctx, f.fac, f.write(adm.ID, o.ID, slot), ok)
	if err != nil || d.Status != "given" || d.Qty != 1 || len(d.Allocations) != 1 || d.By != "Ns. Wulan" {
		t.Fatalf("dose = %+v err=%v", d, err)
	}
	called := false
	if _, err := f.st.GiveDose(ctx, f.fac, f.write(adm.ID, o.ID, slot), func(context.Context, domain.MedOrder, string) (domain.DoseGiven, error) {
		called = true
		return domain.DoseGiven{}, nil
	}); !errors.Is(err, domain.ErrDoseRecorded) || called {
		t.Fatalf("second dose for the slot: %v (hook called: %v)", err, called)
	}
	if _, err := f.st.RecordNotGiven(ctx, f.fac, f.write(adm.ID, o.ID, slot)); !errors.Is(err, domain.ErrDoseRecorded) {
		t.Fatalf("not-given on a recorded slot: %v", err)
	}
	got, found, err := f.st.GetDose(ctx, f.fac, o.ID, slot)
	if err != nil || !found || got.ID != d.ID || len(got.Allocations) != 1 || got.Allocations[0].BatchNo != "CX-2409" {
		t.Fatalf("get dose = %+v found=%v err=%v", got, found, err)
	}
	if _, found, _ := f.st.GetDose(ctx, f.other, o.ID, slot); found {
		t.Fatal("another facility read the dose")
	}
	if _, err := f.st.GiveDose(ctx, f.other, f.write(adm.ID, o.ID, slot.Add(time.Hour)), ok); !errors.Is(err, domain.ErrAdmissionNotFound) {
		t.Fatalf("foreign give: %v", err)
	}
	held := f.write(adm.ID, o.ID, slot.Add(8*time.Hour))
	held.Status, held.Note = domain.StatusHeld, "BP 92/60, doctor told"
	if h, err := f.st.RecordNotGiven(ctx, f.fac, held); err != nil || h.Status != "held" || h.Note != "BP 92/60, doctor told" || h.Qty != 0 {
		t.Fatalf("not given = %+v err=%v", h, err)
	}
	doses, err := f.st.Doses(ctx, f.fac, adm.ID, slot.Add(-time.Hour), slot.Add(24*time.Hour))
	if err != nil || len(doses) != 2 || doses[0].ID != d.ID {
		t.Fatalf("doses = %+v err=%v", doses, err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE admissions SET status = 'discharged', discharged_at = now() WHERE id = $1`, adm.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.GiveDose(ctx, f.fac, f.write(adm.ID, o.ID, slot.Add(16*time.Hour)), ok); !errors.Is(err, domain.ErrNotAdmitted) {
		t.Fatalf("dose on a discharged stay: %v", err)
	}
}

func (f fixture) batch(t *testing.T, product string) string {
	t.Helper()
	var id string
	err := f.pool.QueryRow(context.Background(), `INSERT INTO batches (facility_id, product_id, batch_no, expiry, qty) VALUES ($1, $2, 'CX-2409', '2027-09-30', 10)
		ON CONFLICT (facility_id, product_id, lower(batch_no)) DO UPDATE SET qty = batches.qty RETURNING id::text`, f.fac, product).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Two nurses record the same slot at once: one dose, the other gets dose_already_recorded, and the stock hook ran once.
func TestConcurrentDosesOnOneSlot(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	adm := f.admit(t, 0)
	o := f.newOrder(t, adm.ID, f.product(t, f.fac, "Ceftriaxone injection"))
	batch := f.batch(t, o.ProductID)
	slot := time.Date(2026, 12, 22, 7, 0, 0, 0, time.UTC)
	var hooks atomic.Int32
	const n = 6
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = f.st.GiveDose(ctx, f.fac, f.write(adm.ID, o.ID, slot), func(context.Context, domain.MedOrder, string) (domain.DoseGiven, error) {
				hooks.Add(1)
				time.Sleep(50 * time.Millisecond)
				return domain.DoseGiven{Qty: 1, Allocations: []domain.DoseAlloc{{BatchID: batch, BatchNo: "CX-2409", Expiry: "2027-09-30", Qty: 1}}}, nil
			})
		}()
	}
	close(start)
	wg.Wait()
	okN, dup := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			okN++
		case errors.Is(err, domain.ErrDoseRecorded):
			dup++
		default:
			t.Errorf("unexpected: %v", err)
		}
	}
	if okN != 1 || dup != n-1 || hooks.Load() != 1 || f.count(t, "doses") != 1 || f.count(t, "dose_allocations") != 1 {
		t.Fatalf("ok=%d dup=%d hooks=%d doses=%d", okN, dup, hooks.Load(), f.count(t, "doses"))
	}
}

// A pool smaller than the number of racers must not deadlock: the dose transaction holds one connection and its hook must not need a second.
func TestParallelDosesDoNotDeadlockASmallPool(t *testing.T) {
	f := newFixture(t, 4)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg := f.pool.Config()
	cfg.MaxConns = 2
	small, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	st := store.New(small)
	var adms []domain.Admission
	for i := range 3 {
		adms = append(adms, f.admit(t, i))
	}
	type target struct{ adm, order, batch string }
	var targets []target
	for i, a := range adms {
		o := f.newOrder(t, a.ID, f.product(t, f.fac, []string{"Drug A", "Drug B", "Drug C"}[i]))
		targets = append(targets, target{a.ID, o.ID, f.batch(t, o.ProductID)})
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, 24)
	for i := range 24 {
		tg := targets[i%3]
		slot := time.Date(2026, 12, 22, 7+i%3, 0, 0, 0, time.UTC) // three distinct slots, each raced by several callers
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := st.GiveDose(ctx, f.fac, f.write(tg.adm, tg.order, slot), func(ctx context.Context, _ domain.MedOrder, _ string) (domain.DoseGiven, error) {
				tx, _ := db.TxFrom(ctx)
				if _, err := tx.Exec(ctx, `SELECT 1`); err != nil { // the hook uses the transaction, never the pool
					return domain.DoseGiven{}, err
				}
				return domain.DoseGiven{Qty: 1, Allocations: []domain.DoseAlloc{{BatchID: tg.batch, BatchNo: "CX-2409", Expiry: "2027-09-30", Qty: 1}}}, nil
			})
			if err != nil && !errors.Is(err, domain.ErrDoseRecorded) {
				errs <- err
			}
			if _, err := st.Due(ctx, f.fac, "", slot.Add(-time.Hour), slot.Add(time.Hour)); err != nil {
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("unexpected: %v", err)
	}
	if n := f.count(t, "doses"); n != 3 {
		t.Fatalf("doses = %d, want 3 (one per slot)", n)
	}
}

func TestDueListsRunningOrdersByBed(t *testing.T) {
	f := newFixture(t, 3)
	ctx := context.Background()
	a1, a2 := f.admit(t, 1), f.admit(t, 0) // beds A-02 and A-01
	pa, pb := f.product(t, f.fac, "Zinc"), f.product(t, f.fac, "Amoxi")
	o1 := f.newOrder(t, a1.ID, pa)
	o2 := f.newOrder(t, a2.ID, pb)
	o3 := f.newOrder(t, a2.ID, f.product(t, f.fac, "Bromhexine"))
	if _, err := f.st.StopMedOrder(ctx, f.fac, a2.ID, o3.ID, "", "dr", "not needed", time.Now()); err != nil {
		t.Fatal(err)
	}
	slot := time.Date(2026, 12, 22, 7, 0, 0, 0, time.UTC)
	if _, err := f.st.RecordNotGiven(ctx, f.fac, domain.DoseWrite{AdmissionID: a1.ID, OrderID: o1.ID, Slot: slot, Status: domain.StatusHeld, At: time.Now(), By: "Ns", Note: "BP low", EventText: "Not given."}); err != nil {
		t.Fatal(err)
	}
	rows, err := f.st.Due(ctx, f.fac, "", slot.Add(-time.Hour), slot.Add(time.Hour))
	if err != nil || len(rows) != 2 || rows[0].Admission.Bed != "A-01" || rows[0].Order.ID != o2.ID || rows[1].Order.ID != o1.ID || len(rows[1].Doses) != 1 || len(rows[0].Doses) != 0 {
		t.Fatalf("due = %+v err=%v", rows, err)
	}
	if rows, _ := f.st.Due(ctx, f.fac, "B", slot.Add(-time.Hour), slot.Add(time.Hour)); len(rows) != 0 {
		t.Fatalf("ward B = %d", len(rows))
	}
	if rows, _ := f.st.Due(ctx, f.other, "", slot.Add(-time.Hour), slot.Add(time.Hour)); len(rows) != 0 {
		t.Fatalf("another facility sees %d orders", len(rows))
	}
	if _, err := f.pool.Exec(ctx, `UPDATE admissions SET status = 'discharged', discharged_at = now() WHERE id = $1`, a1.ID); err != nil {
		t.Fatal(err)
	}
	if rows, _ := f.st.Due(ctx, f.fac, "", slot.Add(-time.Hour), slot.Add(time.Hour)); len(rows) != 1 {
		t.Fatalf("a discharged stay stays on the board: %d", len(rows))
	}
}
