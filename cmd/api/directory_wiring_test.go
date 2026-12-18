package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	directoryhttp "github.com/sangmul/medikmu-backend/internal/directory/http"
	directoryservice "github.com/sangmul/medikmu-backend/internal/directory/service"
	directorystore "github.com/sangmul/medikmu-backend/internal/directory/store"
	doctorshttp "github.com/sangmul/medikmu-backend/internal/doctors/http"
	doctorsservice "github.com/sangmul/medikmu-backend/internal/doctors/service"
	doctorsstore "github.com/sangmul/medikmu-backend/internal/doctors/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	schedulehttp "github.com/sangmul/medikmu-backend/internal/schedule/http"
	scheduleservice "github.com/sangmul/medikmu-backend/internal/schedule/service"
)

// TestDoctorDirectoryEndToEnd wires the directory as main does, next to the staff doctors and schedule routes it shares a
// path prefix with (a route clash would panic here): a patient without a facility finds only listed, bookable doctors,
// sees slots in each facility's own time zone, and gets the same next slots from the list as from the slot grid.
func TestDoctorDirectoryEndToEnd(t *testing.T) {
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
	sched := stack.scheduling.schedule
	srv := httpx.NewRouter(config.Config{},
		doctorshttp.New(doctorsservice.New(doctorsstore.New(pool), au, doctorsservice.WithHours(doctorHours{sched})), verify).Mount,
		schedulehttp.New(sched, verify).Mount,
		directoryhttp.New(directoryservice.New(directorystore.New(pool), directorySlots{sched}), verify).Mount)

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
	facWIB := one(`INSERT INTO facilities (name, kind, address, city, timezone) VALUES ('Klinik Sehat Bersama', 'clinic', 'Jl. Kemang', 'Jakarta Selatan', 'Asia/Jakarta') RETURNING id::text`)
	facWITA := one(`INSERT INTO facilities (name, kind, address, city, timezone) VALUES ('Klinik Bali', 'clinic', 'Jl. Sunset', 'Denpasar', 'Asia/Makassar') RETURNING id::text`)
	n := 0
	doctor := func(fac, name string, listed bool) (string, string) {
		n++
		uid := one(`INSERT INTO users (email, password_hash, full_name, phone) VALUES ($1, 'x', $2, $3) RETURNING id::text`, fmt.Sprintf("d%d@x.test", n), name, fmt.Sprintf("0812000000%02d", n))
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, uid, fac)
		pid := one(`INSERT INTO doctor_profiles (facility_id, user_id, specialty, slot_minutes, fee_in_person_idr, fee_video_idr, bookable, listed_publicly)
			VALUES ($1, $2, 'pediatrics', 30, 150000, 0, true, $3) RETURNING id::text`, fac, uid, listed)
		admin := authctx.Principal{UserID: uid, FacilityID: fac, Role: "admin"}
		var hours []scheduleservice.HourInput
		for d := 0; d < 7; d++ {
			hours = append(hours, scheduleservice.HourInput{Weekday: d, Start: "08:00", End: "17:00"})
		}
		if _, err := sched.SetHours(ctx, admin, uid, hours); err != nil {
			t.Fatalf("hours: %v", err)
		}
		return uid, pid
	}
	_, a := doctor(facWIB, "dr. Anindya Prameswari, Sp.A", true)
	_, b := doctor(facWITA, "dr. Wayan Sudiarta", true)
	_, hidden := doctor(facWIB, "dr. Tidak Terdaftar", false)
	principals["patient"] = authctx.Principal{UserID: one(`INSERT INTO users (email, password_hash, full_name) VALUES ('p@x.test', 'x', 'Ibu Rina') RETURNING id::text`)}
	principals["doc"] = authctx.Principal{UserID: "00000000-0000-0000-0000-000000000001", FacilityID: facWIB, Role: "doctor"}

	get := func(path, token string) (int, map[string]any, string) {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m, rec.Body.String()
	}

	code, m, raw := get("/api/v1/directory/doctors", "patient")
	rows, _ := m["data"].([]any)
	if code != 200 || len(rows) != 2 {
		t.Fatalf("directory: %d %s", code, raw)
	}
	for _, banned := range []string{hidden, "d1@x.test", "0812000000", `"user_id"`, `"email"`} {
		if strings.Contains(raw, banned) {
			t.Errorf("directory leaks %q", banned)
		}
	}
	if code, _, _ := get("/api/v1/directory/doctors/"+hidden, "patient"); code != 404 {
		t.Errorf("unlisted doctor: %d", code)
	}
	if code, _, _ := get("/api/v1/directory/doctors", "nobody"); code != 401 {
		t.Errorf("anonymous: %d", code)
	}
	if code, _, _ := get("/api/v1/directory/doctors?video_only=true", "patient"); code != 200 {
		t.Errorf("video only: %d", code)
	}
	if code, m, _ := get("/api/v1/directory/doctors/specialties", "patient"); code != 200 || len(m["data"].([]any)) != 1 {
		t.Errorf("specialties: %d %v", code, m)
	}

	// Each doctor's slots are in their own facility's time zone, and next_slots equals the first free slots of the grid.
	for id, tz := range map[string]string{a: "Asia/Jakarta", b: "Asia/Makassar"} {
		code, grid, raw := get("/api/v1/directory/doctors/"+id+"/slots", "patient")
		if code != 200 || grid["timezone"] != tz || len(grid["days"].([]any)) != 14 {
			t.Fatalf("slots %s: %d %s", tz, code, raw)
		}
		var free []string
		for _, d := range grid["days"].([]any) {
			for _, s := range d.(map[string]any)["slots"].([]any) {
				if s.(map[string]any)["available"] == true {
					free = append(free, s.(map[string]any)["starts_at"].(string))
				}
			}
		}
		code, detail, raw := get("/api/v1/directory/doctors/"+id, "patient")
		next, _ := detail["next_slots"].([]any)
		if code != 200 || len(next) != 4 || len(free) < 4 {
			t.Fatalf("detail %s: %d %s", tz, code, raw)
		}
		for i := range next {
			if next[i] != free[i] {
				t.Errorf("%s next_slots[%d] %v != grid %v", tz, i, next[i], free[i])
			}
		}
	}
	// The same 08:00 local start is one hour apart in UTC between WIB and WITA.
	_, ga, _ := get("/api/v1/directory/doctors/"+a+"/slots?from=2030-01-07&to=2030-01-07", "patient")
	_, gb, _ := get("/api/v1/directory/doctors/"+b+"/slots?from=2030-01-07&to=2030-01-07", "patient")
	first := func(g map[string]any) string {
		return g["days"].([]any)[0].(map[string]any)["slots"].([]any)[0].(map[string]any)["starts_at"].(string)
	}
	if first(ga) != "2030-01-07T01:00:00Z" || first(gb) != "2030-01-07T00:00:00Z" {
		t.Errorf("08:00 WIB / 08:00 WITA: %s %s", first(ga), first(gb))
	}
	// The staff routes of the same prefix are untouched: a doctor of the clinic still lists their facility's doctors.
	if code, m, _ := get("/api/v1/doctors", "doc"); code != 200 {
		t.Errorf("staff list: %d %v", code, m)
	}
}
