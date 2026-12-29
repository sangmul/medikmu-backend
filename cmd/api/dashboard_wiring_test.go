package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	billingstore "github.com/sangmul/medikmu-backend/internal/billing/store"
	dashboardhttp "github.com/sangmul/medikmu-backend/internal/dashboard/http"
	dashboardservice "github.com/sangmul/medikmu-backend/internal/dashboard/service"
	dashboardstore "github.com/sangmul/medikmu-backend/internal/dashboard/store"
	inpatientservice "github.com/sangmul/medikmu-backend/internal/inpatient/service"
	inpatientstore "github.com/sangmul/medikmu-backend/internal/inpatient/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

type fakeRevenue struct{ today, lastWeek int64 }

func (f fakeRevenue) Collected(_ context.Context, _ string, from, _ time.Time) (int64, error) {
	if from.Before(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		return f.lastWeek, nil
	}
	return f.today, nil
}

func TestDashboardEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	clock := time.Date(2026, 12, 2, 3, 12, 0, 0, time.UTC) // 10:12 WIB, a Wednesday
	svc := dashboardservice.New(dashboardstore.New(pool), au, dashboardservice.WithClock(func() time.Time { return clock }), dashboardservice.WithRevenue(fakeRevenue{12400000, 11000000}),
		dashboardservice.WithInpatient(dashboardInpatient{inpatientservice.New(inpatientstore.New(pool), nil, au, inpatientservice.WithAdmissions(inpatientstore.New(pool), nil, nil))}))
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, dashboardhttp.New(svc, verify).Mount)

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
	facility := func(name, kind, tz string) string {
		return one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ($1, $2, 'Jl. A', 'Jakarta', $3, '+62217000001') RETURNING id::text`, name, kind, tz)
	}
	n := 0
	person := func(token, f, role, name string) string {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("u%d@x.test", n), name)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
		return id
	}
	patient := func(f, name string) string {
		n++
		return one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
			VALUES ($1, $2, $3, 'M', '2020-06-01', '081200000001', 'private', now()) RETURNING id::text`, f, fmt.Sprintf("RM-%d", n), name)
	}
	visit := func(f, doc, pat, status, startsAt string, checkedIn, inRoom string) string {
		return one(`INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status, kind, source, checked_in_at, in_room_at)
			VALUES ($1, $2, $3, $4::timestamptz, 15, $5, 'inperson', 'staff', NULLIF($6, '')::timestamptz, NULLIF($7, '')::timestamptz) RETURNING id::text`, f, doc, pat, startsAt, status, checkedIn, inRoom)
	}

	facA := facility("Klinik Sehat", "clinic", "Asia/Jakarta")
	facB := facility("Klinik Lain", "clinic", "Asia/Jakarta")
	admin := person("admin", facA, "admin", "Admin A")
	person("doc", facA, "doctor", "dr. Anindya")
	docA := principals["doc"].UserID
	docB := person("docB", facA, "doctor", "dr. Budi")
	docC := person("docC", facA, "doctor", "dr. Citra")
	docOff := person("docOff", facA, "doctor", "dr. Dani")
	_ = admin
	person("nurse", facA, "nurse", "Perawat")
	person("staff", facA, "staff", "Staf")
	person("finance", facA, "finance", "Kasir")
	person("pharmacist", facA, "pharmacist", "Apoteker")
	person("otherStaff", facB, "staff", "Staf B")
	person("otherAdmin", facB, "admin", "Admin B")
	for id, sp := range map[string]string{docA: "pediatrics", docB: "general_practice", docC: "general_practice", docOff: "general_practice"} {
		exec(`INSERT INTO doctor_profiles (facility_id, user_id, specialty) VALUES ($1, $2, $3)`, facA, id, sp)
	}
	// Wednesday is weekday 3. docA works 08-12 and 13-17, docB 08-10 and 11-15 (a gap at 10:12), docC is on leave, docOff has no hours.
	hours := func(doc, from, to string) {
		exec(`INSERT INTO doctor_hours (facility_id, user_id, weekday, start_time, end_time) VALUES ($1, $2, 3, $3, $4)`, facA, doc, from, to)
	}
	hours(docA, "08:00", "12:00")
	hours(docA, "13:00", "17:00")
	hours(docB, "08:00", "10:00")
	hours(docB, "11:00", "15:00")
	hours(docC, "08:00", "12:00")
	exec(`INSERT INTO doctor_leaves (facility_id, user_id, from_date, to_date, type) VALUES ($1, $2, '2026-12-01', '2026-12-03', 'annual')`, facA, docC)

	p1, p2, p3 := patient(facA, "Kenzo Pratama"), patient(facA, "Rendra Wijaya"), patient(facA, "Dewi Anggraini")
	visit(facA, docA, p1, "done", "2026-12-02T01:00:00Z", "2026-12-02T00:50:00Z", "2026-12-02T00:55:00Z")
	vWait := visit(facA, docA, p2, "waiting", "2026-12-02T01:20:00Z", "2026-12-02T01:10:00Z", "")
	vBack := visit(facA, docA, p3, "back_from_lab", "2026-12-02T02:20:00Z", "2026-12-02T02:10:00Z", "")
	visit(facA, docA, p1, "booked", "2026-12-02T03:20:00Z", "", "")
	vRoom := visit(facA, docA, p2, "in_room", "2026-12-02T03:40:00Z", "2026-12-02T03:00:00Z", "2026-12-02T03:10:00Z")
	visit(facA, docA, p3, "cancelled", "2026-12-02T04:00:00Z", "", "")
	visit(facA, docA, p1, "done", "2026-12-01T02:00:00Z", "", "")   // Tuesday
	visit(facA, docA, p1, "done", "2026-12-04T02:00:00Z", "", "")   // Friday
	visit(facA, docA, p1, "booked", "2026-12-06T02:00:00Z", "", "") // Sunday: outside the Monday to Saturday week
	visit(facA, docB, p2, "waiting", "2026-12-02T02:50:00Z", "2026-12-02T02:40:00Z", "")
	visit(facA, docC, p3, "at_lab", "2026-12-02T04:00:00Z", "2026-12-02T03:00:00Z", "")
	visit(facA, docA, p1, "done", "2026-11-25T02:00:00Z", "2026-11-25T01:50:00Z", "") // the same weekday last week
	visit(facA, docA, p1, "done", "2026-11-25T02:20:00Z", "2026-11-25T02:10:00Z", "")
	exec(`INSERT INTO visit_vitals (facility_id, appointment_id, patient_id, weight_kg) VALUES ($1, $2, $3, 20)`, facA, vWait, p2)

	// Labs: two results to review (one abnormal), one reviewed; two samples waiting (one urgent and the patient waits).
	order := func(f, pat, by, priority string, wait bool) string {
		return one(`INSERT INTO lab_orders (facility_id, order_number, patient_id, ordered_by, priority, destination, wait_for_visit, ordered_at)
			VALUES ($1, 'LO-'||substr(gen_random_uuid()::text, 1, 8), $2, $3, $4, 'internal', $5, '2026-12-02T01:00:00Z') RETURNING id::text`, f, pat, by, priority, wait)
	}
	result := func(f, ord, pat, test, status, flag string, reviewed bool) {
		exec(`INSERT INTO lab_results (facility_id, order_id, patient_id, test_code, accession, status, flag, resulted_at, reviewed_by, reviewed_at)
			VALUES ($1, $2, $3, $4, 'AC-'||substr(gen_random_uuid()::text, 1, 8), $5, NULLIF($6, ''), CASE WHEN $5 = 'resulted' THEN '2026-12-02T02:00:00Z'::timestamptz END,
			CASE WHEN $7 THEN $8::uuid END, CASE WHEN $7 THEN now() END)`, f, ord, pat, test, status, flag, reviewed, docA)
	}
	o1 := order(facA, p1, docA, "routine", false)
	result(facA, o1, p1, "CBC", "resulted", "abnormal", false)
	result(facA, o1, p1, "CRP", "resulted", "normal", false)
	result(facA, o1, p1, "GLUCOSE", "resulted", "abnormal", true)
	o2 := order(facA, p2, docA, "urgent", true)
	result(facA, o2, p2, "CBC", "waiting_for_sample", "", false)
	o3 := order(facA, p3, docA, "routine", false)
	result(facA, o3, p3, "CRP", "waiting_for_sample", "", false)

	// Notes to sign: two drafts (one from yesterday), one signed.
	for _, c := range []struct{ status, at string }{{"draft", "2026-12-02T01:30:00Z"}, {"draft", "2026-12-01T05:00:00Z"}, {"signed", "2026-12-01T05:00:00Z"}} {
		exec(`INSERT INTO encounters (facility_id, patient_id, doctor_user_id, specialty, status, created_at, signed_at, signed_by)
			VALUES ($1, $2, $3, 'pediatrics', $4, $5::timestamptz, CASE WHEN $4 = 'signed' THEN now() END, CASE WHEN $4 = 'signed' THEN $3::uuid END)`, facA, p1, docA, c.status, c.at)
	}
	// Diagnoses this month: J06.9 twice (one more removed), A09 once, a working one without a code; one from last month.
	dx := func(code, title, created string, removed bool) {
		exec(`INSERT INTO diagnoses (facility_id, patient_id, code, title, since, added_by, created_at, removed_at)
			VALUES ($1, $2, NULLIF($3, ''), $4, '2026-11-01', $5, $6::timestamptz, CASE WHEN $7 THEN now() END)`, facA, p1, code, title, docA, created, removed)
	}
	dx("J06.9", "Acute upper respiratory infection", "2026-12-01T01:00:00Z", false)
	dx("J06.9", "Acute upper respiratory infection", "2026-12-02T01:00:00Z", false)
	dx("J06.9", "Acute upper respiratory infection", "2026-12-02T02:00:00Z", true)
	dx("A09", "Acute gastroenteritis", "2026-12-01T01:00:00Z", false)
	dx("", "Demam", "2026-12-02T01:00:00Z", false)
	dx("A09", "Acute gastroenteritis", "2026-11-20T01:00:00Z", false)

	get := func(token, query string, inm string) (int, map[string]any, string) {
		req := httptest.NewRequest("GET", "/api/v1/dashboard/stats"+query, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if inm != "" {
			req.Header.Set("If-None-Match", inm)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m, rec.Header().Get("ETag")
	}
	num := func(m map[string]any, path ...string) float64 {
		var cur any = m
		for _, k := range path {
			mm, ok := cur.(map[string]any)
			if !ok {
				t.Fatalf("path %v: %v is not an object", path, cur)
			}
			cur = mm[k]
		}
		f, ok := cur.(float64)
		if !ok {
			t.Fatalf("path %v: %v is not a number", path, cur)
		}
		return f
	}

	// Doctor view.
	code, d, _ := get("doc", "", "")
	if code != 200 || d["view"] != "doctor" || d["date"] != "2026-12-02" || d["timezone"] != "Asia/Jakarta" {
		t.Fatalf("doctor view: %d %v", code, d)
	}
	if num(d, "patients_today") != 5 || num(d, "seen") != 1 || num(d, "left") != 4 {
		t.Errorf("doctor counts: %v", d)
	}
	next := d["next_patient"].(map[string]any)
	if next["visit_id"] != vBack || next["patient_name"] != "Dewi Anggraini" || next["time"] != "09:20" || next["status"] != "back_from_lab" || next["minutes_until"].(float64) != 0 {
		t.Errorf("a patient back from the lab goes first: %v", next)
	}
	if d["in_room_visit_id"] != vRoom {
		t.Errorf("in room: %v", d["in_room_visit_id"])
	}
	if num(d, "lab_results_to_review", "total") != 2 || num(d, "lab_results_to_review", "abnormal") != 1 {
		t.Errorf("labs to review: %v", d["lab_results_to_review"])
	}
	if num(d, "notes_to_sign", "total") != 2 || num(d, "notes_to_sign", "older_than_today") != 1 {
		t.Errorf("notes to sign: %v", d["notes_to_sign"])
	}
	week := d["week"].([]any)
	var counts []int
	for i, w := range week {
		counts = append(counts, int(w.(map[string]any)["count"].(float64)))
		if want := []string{"2026-11-30", "2026-12-01", "2026-12-02", "2026-12-03", "2026-12-04", "2026-12-05"}[i]; w.(map[string]any)["date"] != want {
			t.Errorf("week day %d: %v", i, w)
		}
	}
	if fmt.Sprint(counts) != "[0 1 5 0 1 0]" || len(week) != 6 {
		t.Errorf("week counts (cancelled and Sunday excluded): %v", counts)
	}
	top := d["top_diagnoses_month"].([]any)
	if len(top) != 3 || top[0].(map[string]any)["code"] != "J06.9" || top[0].(map[string]any)["count"].(float64) != 2 {
		t.Errorf("top diagnoses (a removed one and last month do not count): %v", top)
	}
	// The next patient without a lab return: waiting before booked.
	exec(`UPDATE appointments SET status = 'done' WHERE id = $1`, vBack)
	clock = clock.Add(31 * time.Second)
	_, d, _ = get("doc", "", "")
	if nx := d["next_patient"].(map[string]any); nx["visit_id"] != vWait {
		t.Errorf("waiting goes before booked, by time: %v", nx)
	}
	exec(`UPDATE appointments SET status = 'in_room' WHERE id = $1`, vWait) // keep a stable fixture for the rest
	exec(`UPDATE appointments SET status = 'back_from_lab' WHERE id = $1`, vBack)
	exec(`UPDATE appointments SET status = 'waiting' WHERE id = $1`, vWait)
	clock = clock.Add(31 * time.Second)

	// Queue view: nurse sees the lab worklist, front desk does not.
	code, q, _ := get("nurse", "", "")
	if code != 200 || q["view"] != "queue" || num(q, "still_to_arrive") != 1 || num(q, "waiting") != 2 || num(q, "at_lab") != 1 || num(q, "vitals_needed") != 2 || num(q, "seen_today") != 1 {
		t.Errorf("queue: %d %v", code, q)
	}
	// still_to_arrive: the booked visit of docA today (the Sunday one is another day).
	if num(q, "lab_worklist", "pending") != 2 || num(q, "lab_worklist", "urgent") != 1 || num(q, "lab_worklist", "patient_waiting") != 1 {
		t.Errorf("lab worklist: %v", q["lab_worklist"])
	}
	_, q, _ = get("staff", "", "")
	if q["view"] != "queue" || num(q, "lab_worklist", "pending") != 0 || num(q, "waiting") != 2 {
		t.Errorf("front desk: %v", q)
	}

	// Clinic view.
	code, c, _ := get("admin", "", "")
	if code != 200 || c["view"] != "clinic" || c["facility_name"] != "Klinik Sehat" {
		t.Fatalf("clinic: %d %v", code, c)
	}
	if num(c, "visits_today") != 6 || num(c, "visits_vs_last_week_pct") != 200 || num(c, "waiting_now") != 2 || num(c, "avg_wait_minutes") != 8 {
		t.Errorf("clinic numbers: %v", c)
	}
	if num(c, "doctors_on_duty", "on_duty") != 1 || num(c, "doctors_on_duty", "scheduled") != 2 {
		t.Errorf("doctors on duty: %v", c["doctors_on_duty"])
	}
	if num(c, "revenue_today_idr", "total") != 12400000 || num(c, "revenue_today_idr", "vs_last_week_pct") != 13 || c["stock_attention"] != nil {
		t.Errorf("revenue: %v", c["revenue_today_idr"])
	}
	if hours := fmt.Sprint(c["visits_by_hour"]); hours != "[map[count:1 hour:7] map[count:1 hour:8] map[count:2 hour:9] map[count:2 hour:10]]" || num(c, "peak_hour") != 9 {
		t.Errorf("visits by hour: %v peak %v", hours, c["peak_hour"])
	}
	states := map[string]string{}
	booked := map[string]float64{}
	for _, row := range c["doctors"].([]any) {
		m := row.(map[string]any)
		states[m["full_name"].(string)], booked[m["full_name"].(string)] = m["state"].(string), m["booked_pct"].(float64)
	}
	if fmt.Sprint(states) != "map[dr. Anindya:in_room dr. Budi:break dr. Citra:off_today dr. Dani:off_today]" {
		t.Errorf("doctor states: %v", states)
	}
	if booked["dr. Anindya"] != 16 || booked["dr. Budi"] != 4 || booked["dr. Citra"] != 0 || booked["dr. Dani"] != 0 {
		t.Errorf("booked_pct (booked minutes over working minutes): %v", booked)
	}
	if got := fmt.Sprint(c["waiting_by_service"]); got != "[map[load_pct:20 service:general_practice waiting:1] map[load_pct:20 service:pediatrics waiting:1]]" {
		t.Errorf("waiting by service: %s", got)
	}
	// An admin can look at the doctor and queue views, not at the others.
	if code, v, _ := get("admin", "?view=doctor&doctor_id="+docA, ""); code != 200 || v["view"] != "doctor" || num(v, "patients_today") != 5 {
		t.Errorf("admin as doctor: %d %v", code, v)
	}
	if code, v, _ := get("admin", "?view=queue", ""); code != 200 || v["view"] != "queue" {
		t.Errorf("admin as queue: %d %v", code, v)
	}
	for _, tc := range []struct {
		token, query string
		want         int
	}{
		{"admin", "?view=doctor", 422}, {"admin", "?view=doctor&doctor_id=" + principals["otherStaff"].UserID, 404}, {"admin", "?view=pharmacy", 403},
		{"admin", "?view=nonsense", 422}, {"admin", "?date=2026-12-01", 422}, {"admin", "?date=yesterday", 422},
		{"doc", "?view=queue", 403}, {"doc", "?view=clinic", 403}, {"nurse", "?view=doctor", 403}, {"finance", "", 403}, {"finance", "?view=queue", 403}, {"", "", 401},
	} {
		if code, _, _ := get(tc.token, tc.query, ""); code != tc.want {
			t.Errorf("%s %s: %d, want %d", tc.token, tc.query, code, tc.want)
		}
	}
	if code, _, _ := get("admin", "?date=2026-12-02", ""); code != 200 {
		t.Errorf("today by date: %d", code)
	}

	// Isolation: facility B sees none of facility A.
	_, q, _ = get("otherStaff", "", "")
	if num(q, "waiting") != 0 || num(q, "seen_today") != 0 || num(q, "still_to_arrive") != 0 || num(q, "vitals_needed") != 0 {
		t.Errorf("facility B sees facility A: %v", q)
	}
	_, c, _ = get("otherAdmin", "", "")
	if num(c, "visits_today") != 0 || len(c["doctors"].([]any)) != 0 || c["avg_wait_minutes"] != nil || c["peak_hour"] != nil {
		t.Errorf("facility B clinic: %v", c)
	}

	// Cache and ETag: a change inside 30 seconds is not visible; after it, it is, with a new ETag.
	_, q1, etag := get("nurse", "", "")
	if etag == "" {
		t.Fatal("no ETag")
	}
	if code, _, _ := get("nurse", "", etag); code != 304 {
		t.Errorf("If-None-Match: %d", code)
	}
	exec(`UPDATE appointments SET status = 'done' WHERE id = $1`, vWait)
	clock = clock.Add(10 * time.Second)
	_, q2, etag2 := get("nurse", "", "")
	if etag2 != etag || fmt.Sprint(q1) != fmt.Sprint(q2) {
		t.Errorf("the 30 second cache: %v vs %v", q1, q2)
	}
	clock = clock.Add(25 * time.Second)
	_, q3, etag3 := get("nurse", "", etag)
	if etag3 == etag || num(q3, "waiting") != 1 || num(q3, "seen_today") != 2 {
		t.Errorf("after the cache: %v %s", q3, etag3)
	}
	if code, _, _ := get("nurse", "", etag3); code != 304 {
		t.Errorf("fresh ETag: %d", code)
	}

	// Audit: one row per call (cached or not), the view only, and no patient name anywhere outside the doctor view.
	if one(`SELECT count(*)::text FROM audit_logs WHERE action = 'dashboard.read' AND facility_id = $1`, facA) == "0" {
		t.Error("no dashboard.read audit row")
	}
	if one(`SELECT count(*)::text FROM audit_logs WHERE action = 'dashboard.read' AND resource = 'dashboard' AND actor_id = $1`, principals["nurse"].UserID) != "6" {
		t.Errorf("nurse audit rows: %s", one(`SELECT count(*)::text FROM audit_logs WHERE action = 'dashboard.read' AND actor_id = $1`, principals["nurse"].UserID))
	}
	if one(`SELECT count(*)::text FROM audit_logs WHERE action = 'dashboard.read' AND (metadata::text ILIKE '%Kenzo%' OR metadata::text ILIKE '%Dewi%')`) != "0" {
		t.Error("a patient name reached the audit log")
	}
	for _, tok := range []string{"nurse", "staff", "admin"} {
		_, body, _ := get(tok, "", "")
		raw, _ := json.Marshal(body)
		if strings.Contains(string(raw), "Kenzo") || strings.Contains(string(raw), "Dewi") || strings.Contains(string(raw), "Rendra") {
			t.Errorf("%s sees a patient name: %s", tok, raw)
		}
	}

	// Pharmacy: prescriptions addressed to the pharmacy, by stage; the pharmacist and the pharmacy's admin get this view.
	pharm := facility("Apotek Sehat", "pharmacy", "Asia/Jakarta")
	person("pharmAdmin", pharm, "admin", "Admin Apotek")
	person("pharmacist2", pharm, "pharmacist", "Apoteker 2")
	rx := 0
	script := func(status, updated string) {
		rx++
		exec(`INSERT INTO prescriptions (facility_id, patient_id, doctor_user_id, number, status, destination_kind, pharmacy_facility_id, pharmacy_name, signed_at, sent_at, collected_at, collected_by_kind, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, 'pharmacy', $6, 'Apotek Sehat', now(), now(), CASE WHEN $5 = 'collected' THEN $7::timestamptz END, CASE WHEN $5 = 'collected' THEN 'patient_or_guardian' END, now(), now())`, facA, p1, docA, fmt.Sprintf("RX/%03d", rx), status, pharm, updated)
	}
	script("sent_to_pharmacy", "2026-12-02T01:00:00Z")
	script("sent_to_pharmacy", "2026-12-02T01:00:00Z")
	script("preparing", "2026-12-02T01:00:00Z")
	script("ready_for_pickup", "2026-12-02T01:00:00Z")
	script("collected", "2026-12-02T02:00:00Z")
	script("collected", "2026-12-01T02:00:00Z")
	for _, tok := range []string{"pharmAdmin", "pharmacist2"} {
		_, ph, _ := get(tok, "", "")
		if ph["view"] != "pharmacy" || num(ph, "queue", "to_verify") != 2 || num(ph, "queue", "preparing") != 1 || num(ph, "queue", "ready_for_pickup") != 1 || num(ph, "queue", "collected_today") != 1 || ph["sales_today_idr"] != nil || ph["stock_attention"] != nil {
			t.Errorf("%s pharmacy view: %v", tok, ph)
		}
	}
	_, ph, _ := get("pharmacist", "", "")
	if num(ph, "queue", "to_verify") != 0 {
		t.Errorf("a pharmacist of the clinic sees the pharmacy's queue: %v", ph)
	}

	// A solo practice: the owner holds the admin and the doctor membership (ADR 0010), so as admin or as doctor they see their own day.
	solo := facility("Praktik dr. Mandiri", "solo_doctor", "Asia/Jakarta")
	soloOwner := person("soloOwner", solo, "admin", "dr. Mandiri")
	exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, soloOwner, solo)
	principals["soloOwnerDoctor"] = authctx.Principal{UserID: soloOwner, FacilityID: solo, Role: "doctor"}
	sp := patient(solo, "Pasien Mandiri")
	visit(solo, soloOwner, sp, "done", "2026-12-02T01:00:00Z", "2026-12-02T00:50:00Z", "2026-12-02T01:00:00Z")
	for _, q := range []string{"", "?view=doctor", "?view=doctor&doctor_id=" + soloOwner} {
		if code, v, _ := get("soloOwner", q, ""); code != 200 || v["view"] != "doctor" || num(v, "patients_today") != 1 {
			t.Errorf("solo owner %q: %d %v", q, code, v)
		}
	}
	if code, v, _ := get("soloOwnerDoctor", "", ""); code != 200 || v["view"] != "doctor" || num(v, "patients_today") != 1 {
		t.Errorf("solo owner acting as doctor: %d %v", code, v)
	}
	if code, v, _ := get("soloOwner", "?view=clinic", ""); code != 200 || v["view"] != "clinic" {
		t.Errorf("solo owner clinic view: %d %v", code, v)
	}
	if code, _, _ := get("soloOwner", "?view=doctor&doctor_id="+docA, ""); code != 404 {
		t.Errorf("solo owner reading a doctor of another facility: %d", code)
	}

	// Hospital: the outpatient part and the laboratory; the other sections stay null.
	hosp := facility("RS Harapan", "hospital", "Asia/Jakarta")
	person("hospAdmin", hosp, "admin", "Admin RS")
	hdoc := person("hospDoc", hosp, "doctor", "dr. RS")
	hp := patient(hosp, "Pasien RS")
	visit(hosp, hdoc, hp, "done", "2026-12-02T01:00:00Z", "2026-12-02T00:50:00Z", "2026-12-02T01:00:00Z")
	ho := order(hosp, hp, hdoc, "routine", false)
	exec(`INSERT INTO lab_results (facility_id, order_id, patient_id, test_code, accession, status, flag, created_at, resulted_at)
		VALUES ($1, $2, $3, 'CBC', 'AC-H1', 'resulted', 'normal', '2026-12-02T01:00:00Z', '2026-12-02T01:30:00Z')`, hosp, ho, hp)
	stay := func(n, admitted, discharged string) {
		status := "admitted"
		if discharged != "" {
			status = "discharged"
		}
		exec(`INSERT INTO admissions (facility_id, number, name, age_label, sex, source, diagnosis, doctor_name, bed_name, bed_ward, admitted_by_name, admitted_at, status, discharged_at)
			VALUES ($1, $2, 'n', '1', 'F', 'direct', 'dx', 'dr', 'A-01', 'A', 'ns', $3::timestamptz, $4, NULLIF($5, '')::timestamptz)`, hosp, n, admitted, status, discharged)
	}
	stay("RI-1", "2026-12-01T16:30:00Z", "2026-12-02T01:00:00Z") // admitted 23:30 WIB on Dec 1, discharged on Dec 2
	stay("RI-2", "2026-12-02T01:00:00Z", "")
	stay("RI-3", "2026-11-25T16:59:00Z", "2026-11-25T17:30:00Z") // admitted 23:59 WIB on Nov 25 (before the window), discharged 00:30 WIB on Nov 26 (inside it)
	stay("RI-4", "2026-11-26T00:10:00Z", "2026-11-26T05:00:00Z")
	other := facility("RS Lain", "hospital", "Asia/Jakarta")
	exec(`INSERT INTO admissions (facility_id, number, name, age_label, sex, source, diagnosis, doctor_name, bed_name, bed_ward, admitted_by_name, admitted_at)
		VALUES ($1, 'RI-9', 'n', '1', 'F', 'direct', 'dx', 'dr', 'A-01', 'A', 'ns', '2026-12-02T01:00:00Z')`, other)
	_, h, _ := get("hospAdmin", "", "")
	flow, _ := h["admissions_discharges"].([]any)
	if len(flow) != 7 {
		t.Fatalf("admissions_discharges has %d days: %v", len(flow), h["admissions_discharges"])
	}
	for i, want := range []struct {
		date       string
		adm, disch float64
	}{{"2026-11-26", 1, 2}, {"2026-11-27", 0, 0}, {"2026-11-28", 0, 0}, {"2026-11-29", 0, 0}, {"2026-11-30", 0, 0}, {"2026-12-01", 1, 0}, {"2026-12-02", 1, 1}} {
		d := flow[i].(map[string]any)
		if d["date"] != want.date || d["admitted"].(float64) != want.adm || d["discharged"].(float64) != want.disch {
			t.Errorf("day %d = %v, want %+v", i, d, want)
		}
	}
	if _, has := h["ambulances"]; has {
		t.Errorf("ambulances have no source and must stay absent: %v", h)
	}
	if _, has := h["on_call"]; has {
		t.Errorf("on_call has no source and must stay absent: %v", h)
	}
	deps := h["departments"].([]any)
	if h["view"] != "hospital" || num(h, "outpatient", "patients") != 1 || num(h, "outpatient", "avg_wait_minutes") != 10 || len(deps) != 2 || h["wards"] != nil || h["triage"] != nil || h["emergency"] != nil || h["alerts"] != nil {
		t.Errorf("hospital: %v", h)
	}
	if lab := deps[1].(map[string]any); lab["name"] != "Laboratory" || lab["patients"].(float64) != 1 || lab["avg_wait_minutes"].(float64) != 30 {
		t.Errorf("laboratory department: %v", lab)
	}

	// Midnight and time zones: 16:30 UTC is 23:30 in WIB (still Dec 1), 00:30 in WITA and 01:30 in WIT (already Dec 2).
	for _, z := range []struct {
		tz, wantDate string
		inToday      string // a visit 20 minutes into the local day, if it started
		inYesterday  string
	}{
		{"Asia/Jakarta", "2026-12-01", "2026-12-01T16:50:00Z", "2026-12-01T16:20:00Z"}, // WIB: both on Dec 1 only when 17:00Z is the border
		{"Asia/Makassar", "2026-12-02", "2026-12-01T16:10:00Z", "2026-12-01T15:50:00Z"},
		{"Asia/Jayapura", "2026-12-02", "2026-12-01T15:10:00Z", "2026-12-01T14:50:00Z"},
	} {
		clock = time.Date(2026, 12, 1, 16, 30, 0, 0, time.UTC)
		f := facility("Zona "+z.tz, "clinic", z.tz)
		who := person("zone-"+z.tz, f, "nurse", "Perawat "+z.tz)
		dz := person("zdoc-"+z.tz, f, "doctor", "dr. Zona")
		pz := patient(f, "Pasien "+z.tz)
		visit(f, dz, pz, "booked", z.inToday, "", "")
		visit(f, dz, pz, "booked", z.inYesterday, "", "")
		_ = who
		_, zq, _ := get("zone-"+z.tz, "", "")
		wantArrive := 1
		if z.tz == "Asia/Jakarta" {
			wantArrive = 2 // both visits are on Dec 1 in WIB (the day runs until 17:00Z)
		}
		if zq["date"] != z.wantDate || zq["timezone"] != z.tz || int(num(zq, "still_to_arrive")) != wantArrive {
			t.Errorf("%s: date %v, tz %v, still_to_arrive %v (want %s, %d)", z.tz, zq["date"], zq["timezone"], zq["still_to_arrive"], z.wantDate, wantArrive)
		}
	}

	if got, err := billingstore.New(pool).Collected(ctx, facA, time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 17, 0, 0, 0, time.UTC)); err != nil || got != 0 {
		t.Errorf("billing Collected on an empty day: %d %v", got, err)
	}
}
