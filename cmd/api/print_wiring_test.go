package main

import (
	"context"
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
	labshttp "github.com/sangmul/medikmu-backend/internal/labs/http"
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
	rxhttp "github.com/sangmul/medikmu-backend/internal/prescriptions/http"
	printinghttp "github.com/sangmul/medikmu-backend/internal/printing/http"
	printingservice "github.com/sangmul/medikmu-backend/internal/printing/service"
	recordshttp "github.com/sangmul/medikmu-backend/internal/records/http"
)

// TestPrintablePDFsEndToEnd wires the printing module as main does (real prescriptions, records, labs, facilities and
// patients services on Postgres) next to the modules that own neighbouring routes, so a route clash would panic here.
func TestPrintablePDFsEndToEnd(t *testing.T) {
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
	stack := newClinicalStack(pool, au, nil)
	stack.rxSigner.auth = authSvc
	stack.rxSettings.facilities = facSvc
	printSvc := printingservice.New(printSource{rx: stack.rx, labs: stack.labs, records: stack.records, patients: stack.patients}, au,
		printingservice.WithIdentity(&printIdentity{facilities: facSvc}))
	srv := httpx.NewRouter(config.Config{},
		patientshttp.New(stack.patients, verify).Mount,
		recordshttp.New(stack.records, verify).Mount,
		labshttp.New(stack.labs, verify).Mount,
		rxhttp.New(stack.rx, verify, rxhttp.WithIdempotency(idempotency.NewMemory())).Mount,
		printinghttp.New(printSvc, verify).Mount)

	insertFacility := func(name, kind, owner string) string {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind, address, phone, created_by) VALUES ($1, $2, 'Jl. Kemang Raya No. 18', '+622171912399', NULLIF($3, '')::uuid) RETURNING id::text`, name, kind, owner).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	facA := insertFacility("Klinik Sehat Bersama", "clinic", docID)
	pharmacy := insertFacility("Apotek Klinik Sehat Bersama", "pharmacy", docID)
	facB := insertFacility("Klinik Lain", "clinic", "")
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
	docB := login("budi@b.test", facB, "doctor", "dr. Budi")
	doc := "token-doc"

	get := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	send := func(method, path, token, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	idOf := func(body string) string {
		i := strings.Index(body, `"id":"`)
		if i < 0 {
			t.Fatalf("no id in %s", body)
		}
		return body[i+6 : i+6+36]
	}
	pdfText := func(rec *httptest.ResponseRecorder) string {
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/pdf" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("not a pdf: %d %v %s", rec.Code, rec.Header(), rec.Body)
		}
		s, err := pdf.ExtractText(rec.Body.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	count := func(action, facility string) int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = $1 AND facility_id = $2`, action, facility).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if _, err := facSvc.UpdateSettings(ctx, authctx.Principal{UserID: docID, FacilityID: pharmacy, Role: "admin"}, facilitiesdomain.Settings{PharmacyBilling: "separate", AcceptsPrescriptions: true,
		AcceptedPayments: facilitiesdomain.PaymentMethods{Cash: true}}); err == nil {
		t.Log("the owner is not yet a member of the pharmacy; opt-in happens below")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'admin')`, docID, pharmacy); err != nil {
		t.Fatal(err)
	}
	if _, err := facSvc.UpdateSettings(ctx, authctx.Principal{UserID: docID, FacilityID: pharmacy, Role: "admin"}, facilitiesdomain.Settings{PharmacyBilling: "separate", AcceptsPrescriptions: true,
		AcceptedPayments: facilitiesdomain.PaymentMethods{Cash: true}}); err != nil {
		t.Fatalf("opt in: %v", err)
	}

	code, body := send("POST", "/api/v1/patients", front, `{"full_name":"Salsabila Nur","sex":"F","birth_date":"2024-07-14","phone":"0812-3456-7890","payment_type":"bpjs","consent":true,"guardian_name":"Ibu Retno","guardian_relation":"mother","allergies":["Penicillin"]}`)
	if code != 201 {
		t.Fatalf("patient: %d %s", code, body)
	}
	patID := idOf(body)
	code, body = send("POST", "/api/v1/prescriptions", doc, fmt.Sprintf(`{"patient_id":"%s","weight_kg":11.8,"weight_source":"manual","items":[
	  {"medicine_code":"PARACETAMOL_SYR_120","name":"Paracetamol syrup","strength":"120 mg / 5 mL","dose":"5 mL","frequency":"3 times a day, after meals","doses_per_day":3,"duration":"3 days","quantity":"1 bottle (60 mL)"}]}`, patID))
	if code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}
	rxID := idOf(body)

	// A draft prints with its watermark; only its author may.
	s := pdfText(get("/api/v1/prescriptions/"+rxID+"/pdf", doc))
	for _, want := range []string{"DRAFT, not valid", "Klinik Sehat Bersama", "Jl. Kemang Raya No. 18", "Paracetamol syrup", "Salsabila Nur", "11.8 kg"} {
		if !strings.Contains(s, want) {
			t.Errorf("draft pdf lacks %q:\n%s", want, s)
		}
	}
	if rec := get("/api/v1/prescriptions/"+rxID+"/pdf", docB); rec.Code != 404 {
		t.Errorf("another facility's doctor: %d", rec.Code)
	}

	if code, body := send("POST", "/api/v1/prescriptions/"+rxID+"/sign", doc, fmt.Sprintf(`{"destination":{"kind":"pharmacy","pharmacy_id":"%s"},"signing_pin":"482916"}`, pharmacy)); code != 200 {
		t.Fatalf("send: %d %s", code, body)
	}
	s = pdfText(get("/api/v1/prescriptions/"+rxID+"/pdf", doc))
	if strings.Contains(s, "DRAFT") || !strings.Contains(s, "Sent to Apotek Klinik Sehat Bersama") || !strings.Contains(s, "Penicillin") {
		t.Errorf("signed pdf:\n%s", s)
	}
	if rec := get("/api/v1/prescriptions/"+rxID+"/pdf", front); rec.Code != 403 {
		t.Errorf("front desk prints a prescription: %d", rec.Code)
	}
	if rec := get("/api/v1/prescriptions/"+rxID+"/pdf", apt); rec.Code != 403 && rec.Code != 404 {
		t.Errorf("the pharmacy uses its own route: %d", rec.Code)
	}
	if rec := get("/api/v1/prescriptions/"+rxID+"/pdf?download=1", doc); !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment;") {
		t.Errorf("download: %v", rec.Header())
	}

	// The pharmacy prints what is addressed to it, and nothing else.
	s = pdfText(get("/api/v1/pharmacy/prescriptions/"+rxID+"/pdf", apt))
	if !strings.Contains(s, "Paracetamol syrup") || strings.Contains(s, "0812") || strings.Contains(s, "Retno") {
		t.Errorf("pharmacy pdf:\n%s", s)
	}
	if rec := get("/api/v1/pharmacy/prescriptions/"+rxID+"/pdf", docB); rec.Code != 404 && rec.Code != 403 {
		t.Errorf("unrelated facility prints the pharmacy copy: %d", rec.Code)
	}
	if rec := get("/api/v1/pharmacy/prescriptions/"+rxID+"/pdf", doc); rec.Code != 404 && rec.Code != 403 {
		t.Errorf("the prescriber uses the pharmacy route: %d", rec.Code)
	}

	// Patient summary: doctor only, own facility only.
	s = pdfText(get("/api/v1/patients/"+patID+"/summary.pdf", doc))
	if !strings.Contains(s, "Patient summary") || !strings.Contains(s, "Penicillin") || !strings.Contains(s, "Salsabila Nur") {
		t.Errorf("summary:\n%s", s)
	}
	if rec := get("/api/v1/patients/"+patID+"/summary.pdf", front); rec.Code != 403 {
		t.Errorf("front desk summary: %d", rec.Code)
	}
	if rec := get("/api/v1/patients/"+patID+"/summary.pdf", docB); rec.Code != 404 {
		t.Errorf("another facility's summary: %d", rec.Code)
	}
	if rec := get("/api/v1/lab-results/"+rxID+"/pdf", doc); rec.Code != 404 {
		t.Errorf("unknown result: %d", rec.Code)
	}
	if rec := get("/api/v1/ecg/"+rxID+"/pdf", doc); rec.Code != 404 {
		t.Errorf("unknown ecg: %d", rec.Code)
	}
	if rec := get("/api/v1/lab-orders/"+rxID+"/requisition.pdf", front); rec.Code != 404 {
		t.Errorf("unknown order: %d", rec.Code)
	}

	// Every printed document left an audit row in the printer's own log, with ids only.
	if n := count("pdf.prescription", facA); n != 3 { // draft, signed, download
		t.Errorf("pdf.prescription rows in the clinic: %d", n)
	}
	if n := count("pdf.prescription", pharmacy); n != 1 {
		t.Errorf("pdf.prescription rows in the pharmacy: %d", n)
	}
	if n := count("pdf.patient_summary", facA); n != 1 {
		t.Errorf("pdf.patient_summary rows: %d", n)
	}
	var leaked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action LIKE 'pdf.%' AND metadata::text ~* 'paracetamol|salsabila|penicillin'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("audit rows hold content: %d %v", leaked, err)
	}
}
