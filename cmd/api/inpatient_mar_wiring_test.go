package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	billingdomain "github.com/sangmul/medikmu-backend/internal/billing/domain"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	billingstore "github.com/sangmul/medikmu-backend/internal/billing/store"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	facilitiesstore "github.com/sangmul/medikmu-backend/internal/facilities/store"
	inpatientdomain "github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	inpatienthttp "github.com/sangmul/medikmu-backend/internal/inpatient/http"
	inpatientservice "github.com/sangmul/medikmu-backend/internal/inpatient/service"
	inpatientstore "github.com/sangmul/medikmu-backend/internal/inpatient/store"
	pharmacyservice "github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	pharmacystore "github.com/sangmul/medikmu-backend/internal/pharmacy/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// failingCharge books the charge for real inside the dose transaction and then fails, like a billing error late in the unit of work.
type failingCharge struct {
	inpatientDoseBilling
	fail *bool
}

func (f failingCharge) Charge(ctx context.Context, a inpatientdomain.Actor, b inpatientdomain.BillRef, l inpatientdomain.ChargeLine) (string, error) {
	id, err := f.inpatientDoseBilling.Charge(ctx, a, b, l)
	if err == nil && *f.fail {
		return "", fmt.Errorf("billing exploded")
	}
	return id, err
}

// buildMar wires the real inpatient, pharmacy, billing and facilities modules on pool. The clock is 2026-12-22 10:00 in Jakarta.
func buildMar(pool *pgxpool.Pool, principals map[string]authctx.Principal, failCharge *bool) http.Handler {
	au := audit.NewPostgres(pool)
	facSvc := facilitiesservice.New(facilitiesstore.New(pool), au)
	billSvc := billingservice.New(billingstore.New(pool), nil, nil, nil, au)
	phSvc := pharmacyservice.New(pharmacystore.New(pool), au)
	st := inpatientstore.New(pool)
	now := time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC)
	var doseBilling inpatientdomain.DoseBilling = inpatientDoseBilling{billSvc}
	if failCharge != nil {
		doseBilling = failingCharge{inpatientDoseBilling{billSvc}, failCharge}
	}
	svc := inpatientservice.New(st, inpatientFacilities{facSvc}, au, inpatientservice.WithOccupants(st),
		inpatientservice.WithAdmissions(st, inpatientStaff{facSvc}, noPatients{}), inpatientservice.WithBilling(inpatientBilling{billSvc}),
		inpatientservice.WithMedication(st, inpatientPharmacy{phSvc}, doseBilling), inpatientservice.WithClock(func() time.Time { return now }))
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	return httpx.NewRouter(config.Config{}, inpatienthttp.New(svc, verify, inpatienthttp.WithAdmissions(svc, nil), inpatienthttp.WithMedication(svc)).Mount)
}

// noPatients: the ward tests admit walk-in patients, so no registered patient is ever read.
type noPatients struct{}

func (noPatients) Snapshot(context.Context, string, string, string, string) (inpatientdomain.Snapshot, error) {
	return inpatientdomain.Snapshot{}, inpatientdomain.ErrPatientNotFound
}

type marWorld struct {
	t          *testing.T
	pool       *pgxpool.Pool
	principals map[string]authctx.Principal
	fac, fac2  string
	users      map[string]string
	adm        string
	admNumber  string
	cef, morph string
}

func (w *marWorld) one(q string, args ...any) string {
	w.t.Helper()
	var s string
	if err := w.pool.QueryRow(context.Background(), q, args...).Scan(&s); err != nil {
		w.t.Fatalf("%s: %v", q, err)
	}
	return s
}

func (w *marWorld) exec(q string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(context.Background(), q, args...); err != nil {
		w.t.Fatalf("%s: %v", q, err)
	}
}

func (w *marWorld) count(q string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		w.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (w *marWorld) person(token, fac, role string) string {
	id := w.one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, token+"@x.test", "Nama "+token)
	w.exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, fac, role)
	w.principals[token] = authctx.Principal{UserID: id, FacilityID: fac, Role: role}
	w.users[token] = id
	return id
}

func (w *marWorld) batch(product, no, expiry string, qty int, cost int64) string {
	return w.one(`INSERT INTO batches (facility_id, product_id, batch_no, expiry, qty, unit_cost) VALUES ($1, $2, $3, $4::date, $5, $6) RETURNING id::text`, w.fac, product, no, expiry, qty, cost)
}

func (w *marWorld) stock(batch string) int {
	return w.count(`SELECT qty FROM batches WHERE id = $1`, batch)
}

func newMarWorld(t *testing.T) *marWorld {
	pool := testPool(t)
	w := &marWorld{t: t, pool: pool, principals: map[string]authctx.Principal{}, users: map[string]string{}}
	w.fac = w.one(`INSERT INTO facilities (name, kind) VALUES ('Klinik', 'clinic') RETURNING id::text`)
	w.fac2 = w.one(`INSERT INTO facilities (name, kind) VALUES ('Klinik Lain', 'clinic') RETURNING id::text`)
	doc := w.person("doctor", w.fac, "doctor")
	w.person("nurse", w.fac, "nurse")
	w.person("checker", w.fac, "nurse")
	w.person("nurse2", w.fac, "nurse")
	w.person("admin", w.fac, "admin")
	w.person("staff", w.fac, "staff")
	w.person("other-nurse", w.fac2, "nurse")
	w.exec(`INSERT INTO inpatient_settings (facility_id, inpatient_enabled, on_duty_doctor_confirmed, bed_count) VALUES ($1, true, true, 4)`, w.fac)
	for i := range 4 {
		w.exec(`INSERT INTO beds (facility_id, name, ward, ordinal) VALUES ($1, $2, 'A', $3)`, w.fac, fmt.Sprintf("A-%02d", i+1), i)
	}
	w.cef = w.one(`INSERT INTO products (facility_id, name, strength, grp, unit, price) VALUES ($1, 'Ceftriaxone injection', '1 g', 'Cephalosporin', 'vial', 25000) RETURNING id::text`, w.fac)
	w.morph = w.one(`INSERT INTO products (facility_id, name, strength, grp, unit, price, rx_only, controlled, controlled_kind) VALUES ($1, 'Morphine', '10 mg', 'Opioid', 'tablet', 0, true, true, 'narcotic') RETURNING id::text`, w.fac)
	// A stay of a walk-in patient, admitted through the module's own store like the admission endpoint does.
	st := inpatientstore.New(pool)
	bed := w.one(`SELECT id::text FROM beds WHERE facility_id = $1 AND name = 'A-03'`, w.fac)
	a, err := st.Admit(context.Background(), w.fac, inpatientdomain.AdmitRecord{Snapshot: inpatientdomain.Snapshot{Name: "Aisyah Putri", Age: "4 years", Sex: "F"}, Source: inpatientdomain.SourceDirect,
		Diagnosis: "Dengue fever", DoctorID: doc, DoctorName: "Nama doctor", BedID: bed, ByName: "Nama nurse", Year: 2026, MaxActive: 4, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	w.adm, w.admNumber = a.ID, a.Number
	return w
}

type marCall struct {
	srv http.Handler
	w   *marWorld
}

func (c marCall) do(method, path, token string, body any, headers ...string) (int, map[string]any) {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	c.srv.ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m
}

func errCode(m map[string]any) string {
	e, _ := m["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func utc(hm string) string {
	t, _ := time.ParseInLocation("2006-01-02 15:04", "2026-12-22 "+hm, time.FixedZone("WIB", 7*3600))
	return t.UTC().Format(time.RFC3339)
}

// TestWardMedicationEndToEnd runs the real modules: FEFO stock, the dose, its event and the bill line commit together or not at all.
func TestWardMedicationEndToEnd(t *testing.T) {
	w := newMarWorld(t)
	fail := false
	c := marCall{buildMar(w.pool, w.principals, &fail), w}
	base := "/api/v1/inpatient/admissions/" + w.adm
	b1 := w.batch(w.cef, "CX-2409", "2027-03-31", 1, 21000) // earlier expiry: first out
	b2 := w.batch(w.cef, "CX-2501", "2028-03-31", 4, 22000)
	w.exec(`UPDATE admissions SET bpjs = true WHERE id = $1`, w.adm)

	// Only a doctor orders.
	order := map[string]any{"product_id": w.cef, "route": "iv", "freq": "tid", "qty_per_dose": 1, "note": "after food", "days": 5}
	for _, tok := range []string{"nurse", "admin", "staff", "other-nurse"} {
		if code, _ := c.do("POST", base+"/medication-orders", tok, order); code != 403 && code != 404 {
			t.Fatalf("%s ordering: %d", tok, code)
		}
	}
	code, o := c.do("POST", base+"/medication-orders", "doctor", order)
	if code != 201 || o["name"] != "Ceftriaxone injection" || o["needs_second_check"] != true || o["day_of_course"].(float64) != 1 || o["running"] != true || fmt.Sprint(o["times"]) != "[06:00 14:00 22:00]" {
		t.Fatalf("order: %d %v", code, o)
	}
	oid := o["id"].(string)
	if code, m := c.do("POST", base+"/medication-orders", "doctor", order); code != 409 || errCode(m) != "duplicate_order" {
		t.Fatalf("duplicate: %d %v", code, m)
	}
	if code, m := c.do("POST", base+"/medication-orders", "doctor", map[string]any{"product_id": "0192b000-0000-7000-8000-0000000000ff", "route": "iv", "freq": "tid", "qty_per_dose": 1}); code != 422 || errCode(m) != "product_not_found" {
		t.Fatalf("unknown product: %d %v", code, m)
	}

	give := func(token, slot, checker string) (int, map[string]any) {
		checks := map[string]any{"id_checked": true, "allergy_checked": true, "note": "Given slowly over 5 min"}
		if checker != "" {
			checks["checker_user_id"] = checker
		}
		return c.do("POST", base+"/doses", token, map[string]any{"order_id": oid, "slot": utc(slot), "checks": checks})
	}
	if code, m := give("nurse", "14:00", ""); code != 422 || errCode(m) != "second_check_required" {
		t.Fatalf("no checker: %d %v", code, m)
	}
	if code, m := give("nurse", "14:00", w.users["nurse"]); code != 422 || errCode(m) != "checker_same_as_giver" {
		t.Fatalf("same checker: %d %v", code, m)
	}
	if code, m := give("nurse", "14:00", w.users["staff"]); code != 422 || errCode(m) != "witness_invalid" {
		t.Fatalf("staff as checker: %d %v", code, m)
	}
	if w.stock(b1) != 1 || w.count(`SELECT count(*) FROM doses`) != 0 {
		t.Fatal("a refused dose changed something")
	}
	code, d := give("nurse", "14:00", w.users["checker"])
	if code != 201 {
		t.Fatalf("give: %d %v", code, d)
	}
	dose := d["dose"].(map[string]any)
	allocs := dose["allocations"].([]any)
	if dose["status"] != "given" || dose["slot"] != utc("14:00") || dose["qty"].(float64) != 1 || len(allocs) != 1 || allocs[0].(map[string]any)["batch_id"] != b1 ||
		allocs[0].(map[string]any)["unit_cost"].(float64) != 21000 || dose["bill_line_id"] == nil || dose["checker"] == nil {
		t.Fatalf("dose = %v", dose)
	}
	if w.stock(b1) != 0 || w.stock(b2) != 4 {
		t.Fatalf("stock b1=%d b2=%d", w.stock(b1), w.stock(b2))
	}
	if n := w.count(`SELECT count(*) FROM stock_movements WHERE type = 'dispense' AND qty = -1 AND ref = $1 AND reason = 'Ward dose: Given slowly over 5 min' AND batch_id = $2`, w.admNumber, b1); n != 1 {
		t.Fatalf("dispense movement rows = %d", n)
	}
	if n := w.count(`SELECT count(*) FROM bill_lines l JOIN bills b ON b.id = l.bill_id WHERE b.visit_id = $1 AND l.id::text = $2 AND l.kind = 'medicine' AND l.amount = 25000 AND l.covered AND l.source_module = 'inpatient'`, w.adm, dose["bill_line_id"]); n != 1 {
		t.Fatalf("bill line rows = %d", n)
	}
	if n := w.count(`SELECT count(*) FROM admission_events WHERE admission_id = $1 AND text = 'Given: Ceftriaxone injection (14:00).'`, w.adm); n != 1 {
		t.Fatalf("timeline rows = %d", n)
	}
	if code, m := give("nurse2", "14:00", w.users["checker"]); code != 409 || errCode(m) != "dose_already_recorded" {
		t.Fatalf("repeat: %d %v", code, m)
	}

	// A billing failure after the stock was taken and the line written leaves no dose, no movement and no line.
	fail = true
	movements, lines, doses := w.count(`SELECT count(*) FROM stock_movements`), w.count(`SELECT count(*) FROM bill_lines`), w.count(`SELECT count(*) FROM doses`)
	if code, m := give("nurse", "22:00", w.users["checker"]); code != 500 {
		t.Fatalf("billing failure: %d %v", code, m)
	}
	fail = false
	if w.stock(b2) != 4 || w.count(`SELECT count(*) FROM stock_movements`) != movements || w.count(`SELECT count(*) FROM bill_lines`) != lines || w.count(`SELECT count(*) FROM doses`) != doses ||
		w.count(`SELECT count(*) FROM dose_allocations`) != 1 || w.count(`SELECT count(*) FROM admission_events WHERE text LIKE 'Given:%'`) != 1 {
		t.Fatal("a failed charge left stock, movement, line, dose or event behind")
	}

	// A shortage changes nothing either: ask for more than the shelf holds.
	big := w.one(`INSERT INTO products (facility_id, name, strength, grp, unit, price) VALUES ($1, 'Gentamicin', '80 mg', 'Aminoglycoside', 'vial', 10000) RETURNING id::text`, w.fac)
	bb := w.batch(big, "GT-1", "2028-01-31", 2, 5000)
	expired := w.batch(big, "GT-OLD", "2020-01-31", 50, 5000) // expired and quarantined stock does not count
	quar := w.batch(big, "GT-Q", "2028-06-30", 50, 5000)
	w.exec(`UPDATE batches SET quarantine_reason = 'recall', quarantined_at = now() WHERE id = $1`, quar)
	_ = expired
	code, bo := c.do("POST", base+"/medication-orders", "doctor", map[string]any{"product_id": big, "route": "by_mouth", "freq": "qd", "qty_per_dose": 3})
	if code != 201 || bo["needs_second_check"] != false {
		t.Fatalf("order: %d %v", code, bo)
	}
	code, m := c.do("POST", base+"/doses", "nurse", map[string]any{"order_id": bo["id"], "slot": utc("08:00"), "checks": map[string]any{"id_checked": true, "allergy_checked": true}})
	det, _ := m["error"].(map[string]any)["details"].(map[string]any)
	if code != 409 || errCode(m) != "insufficient_stock" || det["have"].(float64) != 2 || det["unit"] != "vial" {
		t.Fatalf("shortage: %d %v", code, m)
	}
	if w.stock(bb) != 2 || w.count(`SELECT count(*) FROM doses`) != doses || w.count(`SELECT count(*) FROM bill_lines`) != lines {
		t.Fatal("a shortage changed something")
	}

	// A paid bill refuses the dose and takes no stock.
	w.exec(`UPDATE bills SET status = 'paid', paid_at = now() WHERE visit_id = $1`, w.adm)
	if code, m := give("nurse", "22:00", w.users["checker"]); code != 409 || errCode(m) != "bill_closed" {
		t.Fatalf("paid bill: %d %v", code, m)
	}
	if w.stock(b2) != 4 || w.count(`SELECT count(*) FROM doses`) != doses {
		t.Fatal("a dose was given on a paid bill")
	}
	w.exec(`UPDATE bills SET status = 'open', paid_at = NULL WHERE visit_id = $1`, w.adm)

	// A controlled drug books the checker as the witness of the movement; the price is 0 so no bill line is written.
	code, mo := c.do("POST", base+"/medication-orders", "doctor", map[string]any{"product_id": w.morph, "route": "by_mouth", "freq": "qd", "qty_per_dose": 1})
	if code != 201 || mo["needs_second_check"] != true {
		t.Fatalf("controlled order: %d %v", code, mo)
	}
	mb := w.batch(w.morph, "MO-1", "2028-01-31", 5, 8000)
	mg := map[string]any{"order_id": mo["id"], "slot": utc("08:00"), "checks": map[string]any{"id_checked": true, "allergy_checked": true, "checker_user_id": w.users["checker"]}}
	if code, m := c.do("POST", base+"/doses", "nurse", mg); code != 201 || m["dose"].(map[string]any)["bill_line_id"] != nil {
		t.Fatalf("controlled dose: %d %v", code, m)
	}
	if n := w.count(`SELECT count(*) FROM stock_movements WHERE batch_id = $1 AND witness_user_id = $2`, mb, w.users["checker"]); n != 1 {
		t.Fatalf("witnessed movements = %d", n)
	}

	// Not given: the slot is recorded, nothing moves.
	stockBefore, linesBefore := w.stock(b2), w.count(`SELECT count(*) FROM bill_lines`)
	code, ng := c.do("POST", base+"/doses/not-given", "nurse", map[string]any{"order_id": oid, "slot": utc("06:00"), "reason": "BP 92/60, doctor told"})
	if code != 201 || ng["dose"].(map[string]any)["status"] != "held" || ng["dose"].(map[string]any)["note"] != "BP 92/60, doctor told" || w.stock(b2) != stockBefore || w.count(`SELECT count(*) FROM bill_lines`) != linesBefore {
		t.Fatalf("not given: %d %v", code, ng)
	}

	// The day view and the ward board.
	code, list := c.do("GET", base+"/medication-orders?date=2026-12-22", "nurse", nil)
	if code != 200 {
		t.Fatalf("list: %d %v", code, list)
	}
	var cefRow map[string]any
	for _, r := range list["data"].([]any) {
		if r.(map[string]any)["id"] == oid {
			cefRow = r.(map[string]any)
		}
	}
	slots := cefRow["slots"].([]any)
	if len(slots) != 3 || slots[0].(map[string]any)["state"] != "held" || slots[1].(map[string]any)["state"] != "given" || slots[2].(map[string]any)["state"] != "later" ||
		slots[1].(map[string]any)["local"] != "2026-12-22 14:00" {
		t.Fatalf("slots = %v", slots)
	}
	code, due := c.do("GET", "/api/v1/inpatient/medicines-due?shift=afternoon&ward=A", "nurse", nil)
	rows, _ := due["data"].([]any)
	if code != 200 || len(rows) != 1 || rows[0].(map[string]any)["admission"].(map[string]any)["bed"] != "A-03" || rows[0].(map[string]any)["slots"].([]any)[0].(map[string]any)["state"] != "given" {
		t.Fatalf("due: %d %v", code, due)
	}
	if code, _ := c.do("GET", "/api/v1/inpatient/medicines-due", "staff", nil); code != 403 {
		t.Fatalf("staff board: %d", code)
	}
	if code, _ := c.do("GET", base+"/medication-orders", "other-nurse", nil); code != 404 && code != 403 {
		t.Fatalf("another facility's nurse reads the record: %d", code)
	}
	if code, m := c.do("GET", "/api/v1/inpatient/medicines-due", "other-nurse", nil); code != 200 || len(m["data"].([]any)) != 0 {
		t.Fatalf("another facility's board: %d %v", code, m)
	}

	// Hold, stop, and the audit trail.
	if code, h := c.do("POST", base+"/medication-orders/"+oid+"/hold", "doctor", map[string]any{"reason": "BP 88/50, hold antihypertensive"}); code != 200 || h["held"] == nil {
		t.Fatalf("hold: %d %v", code, h)
	}
	if code, m := give("nurse", "22:00", w.users["checker"]); code != 409 || errCode(m) != "order_held" {
		t.Fatalf("dose on a held order: %d %v", code, m)
	}
	if code, h := c.do("POST", base+"/medication-orders/"+oid+"/hold", "doctor", map[string]any{"reason": nil}); code != 200 || h["held"] != nil {
		t.Fatalf("release: %d %v", code, h)
	}
	if code, s := c.do("POST", base+"/medication-orders/"+oid+"/stop", "doctor", map[string]any{"reason": "Course changed to oral"}); code != 200 || s["stopped"] == nil || s["running"] != false {
		t.Fatalf("stop: %d %v", code, s)
	}
	if code, m := give("nurse", "22:00", w.users["checker"]); code != 409 || errCode(m) != "order_stopped" {
		t.Fatalf("dose on a stopped order: %d %v", code, m)
	}
	for action, want := range map[string]int{"inpatient.medication_order": 3, "inpatient.dose.given": 2, "inpatient.dose.not_given": 1, "inpatient.medication_hold": 1,
		"inpatient.medication_release": 1, "inpatient.medication_stop": 1, "inpatient.medicines_due": 1} {
		if n := w.count(`SELECT count(*) FROM audit_logs WHERE action = $1 AND facility_id = $2`, action, w.fac); n < want {
			t.Errorf("audit %s: %d rows, want at least %d", action, n, want)
		}
	}
	if n := w.count(`SELECT count(*) FROM audit_logs WHERE action = 'inpatient.dose.given' AND metadata::text ~* '(Given slowly|Ceftriaxone|BP 9)'`); n != 0 {
		t.Fatalf("medical text in an audit row: %d", n)
	}
	var _ = billingdomain.StatusPaid
}

// With a pool of two connections the dose transaction must never wait for a second one while it holds the first: many nurses racing on
// many slots and on the same slots all finish, with exactly one dose per slot.
func TestWardDosesOnATwoConnectionPool(t *testing.T) {
	w := newMarWorld(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cfg := w.pool.Config()
	cfg.MaxConns = 2
	small, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	c := marCall{buildMar(small, w.principals, nil), w}
	base := "/api/v1/inpatient/admissions/" + w.adm
	b := w.batch(w.cef, "CX-1", "2029-03-31", 100, 21000)
	code, o := c.do("POST", base+"/medication-orders", "doctor", map[string]any{"product_id": w.cef, "route": "by_mouth", "freq": "qid", "qty_per_dose": 1})
	if code != 201 {
		t.Fatalf("order: %d %v", code, o)
	}
	slots := []string{"00:00", "06:00", "12:00", "18:00"}
	results := make([]int, 12)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			tok := []string{"nurse", "nurse2"}[i%2]
			results[i], _ = c.do("POST", base+"/doses", tok, map[string]any{"order_id": o["id"], "slot": utc(slots[i%4]),
				"checks": map[string]any{"id_checked": true, "allergy_checked": true}})
			c.do("GET", "/api/v1/inpatient/medicines-due", tok, nil)
		}()
	}
	close(start)
	wg.Wait()
	created, dup := 0, 0
	for _, r := range results {
		switch r {
		case 201:
			created++
		case 409:
			dup++
		default:
			t.Errorf("unexpected status %d", r)
		}
	}
	if created != 4 || dup != 8 || w.count(`SELECT count(*) FROM doses`) != 4 || w.stock(b) != 96 || w.count(`SELECT count(*) FROM stock_movements WHERE type = 'dispense'`) != 4 ||
		w.count(`SELECT count(*) FROM bill_lines WHERE source_module = 'inpatient'`) != 4 {
		t.Fatalf("created=%d dup=%d doses=%d stock=%d", created, dup, w.count(`SELECT count(*) FROM doses`), w.stock(b))
	}
}
