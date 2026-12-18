package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	appointmentshttp "github.com/sangmul/medikmu-backend/internal/appointments/http"
	directoryhttp "github.com/sangmul/medikmu-backend/internal/directory/http"
	directoryservice "github.com/sangmul/medikmu-backend/internal/directory/service"
	directorystore "github.com/sangmul/medikmu-backend/internal/directory/store"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	familystore "github.com/sangmul/medikmu-backend/internal/family/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	scheduleservice "github.com/sangmul/medikmu-backend/internal/schedule/service"
)

// TestPatientBookingsEndToEnd wires the bookings as main does: the directory's slot grid decides what can be booked, the
// family module decides who it is for, and the appointments table holds the result.
func TestPatientBookingsEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	sched := stack.schedule
	dirSvc := directoryservice.New(directorystore.New(pool), directorySlots{sched})
	stack.bookingDir.dir = dirSvc
	stack.bookingFamily.svc = familyservice.New(familystore.New(pool))
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{},
		directoryhttp.New(dirSvc, verify).Mount,
		appointmentshttp.NewBookings(stack.appointments, verify, appointmentshttp.WithBookingIdempotency(idempotency.NewPostgres(pool))).Mount)

	one := func(q string, args ...any) string {
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	fac := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Klinik Sehat Bersama', 'clinic', 'Jl. Kemang', 'Jakarta Selatan', 'Asia/Jakarta', '+62217123456') RETURNING id::text`)
	docUser := one(`INSERT INTO users (email, password_hash, full_name, phone) VALUES ('doc@x.test', 'x', 'dr. Anindya Prameswari, Sp.A', '081200000001') RETURNING id::text`)
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, docUser, fac); err != nil {
		t.Fatal(err)
	}
	profile := one(`INSERT INTO doctor_profiles (facility_id, user_id, specialty, slot_minutes, fee_in_person_idr, fee_video_idr, bookable, listed_publicly)
		VALUES ($1, $2, 'pediatrics', 30, 150000, 0, true, true) RETURNING id::text`, fac, docUser)
	var hours []scheduleservice.HourInput
	for d := 0; d < 7; d++ {
		hours = append(hours, scheduleservice.HourInput{Weekday: d, Start: "00:00", End: "23:30"})
	}
	if _, err := sched.SetHours(ctx, authctx.Principal{UserID: docUser, FacilityID: fac, Role: "admin"}, docUser, hours); err != nil {
		t.Fatalf("hours: %v", err)
	}
	n := 0
	account := func(token string) (user, member string) {
		n++
		user = one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Pasien Uji') RETURNING id::text`, fmt.Sprintf("p%d@x.test", n))
		member = one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Salsabila Nur', 'child', 'F', '2024-07-14') RETURNING id::text`, user)
		principals[token] = authctx.Principal{UserID: user}
		return user, member
	}
	userA, memA := account("a")
	_, memB := account("b")

	do := func(method, path, token, key string, body any) (int, map[string]any, string, map[string][]string) {
		var rd *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		} else {
			rd = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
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

	// The first free slot of the grid, and the one after it.
	_, grid, _, _ := do("GET", "/api/v1/directory/doctors/"+profile+"/slots", "a", "", nil)
	var free []string
	for _, d := range grid["days"].([]any) {
		for _, s := range d.(map[string]any)["slots"].([]any) {
			if s.(map[string]any)["available"] == true {
				free = append(free, s.(map[string]any)["starts_at"].(string))
			}
		}
	}
	if len(free) < 4 {
		t.Fatalf("grid: %v", grid)
	}
	create := func(token, member, slot, key string) (int, map[string]any, string, map[string][]string) {
		return do("POST", "/api/v1/bookings", token, key, map[string]any{"doctor_id": profile, "family_member_id": member, "visit_type": "in_person",
			"starts_at": slot, "reason_code": "vaccination", "reason_note": "MR dose 2"})
	}

	if code, m, _, _ := create("a", memA, free[0], ""); code != 400 || errCode(m) != "idempotency_key_missing" {
		t.Fatalf("no key: %d %v", code, m)
	}
	code, b, raw, _ := create("a", memA, free[0], "key-1")
	if code != 201 || b["status"] != "confirmed" || b["fee"] != float64(150000) || b["timezone"] != "Asia/Jakarta" || b["shared_note"] != nil {
		t.Fatalf("create: %d %s", code, raw)
	}
	if f, _ := b["facility"].(map[string]any); f["name"] != "Klinik Sehat Bersama" || f["phone"] != "+62217123456" {
		t.Errorf("facility: %v", f)
	}
	if d, _ := b["doctor"].(map[string]any); d["id"] != profile {
		t.Errorf("the public doctor id is the profile id: %v", d)
	}
	for _, banned := range []string{docUser, "doc@x.test", "081200000001", `"user_id"`} {
		if strings.Contains(raw, banned) {
			t.Errorf("booking leaks %q", banned)
		}
	}
	id := b["id"].(string)

	// The same key and body replays the stored answer; the same key with another body is refused.
	code2, b2, _, h := create("a", memA, free[0], "key-1")
	if code2 != 201 || b2["id"] != id || h["Idempotent-Replayed"] == nil {
		t.Errorf("replay: %d %v %v", code2, b2["id"], h)
	}
	if code, m, _, _ := create("a", memA, free[1], "key-1"); code != 422 || errCode(m) != "idempotency_conflict" {
		t.Errorf("key reuse: %d %v", code, m)
	}
	// Taken slot, duplicate booking, other account's family member, unknown doctor.
	if code, m, _, _ := create("b", memB, free[0], "key-2"); code != 409 || errCode(m) != "slot_taken" {
		t.Errorf("taken: %d %v", code, m)
	}
	if code, m, _, _ := create("a", memA, free[1], "key-3"); code != 409 || errCode(m) != "duplicate_booking" {
		t.Errorf("duplicate: %d %v", code, m)
	}
	if code, m, _, _ := create("a", memB, free[3], "key-4"); code != 404 || errCode(m) != "family_member_not_found" {
		t.Errorf("foreign member: %d %v", code, m)
	}
	if code, m, _, _ := do("POST", "/api/v1/bookings", "a", "key-5", map[string]any{"doctor_id": "33333333-3333-4333-8333-333333333333", "family_member_id": memA,
		"visit_type": "in_person", "starts_at": free[3], "reason_code": "other"}); code != 404 || errCode(m) != "doctor_not_found" {
		t.Errorf("doctor: %d %v", code, m)
	}
	if code, m, _, _ := do("POST", "/api/v1/bookings", "a", "key-6", map[string]any{"doctor_id": profile, "family_member_id": memA,
		"visit_type": "video", "starts_at": free[3], "reason_code": "other"}); code != 422 || errCode(m) != "visit_type_unsupported" {
		t.Errorf("video: %d %v", code, m)
	}

	// Ownership: the other account sees nothing of it.
	for _, c := range [][2]string{{"GET", ""}, {"PATCH", "/cancel"}, {"POST", "/check-in"}, {"GET", "/queue"}} {
		if code, m, _, _ := do(c[0], "/api/v1/bookings/"+id+c[1], "b", "", nil); code != 404 || errCode(m) != "booking_not_found" {
			t.Errorf("%s %s as stranger: %d %v", c[0], c[1], code, m)
		}
	}
	if code, m, _, _ := do("GET", "/api/v1/bookings", "b", "", nil); code != 200 || len(m["data"].([]any)) != 0 {
		t.Errorf("stranger list: %d %v", code, m)
	}
	if code, m, _, _ := do("GET", "/api/v1/bookings?scope=upcoming", "a", "", nil); code != 200 || len(m["data"].([]any)) != 1 {
		t.Errorf("own list: %d %v", code, m)
	}
	if code, _, _, _ := do("GET", "/api/v1/bookings", "nobody", "", nil); code != 401 {
		t.Errorf("anonymous: %d", code)
	}
	// Cancel, twice, and rebook the freed slot.
	for i := 0; i < 2; i++ {
		if code, m, _, _ := do("PATCH", "/api/v1/bookings/"+id+"/cancel", "a", "", map[string]any{"reason": "Anak sudah sembuh"}); code != 200 || m["status"] != "cancelled" {
			t.Fatalf("cancel %d: %d %v", i, code, m)
		}
	}
	code, rebooked, raw, _ := create("a", memA, free[0], "key-7")
	if code != 201 {
		t.Fatalf("rebook: %d %s", code, raw)
	}
	// Check-in opens at the start of the visit's local day, so whether it is open depends on the day the test runs. It is
	// done last, on the booking nothing else touches, so either answer leaves the rest of the test unaffected.
	if code, m, _, _ := do("POST", "/api/v1/bookings/"+rebooked["id"].(string)+"/check-in", "a", "", nil); code != 200 && errCode(m) != "check_in_not_open" {
		t.Errorf("check-in: %d %v", code, m)
	}

	// 50 accounts race for one slot: exactly one wins.
	var won, lost atomic.Int32
	var wg sync.WaitGroup
	type racer struct{ token, member string }
	var racers []racer
	for i := 0; i < 50; i++ {
		tok := fmt.Sprintf("r%d", i)
		_, mem := account(tok)
		racers = append(racers, racer{tok, mem})
	}
	for i, r := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, m, raw, _ := create(r.token, r.member, free[2], fmt.Sprintf("race-%d", i))
			switch {
			case code == 201:
				won.Add(1)
			case code == 409 && errCode(m) == "slot_taken":
				lost.Add(1)
			default:
				t.Errorf("racer %d: %d %s", i, code, raw)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 || lost.Load() != 49 {
		t.Errorf("race: %d won, %d lost", won.Load(), lost.Load())
	}

	// Audit rows carry ids only, never what the patient wrote.
	rows, err := pool.Query(ctx, `SELECT action, coalesce(metadata::text, '') FROM audit_logs WHERE actor_id = $1`, userA)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	actions := map[string]int{}
	for rows.Next() {
		var action, meta string
		if err := rows.Scan(&action, &meta); err != nil {
			t.Fatal(err)
		}
		actions[action]++
		for _, banned := range []string{"MR dose", "Salsabila", "sembuh", "Imunisasi"} {
			if strings.Contains(meta, banned) {
				t.Errorf("audit %s holds %q", action, banned)
			}
		}
	}
	if actions["appointment.create"] != 2 || actions["appointment.cancel"] != 1 {
		t.Errorf("audit actions: %v", actions)
	}
}
