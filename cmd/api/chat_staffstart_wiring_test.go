package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"

	chatdomain "github.com/sangmul/medikmu-backend/internal/chat/domain"
	chathttp "github.com/sangmul/medikmu-backend/internal/chat/http"
	chatservice "github.com/sangmul/medikmu-backend/internal/chat/service"
	chatstore "github.com/sangmul/medikmu-backend/internal/chat/store"
	directoryservice "github.com/sangmul/medikmu-backend/internal/directory/service"
	directorystore "github.com/sangmul/medikmu-backend/internal/directory/store"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	familystore "github.com/sangmul/medikmu-backend/internal/family/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

type noticeLog struct{ got []chatdomain.Notice }

func (n *noticeLog) NewMessage(_ context.Context, x chatdomain.Notice) error {
	n.got = append(n.got, x)
	return nil
}

// TestChatStaffStart wires the staff path as main does and checks the privacy rule: a doctor may open a chat only with a patient
// of their own facility who linked the app and has a not cancelled booking or visit in the last 90 days or ahead. Every date is
// relative to the database clock.
func TestChatStaffStart(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	dirSvc := directoryservice.New(directorystore.New(pool), directorySlots{stack.schedule})
	familySvc := familyservice.New(familystore.New(pool))
	notices := &noticeLog{}
	svc := chatservice.New(chatstore.New(pool), chatDoctors{dirSvc}, chatMembers{familySvc}, chatBookings{stack.appointments, dirSvc}, au,
		chatservice.WithNotifier(notices), chatservice.WithStaffStart(chatStaffDoctors{dirSvc}, stack.links, stack.appointments))
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, chathttp.New(svc, verify).Mount)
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
	api := func(method, path, token string, body any) (int, map[string]any) {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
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
	facility := func(name string) string {
		return one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ($1, 'clinic', 'Jl. A', 'Jakarta', 'Asia/Jakarta', '+62217000001') RETURNING id::text`, name)
	}
	fac, fac2 := facility("Klinik Sehat"), facility("Klinik Lain")
	staff := func(token, email, f, role string, profile bool) string {
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Staf Uji') RETURNING id::text`, email)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role)
		if profile {
			exec(`INSERT INTO doctor_profiles (facility_id, user_id, specialty, bookable, listed_publicly) VALUES ($1, $2, 'pediatrics', true, true)`, f, id)
		}
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
		return id
	}
	docUser := staff("doc", "doc@x.test", fac, "doctor", true)
	staff("nurse", "nurse@x.test", fac, "nurse", false)
	staff("admin", "admin@x.test", fac, "admin", false)
	staff("outsider", "out@x.test", fac2, "doctor", true)

	n := 0
	// patient makes a record at the facility; linked also gives it an app account and member.
	patient := func(name string, linked bool) (patientID, userID, memberID string) {
		n++
		patientID = one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at) VALUES ($1, $2, $3, 'F', '2020-01-01', '0800', 'private', now()) RETURNING id::text`,
			fac, fmt.Sprintf("RM-%d", n), name)
		userID = one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Ibu Uji') RETURNING id::text`, fmt.Sprintf("p%d@x.test", n))
		memberID = one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, $2, 'child', 'F', '2020-01-01') RETURNING id::text`, userID, name)
		principals[fmt.Sprintf("parent%d", n)] = authctx.Principal{UserID: userID}
		if linked {
			exec(`INSERT INTO patient_links (family_member_id, patient_id, facility_id, user_id, created_via, consent_at, consent_version) VALUES ($1, $2, $3, $4, 'claim', now(), 'v1')`, memberID, patientID, fac, userID)
		}
		return
	}
	visit := func(patientID, status, offset string) {
		exec(`INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status) VALUES ($1, $2, $3, now() + $4::interval, 30, $5)`, fac, docUser, patientID, offset, status)
	}
	start := func(token, patientID string) (int, map[string]any) {
		return api("POST", "/api/v1/conversations", token, map[string]any{"patient_id": patientID})
	}

	unlinked, _, _ := patient("Tanpa Akun", false)
	visit(unlinked, "done", "-5 days")
	if code, m := start("doc", unlinked); code != 422 || errCode(m) != "no_patient_account" {
		t.Fatalf("no app account: %d %v", code, m)
	}
	noVisit, _, _ := patient("Tanpa Janji", true)
	if code, m := start("doc", noVisit); code != 403 || errCode(m) != "no_recent_booking" {
		t.Fatalf("no booking: %d %v", code, m)
	}
	visit(noVisit, "cancelled", "-5 days")
	visit(noVisit, "cancelled", "+3 days")
	visit(noVisit, "done", "-120 days")
	if code, m := start("doc", noVisit); code != 403 || errCode(m) != "no_recent_booking" {
		t.Fatalf("cancelled and old bookings only: %d %v", code, m)
	}

	ok, okUser, okMember := patient("Salsabila", true)
	visit(ok, "done", "-30 days")
	if code, m := start("nurse", ok); code != 403 || errCode(m) != "forbidden" {
		t.Fatalf("nurse: %d %v", code, m)
	}
	if code, m := start("admin", ok); code != 403 {
		t.Fatalf("admin: %d %v", code, m)
	}
	if code, m := start("parent3", ok); code != 422 {
		t.Fatalf("a patient account cannot use the staff path (it still needs doctor_id and family_member_id): %d %v", code, m)
	}
	if code, m := start("outsider", ok); code != 422 || errCode(m) != "no_patient_account" {
		t.Fatalf("another facility's doctor must not see the record: %d %v", code, m)
	}
	if code, m := start("doc", "not-a-uuid"); code != 404 || errCode(m) != "patient_not_found" {
		t.Fatalf("malformed id: %d %v", code, m)
	}
	if len(notices.got) != 0 {
		t.Fatalf("refusals must not notify: %v", notices.got)
	}
	code, conv := start("doc", ok)
	if code != 201 || conv["status"] != "open" || conv["can_send"] != true {
		t.Fatalf("start: %d %v", code, conv)
	}
	id := conv["id"].(string)
	if p, _ := conv["patient"].(map[string]any); p["id"] != ok || p["user_id"] != okUser {
		t.Errorf("patient: %v", p)
	}
	if code, again := start("doc", ok); code != 200 || again["id"] != id {
		t.Fatalf("idempotent: %d %v", code, again)
	}
	if len(notices.got) != 1 || notices.got[0].ToUserID != okUser || notices.got[0].ConversationID != id || notices.got[0].MemberID != okMember {
		t.Fatalf("notices = %+v", notices.got)
	}
	// The same conversation is what the patient app lists.
	_, list := api("GET", "/api/v1/conversations", "parent3", nil)
	items, _ := list["conversations"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != id {
		t.Fatalf("patient's list: %v", list)
	}
	if d, _ := items[0].(map[string]any)["doctor"].(map[string]any); d["name"] != "Staf Uji" {
		t.Errorf("doctor as the app sees it: %v", d)
	}
	var audits int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action = 'conversation.start' AND resource_id = $2 AND patient_id = $3 AND actor_id = $4`, fac, id, ok, docUser).Scan(&audits); err != nil || audits != 2 {
		t.Fatalf("conversation.start audit rows = %d, %v", audits, err)
	}

	// A booking from the app that is not checked in has no record id yet: it counts through the family member, and a future one counts.
	future, _, futureMember := patient("Belum Check-in", true)
	exec(`INSERT INTO appointments (facility_id, doctor_user_id, requested_patient, booked_by_user_id, family_member_id, starts_at, minutes, status, source)
		VALUES ($1, $2, '{"full_name":"x"}', (SELECT user_id FROM family_members WHERE id = $3), $3, now() + interval '2 days', 30, 'booked', 'booking')`, fac, docUser, futureMember)
	if code, m := start("doc", future); code != 201 {
		t.Fatalf("upcoming app booking: %d %v", code, m)
	}
}
