package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	authstore "github.com/sangmul/medikmu-backend/internal/auth/store"
	facilitiesdomain "github.com/sangmul/medikmu-backend/internal/facilities/domain"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	facilitiesstore "github.com/sangmul/medikmu-backend/internal/facilities/store"
	notificationsservice "github.com/sangmul/medikmu-backend/internal/notifications/service"
	notificationsstore "github.com/sangmul/medikmu-backend/internal/notifications/store"
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	pharmacyservice "github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	pharmacystore "github.com/sangmul/medikmu-backend/internal/pharmacy/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	rxhttp "github.com/sangmul/medikmu-backend/internal/prescriptions/http"
)

// TestPharmacyHandoffEndToEnd wires the hand-off as main does: the directory and the cross-facility queue on Postgres,
// the pharmacist_required switch read from the real facilities service, the return notice delivered through the real
// notifications service. A clinic sends to an in-house pharmacy that opted in through its settings; a third pharmacy
// sees nothing; the pharmacy verifies, returns, the doctor corrects and resends, and the pharmacy hands the medicine over.
func TestPharmacyHandoffEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)

	authSvc, err := authservice.New(authstore.New(pool), authservice.Config{JWTSecret: []byte("test-secret-test-secret-test-secret-123"), AccessTTL: time.Hour, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := authSvc.Register(ctx, authservice.RegisterInput{Email: "anindya@a.test", Password: "correct-horse", FullName: "dr. Anindya Prameswari, Sp.A"})
	if err != nil {
		t.Fatal(err)
	}
	docAuth, _ := authSvc.VerifyAccessToken(pair.AccessToken)
	docID := docAuth.UserID

	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	facSvc := facilitiesservice.New(facilitiesstore.New(pool), au)
	notifSvc := notificationsservice.New(notificationsstore.New(pool))
	stack := newClinicalStack(pool, au, nil)
	stack.rxSigner.auth = authSvc
	stack.rxPlanner.svc = pharmacyservice.New(pharmacystore.New(pool), au) // the stock side of the checks (#60)
	stack.rxSettings.facilities = facSvc
	stack.rxNotices.svc = notifSvc
	srv := httpx.NewRouter(config.Config{},
		patientshttp.New(stack.patients, verify).Mount,
		rxhttp.New(stack.rx, verify, rxhttp.WithIdempotency(idempotency.NewMemory())).Mount)

	insertFacility := func(name, kind string, owner string) string {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind, address, phone, created_by) VALUES ($1, $2, 'Jl. Kemang Raya No. 18', '+622171912399', NULLIF($3, '')::uuid) RETURNING id::text`, name, kind, owner).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	facA := insertFacility("Klinik Sehat Bersama", "clinic", docID)
	pharmacy := insertFacility("Apotek Klinik Sehat Bersama", "pharmacy", docID) // the clinic owner's own: in house
	other := insertFacility("Apotek Sentosa", "pharmacy", "")                    // never opted in
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, docID, facA); err != nil {
		t.Fatal(err)
	}
	principals["token-doc"] = authctx.Principal{UserID: docID, FacilityID: facA, Role: "doctor"}
	if err := authSvc.SetSigningPin(ctx, principals["token-doc"], "482916", "correct-horse"); err != nil {
		t.Fatal(err)
	}
	login := func(email, facility, role, name string) string {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, email, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, facility, role); err != nil {
			t.Fatal(err)
		}
		principals["token-"+email] = authctx.Principal{UserID: id, FacilityID: facility, Role: role}
		return "token-" + email
	}
	front := login("rina@a.test", facA, "staff", "Rina")
	apt := login("wulan@p.test", pharmacy, "pharmacist", "apt. Wulan")
	owner := login("owner@p.test", pharmacy, "admin", "Owner")
	aptOther := login("sentosa@o.test", other, "pharmacist", "apt. Sentosa")
	doc := "token-doc"

	do := func(method, path, token, body string, headers ...string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}
	count := func(q string, args ...any) int {
		var n int
		if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}

	// Nobody receives prescriptions until its admin opts in through the settings (pharmacies only).
	if code, m := do("GET", "/api/v1/pharmacies", doc, ""); code != 200 || len(m["data"].([]any)) != 0 {
		t.Fatalf("before opt-in: %d %v", code, m)
	}
	admin := authctx.Principal{UserID: docID, FacilityID: pharmacy, Role: "admin"}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'admin')`, docID, pharmacy); err != nil {
		t.Fatal(err)
	}
	if _, err := facSvc.UpdateSettings(ctx, authctx.Principal{UserID: docID, FacilityID: facA, Role: "doctor"}, facilitiesdomain.Settings{}); err == nil {
		t.Fatal("a doctor changed settings")
	}
	if _, err := facSvc.UpdateSettings(ctx, authctx.Principal{UserID: docID, FacilityID: facA, Role: "admin"}, facilitiesdomain.Settings{PharmacyBilling: "separate", AcceptsPrescriptions: true,
		AcceptedPayments: facilitiesdomain.PaymentMethods{Cash: true}}); err == nil {
		t.Fatal("a clinic cannot accept prescriptions")
	}
	if _, err := facSvc.UpdateSettings(ctx, admin, facilitiesdomain.Settings{PharmacyBilling: "separate", AcceptsPrescriptions: true, PharmacistRequired: true,
		AcceptedPayments: facilitiesdomain.PaymentMethods{Cash: true}}); err != nil {
		t.Fatalf("opt in: %v", err)
	}
	code, dir := do("GET", "/api/v1/pharmacies", doc, "")
	list, _ := dir["data"].([]any)
	if code != 200 || len(list) != 1 || list[0].(map[string]any)["id"] != pharmacy || list[0].(map[string]any)["kind"] != "in_house" || list[0].(map[string]any)["is_default"] != true {
		t.Fatalf("directory: %d %v", code, dir)
	}

	code, pbody := do("POST", "/api/v1/patients", front, `{"full_name":"Salsabila Nur","sex":"F","birth_date":"2024-07-14","phone":"0812-3456-7890","payment_type":"bpjs","consent":true,"guardian_name":"Ibu Retno","guardian_relation":"mother"}`)
	if code != 201 {
		t.Fatalf("patient: %d %v", code, pbody)
	}
	patID := pbody["id"].(string)
	body := fmt.Sprintf(`{"patient_id":"%s","weight_kg":11.8,"weight_source":"manual","items":[
	  {"medicine_code":"PARACETAMOL_SYR_120","name":"Paracetamol syrup","strength":"120 mg / 5 mL","dose":"5 mL","frequency":"3 times a day, after meals","doses_per_day":3,"duration":"3 days","quantity":"1 bottle (60 mL)"}]}`, patID)
	code, rx := do("POST", "/api/v1/prescriptions", doc, body)
	if code != 201 {
		t.Fatalf("create: %d %v", code, rx)
	}
	rxID := rx["id"].(string)
	if code, m := do("POST", "/api/v1/prescriptions/"+rxID+"/sign", doc, fmt.Sprintf(`{"destination":{"kind":"pharmacy","pharmacy_id":"%s"},"signing_pin":"482916"}`, other)); code != 422 || errCode(m) != "pharmacy_not_found" {
		t.Fatalf("a pharmacy that did not opt in: %d %v", code, m)
	}
	code, signed := do("POST", "/api/v1/prescriptions/"+rxID+"/sign", doc, fmt.Sprintf(`{"destination":{"kind":"pharmacy","pharmacy_id":"%s"},"signing_pin":"482916"}`, pharmacy))
	if code != 200 || signed["status"] != "sent_to_pharmacy" {
		t.Fatalf("send: %d %v", code, signed)
	}

	// The pharmacy's queue: only what dispensing needs. An unrelated pharmacy sees nothing.
	code, q := do("GET", "/api/v1/pharmacy/prescriptions", apt, "")
	rows, _ := q["data"].([]any)
	if code != 200 || len(rows) != 1 || rows[0].(map[string]any)["id"] != rxID || q["counts"].(map[string]any)["sent_to_pharmacy"] != float64(1) {
		t.Fatalf("queue: %d %v", code, q)
	}
	raw, _ := json.Marshal(q)
	for _, banned := range []string{"0812", `"mrn"`, `"phone"`, `"address"`, "Retno", patID, facA} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("the pharmacy payload holds %q", banned)
		}
	}
	if code, q := do("GET", "/api/v1/pharmacy/prescriptions", aptOther, ""); code != 200 || len(q["data"].([]any)) != 0 {
		t.Errorf("unrelated pharmacy: %d %v", code, q)
	}
	if code, _ := do("GET", "/api/v1/pharmacy/prescriptions/"+rxID, aptOther, ""); code != 404 {
		t.Errorf("unrelated pharmacy reads: %d", code)
	}

	// pharmacist_required is on: the admin reads but cannot act; the pharmacist can.
	base := "/api/v1/pharmacy/prescriptions/" + rxID
	if code, m := do("POST", base+"/verify", owner, ""); code != 403 || errCode(m) != "pharmacist_required" {
		t.Fatalf("admin verifies: %d %v", code, m)
	}
	if code, _ := do("GET", base, owner, ""); code != 200 {
		t.Fatalf("admin reads: %d", code)
	}
	if code, m := do("POST", base+"/verify", apt, `{"note":"substitute brand"}`); code != 200 || m["status"] != "preparing" || m["verified_by_name"] != "apt. Wulan" {
		t.Fatalf("verify: %d %v", code, m)
	}
	// #60: the checks snapshot was written inside the verification's transaction (it would wait on the row lock otherwise).
	var snaps int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM rx_verification_checks WHERE prescription_id = $1::uuid AND facility_id = $2::uuid`, rxID, pharmacy).Scan(&snaps); err != nil || snaps != 1 {
		t.Fatalf("checks snapshot: %d %v", snaps, err)
	}
	if code, m := do("POST", base+"/verify", apt, ""); code != 409 || errCode(m) != "invalid_transition" {
		t.Fatalf("verify twice: %d %v", code, m)
	}
	if code, m := do("POST", base+"/return", apt, `{"reason":"Dose of syrup too high"}`); code != 200 || m["status"] != "returned_to_doctor" {
		t.Fatalf("return: %d %v", code, m)
	}
	// The doctor got a notification (real notifications service), and sees the reason.
	if n := count(`SELECT count(*) FROM notifications WHERE user_id = $1 AND facility_id = $2 AND kind = 'system'`, docID, facA); n != 1 {
		t.Errorf("%d notifications for the doctor", n)
	}
	if _, d := do("GET", "/api/v1/prescriptions/"+rxID, doc, ""); d["status"] != "returned_to_doctor" || d["return_reason"] != "Dose of syrup too high" || d["pharmacy_note"] != "substitute brand" {
		t.Errorf("doctor view: %v", d)
	}
	edit := strings.Replace(body, `"3 times a day, after meals"`, `"2 times a day, after meals"`, 1)
	edit = strings.Replace(edit, `"doses_per_day":3`, `"doses_per_day":2`, 1)
	if code, m := do("PUT", "/api/v1/prescriptions/"+rxID, doc, edit); code != 200 {
		t.Fatalf("edit returned: %d %v", code, m)
	}
	resend := fmt.Sprintf(`{"destination":{"kind":"pharmacy","pharmacy_id":"%s"}}`, pharmacy)
	if code, m := do("POST", "/api/v1/prescriptions/"+rxID+"/resend", doc, resend); code != 200 || m["status"] != "sent_to_pharmacy" || m["number"] != signed["number"] {
		t.Fatalf("resend: %d %v", code, m)
	}
	if code, m := do("POST", base+"/verify", apt, ""); code != 200 {
		t.Fatalf("verify again: %d %v", code, m)
	}
	if code, m := do("POST", base+"/ready", apt, `{"note":"Ready at counter 2"}`); code != 200 || m["status"] != "ready_for_pickup" {
		t.Fatalf("ready: %d %v", code, m)
	}
	collect := `{"collected_by":"other","collector_name":"Pak Budi (uncle)","id_checked":true}`
	if code, m := do("POST", base+"/collect", apt, `{"collected_by":"other","id_checked":true}`); code != 422 {
		t.Fatalf("collector missing: %d %v", code, m)
	}
	code, c1 := do("POST", base+"/collect", apt, collect, "Idempotency-Key", "c-1")
	code2, c2 := do("POST", base+"/collect", apt, collect, "Idempotency-Key", "c-1")
	if code != 200 || code2 != 200 || c1["status"] != "collected" || fmt.Sprint(c1) != fmt.Sprint(c2) {
		t.Fatalf("collect: %d %v / %d %v", code, c1, code2, c2)
	}
	if _, d := do("GET", "/api/v1/prescriptions/"+rxID, doc, ""); d["status"] != "collected" || d["collected_by"] != "Pak Budi (uncle)" || d["verified_by_name"] != "apt. Wulan" {
		t.Errorf("doctor view after collect: %v", d)
	}
	if code, m := do("POST", "/api/v1/prescriptions/"+rxID+"/void", doc, `{"reason":"oops"}`); code != 409 {
		t.Errorf("void collected: %d %v", code, m)
	}

	// Audit rows in both facilities, and no medicine text, reason or name in any of them.
	for _, action := range []string{"rx.verify", "rx.return", "rx.ready", "rx.collect", "rx.pharmacy_list", "rx.pharmacy_read"} {
		if n := count(`SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action = $2`, pharmacy, action); n == 0 {
			t.Errorf("no %s row in the pharmacy's log", action)
		}
	}
	if n := count(`SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action = 'rx.pharmacy_event' AND patient_id = $2`, facA, patID); n != 6 {
		t.Errorf("%d pharmacy events in the clinic's log, want 6 (the admin's read, verify, return, verify, ready, collect)", n)
	}
	if n := count(`SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action = 'rx.resend'`, facA); n != 1 {
		t.Errorf("%d resend rows", n)
	}
	if n := count(`SELECT count(*) FROM audit_logs WHERE metadata::text ~* '(Budi|Dose of syrup|counter 2|substitute|Salsabila|Paracetamol)'`); n != 0 {
		t.Errorf("%d audit rows hold text that must stay out", n)
	}
}
