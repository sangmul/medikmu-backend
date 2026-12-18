package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	linkshttp "github.com/sangmul/medikmu-backend/internal/links/http"
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// TestPatientLinksEndToEnd wires the links as main does: a family member claims a clinic record, the front desk links a
// booking's member at check-in, and the patient detail shows `linked` without ever saying to whom.
func TestPatientLinksEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{},
		patientshttp.New(stack.patients, verify).Mount,
		linkshttp.New(stack.links, verify).Mount)

	one := func(q string, args ...any) string {
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	fac := one(`INSERT INTO facilities (name, kind, address, city, timezone) VALUES ('Klinik Sehat Bersama', 'clinic', 'Jl. Kemang', 'Jakarta Selatan', 'Asia/Jakarta') RETURNING id::text`)
	facB := one(`INSERT INTO facilities (name, kind, address, timezone) VALUES ('Klinik Lain', 'clinic', 'Jl. Lain', 'Asia/Jakarta') RETURNING id::text`)
	staff := func(email, role, facility string) string {
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Staf') RETURNING id::text`, email)
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, facility, role); err != nil {
			t.Fatal(err)
		}
		principals[email] = authctx.Principal{UserID: id, FacilityID: facility, Role: role}
		return id
	}
	doctor := staff("doc@x.test", "doctor", fac)
	staff("desk@x.test", "staff", fac)
	staff("phar@x.test", "pharmacist", fac)
	staff("other@x.test", "admin", facB)
	account := func(token string) (user, member string) {
		user = one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Pengguna') RETURNING id::text`, token+"@x.test")
		member = one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Salsabila', 'child', 'F', '2024-08-14') RETURNING id::text`, user)
		principals[token] = authctx.Principal{UserID: user}
		return user, member
	}
	userA, memA := account("a")
	_, memB := account("b")
	patient := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-000231', 'Salsabila Nur', 'F', '2024-08-14', '081234565566', 'private', now()) RETURNING id::text`, fac)

	do := func(method, path, token string, body any) (int, map[string]any, string, map[string][]string) {
		var rd *strings.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = strings.NewReader(string(raw))
		} else {
			rd = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m, rec.Body.String(), rec.Header()
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}
	claimBody := func(method, value string) map[string]any {
		return map[string]any{"facility_id": fac, "mrn": "RM-000231", "birth_date": "2024-08-14", "verification": map[string]any{"method": method, "value": value}}
	}
	linked := func() any {
		_, m, _, _ := do("GET", "/api/v1/patients/"+patient, "desk@x.test", nil)
		return m["linked"]
	}
	if linked() != false {
		t.Fatalf("a new record is not linked: %v", linked())
	}

	// Claim errors are identical whichever part is wrong.
	var bodies []string
	for i, b := range []map[string]any{
		claimBody("phone_last4", "0000"),
		func() map[string]any { c := claimBody("phone_last4", "5566"); c["mrn"] = "RM-999999"; return c }(),
		func() map[string]any { c := claimBody("phone_last4", "5566"); c["birth_date"] = "2020-01-01"; return c }(),
		func() map[string]any { c := claimBody("phone_last4", "5566"); c["facility_id"] = facB; return c }(),
	} {
		code, m, raw, _ := do("POST", "/api/v1/family-members/"+memA+"/patient-links", "a", b)
		if code != 404 || errCode(m) != "link_not_found" {
			t.Fatalf("mismatch %d: %d %s", i, code, raw)
		}
		bodies = append(bodies, raw)
	}
	for _, b := range bodies[1:] {
		if b != bodies[0] {
			t.Errorf("claim errors differ: %q vs %q", b, bodies[0])
		}
	}
	if code, m, _, _ := do("POST", "/api/v1/family-members/"+memB+"/patient-links", "a", claimBody("phone_last4", "5566")); code != 404 || errCode(m) != "family_member_not_found" {
		t.Errorf("another account's member: %d %v", code, m)
	}
	if code, m, _, _ := do("POST", "/api/v1/family-members/"+memA+"/patient-links", "desk@x.test", claimBody("phone_last4", "5566")); code != 403 {
		t.Errorf("staff claim: %d %v", code, m)
	}

	// The correct claim (the fifth attempt of the hour), then the rate limit.
	code, m, raw, _ := do("POST", "/api/v1/family-members/"+memA+"/patient-links", "a", claimBody("phone_last4", "5566"))
	if code != 201 || m["status"] != "active" || m["created_via"] != "claim" || m["mrn"] != "RM-000231" {
		t.Fatalf("claim: %d %s", code, raw)
	}
	linkID := m["id"].(string)
	if code, m, _, h := do("POST", "/api/v1/family-members/"+memA+"/patient-links", "a", claimBody("phone_last4", "5566")); code != 429 || errCode(m) != "rate_limited" || len(h["Retry-After"]) == 0 {
		t.Errorf("sixth attempt: %d %v %v", code, m, h)
	}
	if linked() != true {
		t.Error("the record shows linked")
	}
	_, _, rawPatient, _ := do("GET", "/api/v1/patients/"+patient, "desk@x.test", nil)
	if strings.Contains(rawPatient, userA) || strings.Contains(rawPatient, memA) {
		t.Error("the patient detail names the account")
	}
	if code, m, _, _ := do("GET", "/api/v1/family-members/"+memA+"/patient-links", "a", nil); code != 200 || len(m["data"].([]any)) != 1 {
		t.Errorf("list: %d %v", code, m)
	} else if f := m["data"].([]any)[0].(map[string]any)["facility"].(map[string]any); f["address"] != "Jakarta Selatan" {
		t.Errorf("facility: %v", f)
	}
	if code, _, _, _ := do("GET", "/api/v1/family-members/"+memA+"/patient-links", "b", nil); code != 404 {
		t.Errorf("stranger lists: %d", code)
	}
	if code, _, _, _ := do("DELETE", "/api/v1/family-members/"+memA+"/patient-links/"+linkID, "b", nil); code != 404 {
		t.Errorf("stranger unlinks: %d", code)
	}
	if code, _, _, _ := do("DELETE", "/api/v1/family-members/"+memA+"/patient-links/"+linkID, "a", nil); code != 204 {
		t.Errorf("unlink: %d", code)
	}
	if code, m, _, _ := do("DELETE", "/api/v1/family-members/"+memA+"/patient-links/"+linkID, "a", nil); code != 404 || errCode(m) != "link_not_found" {
		t.Errorf("unlink twice: %d %v", code, m)
	}
	if linked() != false {
		t.Error("unlinked")
	}

	// Clinic code: staff issue it, the family claims with it, the clinic unlinks again.
	if code, _, _, _ := do("POST", "/api/v1/patients/"+patient+"/link-codes", "phar@x.test", nil); code != 403 {
		t.Errorf("pharmacist code: %d", code)
	}
	if code, _, _, _ := do("POST", "/api/v1/patients/"+patient+"/link-codes", "other@x.test", nil); code != 404 {
		t.Errorf("other facility's code: %d", code)
	}
	code, m, raw, _ = do("POST", "/api/v1/patients/"+patient+"/link-codes", "desk@x.test", nil)
	if code != 201 || len(m["code"].(string)) != 9 {
		t.Fatalf("code: %d %s", code, raw)
	}
	userC, memC := account("c")
	_ = userC
	if code, m, raw, _ := do("POST", "/api/v1/family-members/"+memC+"/patient-links", "c", claimBody("clinic_code", m["code"].(string))); code != 201 || m["created_via"] != "claim" {
		t.Fatalf("claim with the code: %d %s", code, raw)
	}
	if code, m, _, _ := do("POST", "/api/v1/family-members/"+memB+"/patient-links", "b", claimBody("phone_last4", "5566")); code != 409 || errCode(m) != "patient_already_linked" {
		t.Errorf("claimed by another: %d %v", code, m)
	}
	if code, _, _, _ := do("DELETE", "/api/v1/patients/"+patient+"/link", "other@x.test", nil); code != 404 {
		t.Errorf("another facility unlinks: %d", code)
	}
	if code, _, _, _ := do("DELETE", "/api/v1/patients/"+patient+"/link", "desk@x.test", nil); code != 204 {
		t.Errorf("clinic unlink: %d", code)
	}
	if linked() != false {
		t.Error("clinic unlinked")
	}

	// Link at check-in: a booking from the app, a new record created at the desk with consent.
	res, err := stack.appointments.Book(ctx, appointmentsservice.BookInput{FacilityID: fac, ActorID: userA, ActorRole: "patient", DoctorID: doctor,
		Requested:      &appointmentsdomain.RequestedPatient{FullName: "Salsabila Nur", BirthDate: "2024-08-14", Sex: "F", FamilyMemberID: memA},
		FamilyMemberID: memA, StartsAt: time.Now().Add(48 * time.Hour).Truncate(time.Minute), Minutes: 30, Source: appointmentsdomain.SourceBooking})
	if err != nil {
		t.Fatal(err)
	}
	appt := res.Appointment.ID
	create := map[string]any{"full_name": "Salsabila Nur", "sex": "F", "birth_date": "2024-08-14", "phone": "081234565566", "payment_type": "private", "guardian_name": "Ibu Retno", "guardian_relation": "mother"}
	if code, m, _, _ := do("POST", "/api/v1/appointments/"+appt+"/link-patient", "desk@x.test", map[string]any{"create": create}); code != 422 || errCode(m) != "consent_required" {
		t.Errorf("no consent: %d %v", code, m)
	}
	if code, m, _, _ := do("POST", "/api/v1/appointments/"+appt+"/link-patient", "phar@x.test", map[string]any{"patient_id": patient, "consent": true}); code != 403 {
		t.Errorf("pharmacist: %d %v", code, m)
	}
	if code, _, _, _ := do("POST", "/api/v1/appointments/"+appt+"/link-patient", "other@x.test", map[string]any{"patient_id": patient, "consent": true}); code != 404 {
		t.Errorf("other facility: %d", code)
	}
	create["consent"] = true
	code, m, raw, _ = do("POST", "/api/v1/appointments/"+appt+"/link-patient", "desk@x.test", map[string]any{"create": create})
	if code != 200 || m["appointment_id"] != appt || m["patient_id"] == "" || m["link_id"] == "" {
		t.Fatalf("link at check-in: %d %s", code, raw)
	}
	newPatient := m["patient_id"].(string)
	if got := one(`SELECT patient_id::text FROM appointments WHERE id = $1`, appt); got != newPatient {
		t.Errorf("appointment patient: %s", got)
	}
	if got := one(`SELECT created_via FROM patient_links WHERE patient_id = $1 AND status = 'active'`, newPatient); got != "check_in" {
		t.Errorf("created_via: %s", got)
	}
	if got := one(`SELECT user_id::text FROM patient_links WHERE patient_id = $1 AND status = 'active'`, newPatient); got != userA {
		t.Errorf("the link belongs to the booking account: %s", got)
	}
	// The member now sees the new record, and a second link of the same booking is refused.
	if code, m, _, _ := do("GET", "/api/v1/family-members/"+memA+"/patient-links", "a", nil); code != 200 || len(m["data"].([]any)) != 1 {
		t.Errorf("list after check-in link: %d %v", code, m)
	}
	if code, m, _, _ := do("POST", "/api/v1/appointments/"+appt+"/link-patient", "desk@x.test", map[string]any{"patient_id": patient, "consent": true}); code != 409 && code != 422 {
		t.Errorf("a second record for the same member and facility: %d %v", code, m)
	}

	// Audit rows carry ids and enums only.
	rows, err := pool.Query(ctx, `SELECT action, coalesce(metadata::text, '') FROM audit_logs WHERE action LIKE 'patient_link.%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]int{}
	for rows.Next() {
		var action, meta string
		if err := rows.Scan(&action, &meta); err != nil {
			t.Fatal(err)
		}
		seen[action]++
		for _, banned := range []string{"5566", "RM-000231", "Salsabila", "081234565566"} {
			if strings.Contains(meta, banned) {
				t.Errorf("audit %s holds %q", action, banned)
			}
		}
	}
	if seen["patient_link.create"] != 3 || seen["patient_link.revoke"] != 2 || seen["patient_link.code_create"] != 1 {
		t.Errorf("audit actions: %v", seen)
	}
}
