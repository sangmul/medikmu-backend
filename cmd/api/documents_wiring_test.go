package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	authstore "github.com/sangmul/medikmu-backend/internal/auth/store"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	billingstore "github.com/sangmul/medikmu-backend/internal/billing/store"
	doctorsservice "github.com/sangmul/medikmu-backend/internal/doctors/service"
	doctorsstore "github.com/sangmul/medikmu-backend/internal/doctors/store"
	documentsdomain "github.com/sangmul/medikmu-backend/internal/documents/domain"
	documentshttp "github.com/sangmul/medikmu-backend/internal/documents/http"
	documentsservice "github.com/sangmul/medikmu-backend/internal/documents/service"
	documentsstore "github.com/sangmul/medikmu-backend/internal/documents/store"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	facilitiesstore "github.com/sangmul/medikmu-backend/internal/facilities/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
	settingsservice "github.com/sangmul/medikmu-backend/internal/settings/service"
	settingsstore "github.com/sangmul/medikmu-backend/internal/settings/store"
)

type fakeFollowUps struct {
	mu    sync.Mutex
	calls []documentsdomain.FollowUp
	id    string // an existing appointment standing in for the booked one
}

func (f *fakeFollowUps) BookFollowUp(_ context.Context, _ string, fu documentsdomain.FollowUp) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fu)
	return f.id, nil
}

func TestDocumentsEndToEnd(t *testing.T) {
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
	verified, _ := authSvc.VerifyAccessToken(pair.AccessToken)
	docID := verified.UserID

	stack := newClinicalStack(pool, au, nil)
	settingsSvc := settingsservice.New(settingsstore.New(pool), au, settingsservice.WithDirectory(userDirectory{authSvc}))
	doctorsSvc := doctorsservice.New(doctorsstore.New(pool), au)
	facSvc := facilitiesservice.New(facilitiesstore.New(pool), au)
	bst := billingstore.New(pool)
	billingSvc := billingservice.New(bst, billingVisits{stack.appointments}, billingPatients{stack.patients}, billingFees{doctorsSvc}, au, billingservice.WithFacility(billingFacility{facSvc}))
	tariffs := billingservice.NewTariffs(bst, billingDoctors{doctorsSvc}, billingLabs{stack.labs}, au)
	followUps := &fakeFollowUps{}
	now := time.Date(2026, 11, 29, 3, 10, 0, 0, time.UTC) // 10:10 WIB, month XI
	svc := documentsservice.New(documentsstore.New(pool), docPatients{stack.patients}, &docSigner{auth: authSvc, settings: settingsSvc}, au,
		documentsservice.WithVisits(docVisits{stack.appointments}), documentsservice.WithFees(docFees{tariffs: tariffs, billing: billingSvc}),
		documentsservice.WithAppointments(followUps), documentsservice.WithClock(func() time.Time { return now }),
		documentsservice.WithIdentity(&printIdentity{facilities: facSvc, settings: settingsSvc}), documentsservice.WithVerifyURL("https://app.medikmu.test/"))
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, documentshttp.New(svc, verify).Mount)

	one := func(q string, args ...any) string {
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	exec := func(q string, args ...any) {
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	fac := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Klinik Sehat', 'clinic', 'Jl. A', 'Jakarta', 'Asia/Jakarta', '+62217000001') RETURNING id::text`)
	fac2 := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Klinik Lain', 'clinic', 'Jl. B', 'Jakarta', 'Asia/Jakarta', '+62217000002') RETURNING id::text`)
	exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, docID, fac)
	exec(`INSERT INTO practitioner_credentials (user_id, str_number, sip_number) VALUES ($1, '1234567890123456', '503/1234/SIP-D/2025')`, docID)
	exec(`INSERT INTO doctor_profiles (facility_id, user_id, specialty, fee_in_person_idr, bookable) VALUES ($1, $2, 'pediatrics', 150000, true)`, fac, docID)
	principals["doc"] = authctx.Principal{UserID: docID, FacilityID: fac, Role: "doctor"}
	if err := authSvc.SetSigningPin(ctx, principals["doc"], "482916", "correct-horse"); err != nil {
		t.Fatal(err)
	}
	n := 0
	person := func(token, f, role string) string {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("d%d@x.test", n), "Ns. "+token)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
		return id
	}
	person("nurse", fac, "nurse")
	person("nurse2", fac, "nurse")
	person("staff", fac, "staff")
	person("finance", fac, "finance")
	person("admin", fac, "admin")
	person("pharmacist", fac, "pharmacist")
	person("other-doc", fac2, "doctor")
	pat := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, guardian_name, guardian_relation, payment_type, consent_at)
		VALUES ($1, 'MRN-000812', 'Rendra Wijaya', 'M', '2020-09-14', '081200000001', 'Ratna', 'Ibu', 'private', now()) RETURNING id::text`, fac)
	patOther := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'MRN-9', 'Orang Lain', 'F', '1990-01-02', '081200000009', 'private', now()) RETURNING id::text`, fac2)
	slot := 0
	visit := func(patient string) string {
		slot++
		return one(`INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status, kind, source)
			VALUES ($1, $2, $3, date_trunc('day', now()) + ($4 || ' minutes')::interval, 15, 'done', 'inperson', 'staff') RETURNING id::text`, fac, docID, patient, fmt.Sprint(slot*20))
	}
	vFee, vPaid, vNoBill := visit(pat), visit(pat), visit(pat)
	followUps.id = visit(pat)
	staffP := principals["staff"]
	adminP := principals["admin"]
	for _, v := range []string{vFee, vPaid} {
		if _, _, err := billingSvc.Open(ctx, staffP, v); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tariffs.SaveTariffs(ctx, adminP, nil, map[string]int64{"sick_leave": 25000, "referral": 0}); err != nil {
		t.Fatal(err)
	}

	do := func(method, path, token string, body any) (int, map[string]any) {
		var rd *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		} else {
			rd = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Authorization", "Bearer "+token)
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
	sick := map[string]any{"diagnosis": "Acute upper respiratory infection", "show_diagnosis": false, "start_date": "2026-11-29", "days": 2, "note": "Rest at home."}
	create := func(token, typ string, content any, visitID string) (int, map[string]any) {
		body := map[string]any{"type": typ, "patient_id": pat, "content": content}
		if visitID != "" {
			body["visit_id"] = visitID
		}
		return do("POST", "/api/v1/documents", token, body)
	}

	// Drafts: who prepares, the snapshot, validation.
	for _, tok := range []string{"finance", "pharmacist", "other-doc"} {
		if c, _ := create(tok, "sick_leave", sick, ""); c != 403 && c != 404 {
			t.Errorf("%s creates a draft: %d", tok, c)
		}
	}
	for _, tok := range []string{"nurse", "staff", "admin", "doc"} {
		if c, m := create(tok, "sick_leave", sick, ""); c != 201 || m["status"] != "draft" || m["number"] != nil || m["verification_code"] != nil {
			t.Errorf("%s creates a draft: %d %v", tok, c, m)
		}
	}
	code, d := create("nurse", "sick_leave", sick, vFee)
	if code != 201 {
		t.Fatalf("create: %d %v", code, d)
	}
	snap := d["patient"].(map[string]any)
	if snap["name"] != "Rendra Wijaya" || snap["mrn"] != "MRN-000812" || snap["dob"] != "2020-09-14" || snap["sex"] != "M" || snap["guardian"] != "Ibu Ratna" || snap["age"] == "" {
		t.Errorf("snapshot: %v", snap)
	}
	if d["created_by"].(map[string]any)["user_id"] != principals["nurse"].UserID || d["visit_id"] != vFee {
		t.Errorf("author and visit: %v", d)
	}
	sickID := d["id"].(string)
	if c, m := do("POST", "/api/v1/documents", "nurse", map[string]any{"type": "sick_leave", "patient_id": pat, "content": sick, "patient": map[string]any{"name": "Palsu"}}); c < 400 {
		t.Errorf("a client-supplied patient is rejected: %d %v", c, m)
	}
	for name, body := range map[string]map[string]any{
		"unknown type":   {"type": "prescription", "patient_id": pat, "content": map[string]any{}},
		"unknown field":  {"type": "sick_leave", "patient_id": pat, "content": map[string]any{"days": 2, "secret": "x"}},
		"wrong shape":    {"type": "sick_leave", "patient_id": pat, "content": map[string]any{"days": "two"}},
		"bad conclusion": {"type": "health_cert", "patient_id": pat, "content": map[string]any{"conclusion": "fine"}},
		"bad urgency":    {"type": "referral", "patient_id": pat, "content": map[string]any{"urgency": "ASAP"}},
		"too long":       {"type": "sick_leave", "patient_id": pat, "content": map[string]any{"note": strings.Repeat("x", 2001)}},
	} {
		if c, m := do("POST", "/api/v1/documents", "nurse", body); c != 422 {
			t.Errorf("%s: %d %v", name, c, m)
		}
	}
	if c, m := do("POST", "/api/v1/documents", "nurse", map[string]any{"type": "sick_leave", "patient_id": patOther, "content": map[string]any{}}); c != 404 || errCode(m) != "patient_not_found" {
		t.Errorf("another facility's patient: %d %v", c, m)
	}
	if c, m := do("POST", "/api/v1/documents", "nurse", map[string]any{"type": "sick_leave", "patient_id": pat, "visit_id": "00000000-0000-0000-0000-000000000001", "content": map[string]any{}}); c != 404 || errCode(m) != "visit_not_found" {
		t.Errorf("unknown visit: %d %v", c, m)
	}
	if c, m := create("staff", "health_cert", map[string]any{}, ""); c != 201 || m["content"] == nil {
		t.Errorf("an empty draft is fine (shape-checked only): %d %v", c, m)
	}

	// Update and delete: author, doctor, admin.
	upd := func(token, id string, content any) (int, map[string]any) {
		return do("PUT", "/api/v1/documents/"+id, token, map[string]any{"content": content})
	}
	if c, _ := upd("nurse2", sickID, sick); c != 403 {
		t.Errorf("another nurse edits the draft: %d", c)
	}
	if c, _ := upd("finance", sickID, sick); c != 403 {
		t.Errorf("finance edits: %d", c)
	}
	if c, m := upd("nurse", sickID, sick); c != 200 {
		t.Errorf("author edits: %d %v", c, m)
	}
	if c, _ := upd("doc", sickID, sick); c != 200 {
		t.Errorf("doctor edits: %d", c)
	}
	if c, m := upd("nurse", sickID, map[string]any{"days": "x"}); c != 422 {
		t.Errorf("bad content: %d %v", c, m)
	}
	if _, g := create("nurse", "sick_leave", map[string]any{}, ""); true {
		gid := g["id"].(string)
		if c, _ := do("DELETE", "/api/v1/documents/"+gid, "nurse2", nil); c != 403 {
			t.Errorf("another nurse deletes: %d", c)
		}
		if c, _ := do("DELETE", "/api/v1/documents/"+gid, "nurse", nil); c != 204 {
			t.Errorf("author deletes: %d", c)
		}
		if c, m := do("GET", "/api/v1/documents/"+gid, "nurse", nil); c != 404 || errCode(m) != "document_not_found" {
			t.Errorf("deleted: %d %v", c, m)
		}
	}

	// Issue: only a doctor, with the PIN, after full validation.
	issue := func(token, id string, body map[string]any) (int, map[string]any) {
		return do("POST", "/api/v1/documents/"+id+"/issue", token, body)
	}
	pin := map[string]any{"signing_pin": "482916"}
	for _, tok := range []string{"nurse", "admin", "staff", "finance"} {
		if c, _ := issue(tok, sickID, pin); c != 403 {
			t.Errorf("%s issues: %d", tok, c)
		}
	}
	_, bad := create("doc", "sick_leave", map[string]any{"show_diagnosis": true, "days": 31}, "")
	c, m := issue("doc", bad["id"].(string), pin)
	det, _ := m["error"].(map[string]any)["details"].(map[string]any)
	if c != 422 || det["content.days"] == nil || det["content.start_date"] == nil || det["content.diagnosis"] == nil {
		t.Errorf("validate on issue: %d %v", c, m)
	}
	if c, m := issue("doc", sickID, map[string]any{"signing_pin": "000000"}); c != 403 || errCode(m) != "invalid_pin" {
		t.Errorf("wrong PIN: %d %v", c, m)
	}
	if c, m := issue("doc", sickID, map[string]any{}); c != 403 {
		t.Errorf("no PIN: %d %v", c, m)
	}
	code, issued := issue("doc", sickID, pin)
	if code != 200 || issued["status"] != "issued" || issued["number"] != "SKS/001/XI/2026" || issued["signed_by"] != "dr. Anindya Prameswari, Sp.A" {
		t.Fatalf("issue: %d %v", code, issued)
	}
	if !regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{4}-[0-9A-HJKMNP-TV-Z]{4}$`).MatchString(issued["verification_code"].(string)) {
		t.Errorf("code format: %v", issued["verification_code"])
	}
	if cr := issued["signer_credentials"].(map[string]any); cr["str_number"] != "1234567890123456" || cr["sip_number"] != "503/1234/SIP-D/2025" {
		t.Errorf("credentials: %v", cr)
	}
	if b := issued["billing"].(map[string]any); b["status"] != "billed" || b["amount"] != float64(25000) || b["bill_id"] == nil || b["line_id"] == nil {
		t.Errorf("billing: %v", b)
	}
	if one(`SELECT count(*)::text FROM bill_lines WHERE kind = 'document' AND ref = $1 AND amount = 25000`, "SKS/001/XI/2026") != "1" {
		t.Error("the document line is on the open bill with the number as ref")
	}
	if c, m := issue("doc", sickID, pin); c != 409 || errCode(m) != "not_a_draft" {
		t.Errorf("issue twice: %d %v", c, m)
	}
	if c, m := upd("doc", sickID, sick); c != 409 || errCode(m) != "document_locked" {
		t.Errorf("edit an issued letter: %d %v", c, m)
	}
	if c, m := do("DELETE", "/api/v1/documents/"+sickID, "doc", nil); c != 409 || errCode(m) != "document_locked" {
		t.Errorf("delete an issued letter: %d %v", c, m)
	}
	if _, err := pool.Exec(ctx, `UPDATE documents SET content = '{}'::jsonb WHERE id = $1`, sickID); err == nil {
		t.Error("the database refuses to change an issued letter")
	}

	// Billing skip reasons.
	skip := func(visitID, typ string, content any, want string) {
		t.Helper()
		_, dd := create("doc", typ, content, visitID)
		c, out := issue("doc", dd["id"].(string), pin)
		if c != 200 {
			t.Fatalf("%s issue: %d %v", want, c, out)
		}
		if b, _ := out["billing"].(map[string]any); b == nil || b["status"] != "skipped" || b["reason"] != want {
			t.Errorf("billing %s: %v", want, out["billing"])
		}
	}
	skip("", "sick_leave", sick, "no_visit")
	skip(vFee, "referral", map[string]any{"facility": "RSU", "unit": "Anak", "diagnosis": "Murmur", "reason": "Echo", "summary": "Ringkasan"}, "no_fee")
	skip(vNoBill, "sick_leave", sick, "no_bill")
	if _, err := billingSvc.Pay(ctx, staffP, one(`SELECT id::text FROM bills WHERE visit_id = $1`, vPaid), billingservice.PayInput{Method: "qris", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	skip(vPaid, "sick_leave", sick, "bill_paid")

	// Control: the follow-up is booked with the signing doctor; the date cannot be in the past.
	if _, past := create("doc", "control", map[string]any{"date": "2026-11-01", "time": "09:00", "unit": "Poli", "reason": "Kontrol"}, ""); true {
		if c, m := issue("doc", past["id"].(string), pin); c != 422 || m["error"].(map[string]any)["details"].(map[string]any)["content.date"] == nil {
			t.Errorf("a past control date: %d %v", c, m)
		}
	}
	_, ctl := create("doc", "control", map[string]any{"date": "2026-12-06", "time": "09:00", "unit": "Poli Umum", "reason": "Review", "instructions": "Bawa obat", "create_appointment": true}, "")
	if c, out := issue("doc", ctl["id"].(string), pin); c != 200 || out["appointment_id"] == nil || !strings.HasPrefix(out["number"].(string), "KTR/001/XI/") {
		t.Errorf("control: %d %v", c, out)
	} else if len(followUps.calls) != 1 || followUps.calls[0].DoctorID != docID || followUps.calls[0].Date != "2026-12-06" || followUps.calls[0].Time != "09:00" {
		t.Errorf("follow-up call: %+v", followUps.calls)
	}

	// Void and correct.
	if c, _ := do("POST", "/api/v1/documents/"+sickID+"/void", "nurse", map[string]any{"reason": "Salah pasien"}); c != 403 {
		t.Errorf("nurse voids: %d", c)
	}
	if c, _ := do("POST", "/api/v1/documents/"+sickID+"/void", "doc", map[string]any{"reason": "ab"}); c != 422 {
		t.Errorf("short reason: %d", c)
	}
	_, other := create("doc", "sick_leave", sick, "")
	if c, m := do("POST", "/api/v1/documents/"+other["id"].(string)+"/void", "doc", map[string]any{"reason": "Salah pasien"}); c != 409 || errCode(m) != "not_issued" {
		t.Errorf("void a draft: %d %v", c, m)
	}
	if c, m := do("POST", "/api/v1/documents/"+other["id"].(string)+"/correct", "doc", nil); c != 409 || errCode(m) != "not_issued" {
		t.Errorf("correct a draft: %d %v", c, m)
	}
	code, corr := do("POST", "/api/v1/documents/"+sickID+"/correct", "admin", nil)
	if code != 201 || corr["status"] != "draft" || corr["number"] != nil || corr["supersedes"] != sickID || corr["created_by"].(map[string]any)["user_id"] != adminP.UserID {
		t.Fatalf("correct: %d %v", code, corr)
	}
	if _, o := do("GET", "/api/v1/documents/"+sickID, "doc", nil); o["status"] != "issued" {
		t.Errorf("the original stays valid until the copy is issued: %v", o["status"])
	}
	corrID := corr["id"].(string)
	if c, out := issue("doc", corrID, pin); c != 200 || out["number"] != "SKS/005/XI/2026" {
		t.Errorf("issue the copy: %d %v", c, out)
	}
	_, orig := do("GET", "/api/v1/documents/"+sickID, "doc", nil)
	if orig["status"] != "void" || orig["number"] != "SKS/001/XI/2026" || orig["void_reason"] != "Replaced by SKS/005/XI/2026" || orig["voided_by"] == nil {
		t.Errorf("the original is void with its number kept: %v", orig)
	}
	if c, _ := do("POST", "/api/v1/documents/"+sickID+"/void", "doc", map[string]any{"reason": "Salah pasien"}); c != 409 {
		t.Errorf("void twice: %d", c)
	}
	code, v := do("POST", "/api/v1/documents/"+corrID+"/void", "admin", map[string]any{"reason": "Diterbitkan ke pasien lain"})
	if code != 200 || v["status"] != "void" || v["number"] != "SKS/005/XI/2026" {
		t.Errorf("void: %d %v", code, v)
	}

	// PDF and the public check (#43).
	raw := func(path, token string) (int, http.Header, []byte) {
		req := httptest.NewRequest("GET", path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code, rec.Header(), rec.Body.Bytes()
	}
	text := func(id, token string) (http.Header, string) {
		c, h, body := raw("/api/v1/documents/"+id+"/pdf", token)
		if c != 200 {
			t.Fatalf("pdf %s: %d %s", id, c, body)
		}
		got, err := pdf.ExtractText(body)
		if err != nil {
			t.Fatal(err)
		}
		return h, strings.Join(strings.Fields(got), " ")
	}
	h, orig2 := text(sickID, "finance")
	if h.Get("Content-Type") != "application/pdf" || h.Get("Cache-Control") != "no-store" || !strings.Contains(h.Get("Content-Disposition"), "inline") {
		t.Errorf("pdf headers: %v", h)
	}
	for _, want := range []string{"SURAT KETERANGAN SAKIT", "Nomor: SKS/001/XI/2026", "Rendra Wijaya", "selama 2 (dua) hari", "29 November 2026 sampai dengan 30 November 2026", "DIBATALKAN / VOID", "dibatalkan pada 29 November 2026", "STR 1234567890123456", "SIP 503/1234/SIP-D/2025", "dr. Anindya Prameswari, Sp.A", "dengan nomor surat SKS/001/XI/2026 dan kode " + issued["verification_code"].(string) + " pada https://app.medikmu.test/verify"} {
		if !strings.Contains(orig2, want) {
			t.Errorf("sick note PDF lacks %q in %q", want, orig2)
		}
	}
	if strings.Contains(orig2, "Acute upper respiratory") {
		t.Error("the diagnosis stays off the letter unless show_diagnosis is set")
	}
	if c, hh, _ := raw("/api/v1/documents/"+sickID+"/pdf?download=true", "doc"); c != 200 || !strings.Contains(hh.Get("Content-Disposition"), "attachment") {
		t.Errorf("download: %d %v", c, hh)
	}
	_, ctlText := text(ctl["id"].(string), "doc")
	for _, want := range []string{"SURAT KONTROL", "6 Desember 2026", "09:00 WIB", "Poli Umum"} {
		if !strings.Contains(ctlText, want) {
			t.Errorf("control PDF lacks %q", want)
		}
	}
	if strings.Contains(ctlText, "DIBATALKAN") {
		t.Error("an issued letter has no void watermark")
	}
	_, draftText := text(other["id"].(string), "nurse")
	if !strings.Contains(draftText, "DRAFT") || strings.Contains(draftText, "Nomor:") {
		t.Errorf("draft PDF: %q", draftText)
	}
	_, hc := create("doc", "health_cert", map[string]any{"purpose": "Kerja", "height_cm": "128", "weight_kg": "26", "bp": "100/65", "findings": "Baik.", "conclusion": "healthy", "valid_days": 30}, "")
	issue("doc", hc["id"].(string), pin)
	_, hcText := text(hc["id"].(string), "doc")
	for _, want := range []string{"SURAT KETERANGAN SEHAT", "128 cm", "26 kg", "100/65 mmHg", "Dalam keadaan sehat", "30 (tiga puluh) hari"} {
		if !strings.Contains(hcText, want) {
			t.Errorf("health certificate PDF lacks %q", want)
		}
	}
	_, rf := create("doc", "referral", map[string]any{"facility": "RSU Harapan", "unit": "Kardiologi Anak", "urgency": "Urgent", "diagnosis": "Murmur", "summary": "Bising jantung", "reason": "Echo"}, "")
	issue("doc", rf["id"].(string), pin)
	_, rfText := text(rf["id"].(string), "doc")
	for _, want := range []string{"SURAT RUJUKAN", "Kardiologi Anak, RSU Harapan", "Segera", "Bising jantung"} {
		if !strings.Contains(rfText, want) {
			t.Errorf("referral PDF lacks %q", want)
		}
	}
	for _, tok := range []string{"pharmacist", "other-doc"} {
		if c, _, _ := raw("/api/v1/documents/"+sickID+"/pdf", tok); c != 403 && c != 404 {
			t.Errorf("%s fetches the PDF: %d", tok, c)
		}
	}
	if c, _, _ := raw("/api/v1/documents/"+sickID+"/pdf", ""); c != 401 {
		t.Errorf("no token: %d", c)
	}
	if one(`SELECT count(*)::text FROM audit_logs WHERE action = 'document.print' AND resource_id = $1`, sickID) == "0" {
		t.Error("audit document.print")
	}
	for tc, want := range map[int]string{0: "nol", 1: "satu", 11: "sebelas", 12: "dua belas", 21: "dua puluh satu", 100: "seratus", 115: "seratus lima belas", 365: "tiga ratus enam puluh lima"} {
		if got := documentsservice.Terbilang(tc); got != want {
			t.Errorf("Terbilang(%d) = %q", tc, got)
		}
	}

	// The public check: valid, withdrawn, and one identical miss for everything else.
	code1 := ctl["id"].(string)
	_, ctlDoc := do("GET", "/api/v1/documents/"+code1, "doc", nil)
	ctlCode, ctlNumber := ctlDoc["verification_code"].(string), ctlDoc["number"].(string)
	vc, vh, vb := raw("/api/v1/documents/verify/"+ctlCode, "")
	var ok map[string]any
	_ = json.Unmarshal(vb, &ok)
	pubDoc, _ := ok["document"].(map[string]any)
	if vc != 200 || ok["valid"] != true || ok["status"] != "issued" || pubDoc["number"] != ctlNumber || pubDoc["facility_name"] != "Klinik Sehat" || pubDoc["patient_masked"] != "R***** W*****" || pubDoc["signed_by"] != "dr. Anindya Prameswari, Sp.A" || pubDoc["issued_on"] != "2026-11-29" || pubDoc["type_label"] != "Surat kontrol" {
		t.Fatalf("verify: %d %s", vc, vb)
	}
	if vh.Get("Cache-Control") != "no-store" || vh.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("verify headers: %v", vh)
	}
	for _, leak := range []string{"Poli Umum", "Review", "MRN-000812", "2020-09-14", pat, fac, "Rendra", "Wijaya", "diagnosis", "start_date"} {
		if strings.Contains(string(vb), leak) {
			t.Errorf("the public answer leaks %q: %s", leak, vb)
		}
	}
	lower := strings.ToLower(strings.ReplaceAll(ctlCode, "-", " "))
	if c, _, _ := raw("/api/v1/documents/verify/"+strings.ReplaceAll(lower, " ", "-")+"?number="+strings.ToLower(ctlNumber), ""); c != 200 {
		t.Errorf("case-insensitive code and number: %d", c)
	}
	if c, _, _ := raw("/api/v1/documents/verify/"+strings.ReplaceAll(strings.ReplaceAll(ctlCode, "-", ""), "1", "I"), ""); c != 200 {
		t.Errorf("Crockford normalisation (I for 1): %d", c)
	}
	_, vv, vvb := raw("/api/v1/documents/verify/"+issued["verification_code"].(string), "")
	_ = vv
	var wd map[string]any
	_ = json.Unmarshal(vvb, &wd)
	if wd["valid"] != false || wd["status"] != "void" || wd["document"].(map[string]any)["voided_on"] != "2026-11-29" {
		t.Errorf("a withdrawn letter reports withdrawn: %s", vvb)
	}
	exec(`UPDATE documents SET verification_code = 'ABCD-EFGH' WHERE id = $1`, other["id"]) // a draft, even with a code, is never found
	var misses [][]byte
	for _, path := range []string{"/api/v1/documents/verify/ZZZZ-ZZZZ", "/api/v1/documents/verify/" + ctlCode + "?number=SKS/999/XI/2026", "/api/v1/documents/verify/ABCD-EFGH"} {
		c, _, body := raw(path, "")
		if c != 404 {
			t.Errorf("miss %s: %d", path, c)
		}
		misses = append(misses, body)
	}
	if !bytes.Equal(misses[0], misses[1]) || !bytes.Equal(misses[1], misses[2]) {
		t.Errorf("misses differ: %s | %s | %s", misses[0], misses[1], misses[2])
	}
	for _, bad := range []string{"ABC", "ABCD-EFGH-J", "UUUU-UUUU"} {
		if c, _, _ := raw("/api/v1/documents/verify/"+bad, ""); c != 422 {
			t.Errorf("malformed code %q: %d", bad, c)
		}
	}
	if code, _, _ := raw("/api/v1/documents/verify/pdf", ""); code != 422 && code != 401 {
		t.Errorf("the pdf word is not special as a code: %d", code)
	}

	// Register: filters, counts, search, isolation.
	code, list := do("GET", "/api/v1/documents?limit=3", "finance", nil)
	if code != 200 || len(list["data"].([]any)) != 3 || list["next_cursor"] == nil {
		t.Fatalf("list: %d %v", code, list)
	}
	cnt := list["counts"].(map[string]any)
	if cnt["draft"].(float64) < 1 || cnt["issued"].(float64) < 1 || cnt["void"] != float64(2) {
		t.Errorf("counts: %v", cnt)
	}
	if _, pg := do("GET", "/api/v1/documents?limit=3&cursor="+list["next_cursor"].(string), "finance", nil); len(pg["data"].([]any)) == 0 {
		t.Errorf("second page: %v", pg)
	}
	if _, q := do("GET", "/api/v1/documents?q=SKS/001&status=void", "doc", nil); len(q["data"].([]any)) != 1 {
		t.Errorf("search by number: %v", q["data"])
	}
	if _, q := do("GET", "/api/v1/documents?q=MRN-000812&type=control&status=issued", "doc", nil); len(q["data"].([]any)) != 1 {
		t.Errorf("search by MRN: %v", q["data"])
	}
	if _, q := do("GET", "/api/v1/documents?status=void", "doc", nil); q["counts"].(map[string]any)["issued"].(float64) < 1 {
		t.Errorf("counts ignore the status filter: %v", q["counts"])
	}
	if c, _ := do("GET", "/api/v1/documents?status=weird", "doc", nil); c != 422 {
		t.Errorf("bad status: %d", c)
	}
	if c, _ := do("GET", "/api/v1/documents", "pharmacist", nil); c != 403 {
		t.Errorf("pharmacist lists: %d", c)
	}
	if _, o := do("GET", "/api/v1/documents", "other-doc", nil); len(o["data"].([]any)) != 0 {
		t.Errorf("another facility lists: %v", o)
	}
	for _, tc := range []struct {
		m, p string
		body any
	}{{"GET", "", nil}, {"PUT", "", map[string]any{"content": sick}}, {"DELETE", "", nil}, {"POST", "/issue", pin}, {"POST", "/void", map[string]any{"reason": "abc"}}, {"POST", "/correct", nil}} {
		if c, _ := do(tc.m, "/api/v1/documents/"+sickID+tc.p, "other-doc", tc.body); c != 404 {
			t.Errorf("another facility %s %s: %d", tc.m, tc.p, c)
		}
	}
	for _, a := range []string{"document.create", "document.update", "document.delete", "document.issue", "document.void", "document.correct", "document.read", "document.list"} {
		if one(`SELECT count(*)::text FROM audit_logs WHERE action = $1 AND facility_id = $2`, a, fac) == "0" {
			t.Errorf("audit %s", a)
		}
	}
	if one(`SELECT count(*)::text FROM audit_logs WHERE action LIKE 'document.%' AND metadata::text ILIKE '%Rest at home%'`) != "0" {
		t.Error("letter content must not reach the audit log")
	}

	// Numbers are gap-free and unique under 50 parallel issues, and a code collision is retried.
	const total = 50
	ids := make([]string, total)
	for i := range ids {
		_, dd := create("doc", "health_cert", map[string]any{"purpose": "Kerja", "findings": "Baik", "conclusion": "healthy", "valid_days": 30}, "")
		ids[i] = dd["id"].(string)
	}
	// The PIN check counts attempts before it verifies (so parallel guesses cannot beat the lockout): mint the single-use tokens in a row.
	tokens := make([]string, total)
	for i := range tokens {
		tok, _, err := authSvc.VerifySigningPinFor(ctx, principals["doc"], "482916")
		if err != nil {
			t.Fatal(err)
		}
		tokens[i] = tok
	}
	var wg sync.WaitGroup
	numbers := make([]string, total)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c, out := issue("doc", ids[i], map[string]any{"signing_token": tokens[i]}); c == 200 {
				numbers[i], _ = out["number"].(string)
			} else {
				t.Errorf("parallel issue: %d %v", c, out)
			}
		}()
	}
	wg.Wait()
	sort.Strings(numbers)
	for i, nm := range numbers {
		// SKH/001 went to the health certificate of the PDF check.
		if want := fmt.Sprintf("SKH/%03d/XI/2026", i+2); nm != want {
			t.Fatalf("number %d = %q, want %q (gap or duplicate)", i, nm, want)
		}
	}
	codes := []string{"AAAA-AAAA", "AAAA-AAAA", "BBBB-BBBB"}
	next := 0
	st := documentsstore.New(pool).WithCodeGenerator(func() string { c := codes[min(next, len(codes)-1)]; next++; return c })
	svc2 := documentsservice.New(st, docPatients{stack.patients}, &docSigner{auth: authSvc, settings: settingsSvc}, au, documentsservice.WithClock(func() time.Time { return now }))
	for range 2 {
		dd, err := svc2.Create(ctx, principals["doc"], documentsservice.CreateInput{Type: "referral", PatientID: pat, Content: json.RawMessage(`{"facility":"RSU","unit":"Anak","diagnosis":"X","reason":"Y","summary":"Z"}`)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc2.Issue(ctx, principals["doc"], dd.ID, documentsservice.IssueInput{PIN: "482916"}); err != nil {
			t.Fatalf("issue with a colliding code: %v", err)
		}
	}
	if one(`SELECT count(DISTINCT verification_code)::text FROM documents WHERE type = 'referral' AND verification_code IN ('AAAA-AAAA', 'BBBB-BBBB')`) != "2" {
		t.Error("the colliding code was retried with a new one")
	}
}
