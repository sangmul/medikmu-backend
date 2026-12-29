package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	doctorshttp "github.com/sangmul/medikmu-backend/internal/doctors/http"
	doctorsservice "github.com/sangmul/medikmu-backend/internal/doctors/service"
	doctorsstore "github.com/sangmul/medikmu-backend/internal/doctors/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	schedulehttp "github.com/sangmul/medikmu-backend/internal/schedule/http"
	scheduleservice "github.com/sangmul/medikmu-backend/internal/schedule/service"
	schedulestore "github.com/sangmul/medikmu-backend/internal/schedule/store"
)

// testPool returns a pool on a throwaway schema with every migration applied (skipped without TEST_DATABASE_URL).
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping Postgres integration test")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("t_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		unlock := dbtest.Lock(ctx, t, url)
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		unlock()
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	unlock := dbtest.Lock(ctx, t, url) // migrations (pg_trgm) must not run in parallel with other test processes
	files, err := filepath.Glob("../../migrations/*.up.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations found: %v", err)
	}
	sort.Strings(files)
	for _, f := range files {
		sql, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
	}
	unlock()
	return pool
}

// TestBookableRequiresHoursEndToEnd wires the doctors and schedule modules exactly as main does (real Postgres stores,
// the doctorHours adapter) and proves the rule: a doctor cannot be made bookable until a weekly hours row exists,
// and the schedule cannot be emptied again while the doctor is bookable.
func TestBookableRequiresHoursEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	// Tokens are opaque ids mapped to principals with the real database ids (auth itself is not under test here).
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	au := &audit.Memory{}
	scheduleSvc := scheduleservice.New(schedulestore.New(pool), au)
	doctorsSvc := doctorsservice.New(doctorsstore.New(pool), au, doctorsservice.WithHours(doctorHours{scheduleSvc}))
	srv := httpx.NewRouter(config.Config{},
		doctorshttp.New(doctorsSvc, verify).Mount,
		schedulehttp.New(scheduleSvc, verify).Mount)

	var facA, facB string
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik A', 'clinic') RETURNING id`).Scan(&facA); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik B', 'clinic') RETURNING id`).Scan(&facB); err != nil {
		t.Fatal(err)
	}
	login := func(email, facility, role string) (string, string) {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $1) RETURNING id::text`, email).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, facility, role); err != nil {
			t.Fatal(err)
		}
		principals["token-"+email] = authctx.Principal{UserID: id, FacilityID: facility, Role: role}
		return id, "token-" + email
	}
	docID, doc := login("anindya@a.test", facA, "doctor")
	_, adminB := login("admin@b.test", facB, "admin")

	do := func(method, path, token, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m
	}
	profile := func(bookable bool) string {
		return fmt.Sprintf(`{"specialty":"pediatrics","slot_minutes":30,"str_number":"3174012345678901","sip_number":"503/0881/SIP-D/2024",
			"bookable":%t,"listed_publicly":false}`, bookable)
	}
	profilePath := "/api/v1/doctors/" + docID + "/profile"
	hoursPath := "/api/v1/doctors/" + docID + "/hours"

	// 1. No hours yet: bookable=true is refused with a field error on bookable.
	code, body := do("PUT", profilePath, doc, profile(true))
	details, _ := body["error"].(map[string]any)["details"].(map[string]any)
	if code != http.StatusUnprocessableEntity || details["bookable"] == nil {
		t.Fatalf("bookable without hours: %d %v", code, body)
	}
	// Not bookable is fine without hours.
	if code, body := do("PUT", profilePath, doc, profile(false)); code != 200 {
		t.Fatalf("not bookable: %d %v", code, body)
	}
	// 2. Hours of another facility do not count: facility B's admin cannot even see this doctor.
	if code, _ := do("PUT", hoursPath, adminB, `{"hours":[{"weekday":1,"start_time":"08:00","end_time":"12:00"}]}`); code != 404 {
		t.Fatalf("B writes A hours: %d", code)
	}
	if code, _ := do("PUT", profilePath, doc, profile(true)); code != http.StatusUnprocessableEntity {
		t.Fatalf("still no hours: %d", code)
	}
	// 3. Save hours; now bookable=true is accepted.
	if code, body := do("PUT", hoursPath, doc, `{"hours":[{"weekday":1,"start_time":"08:00","end_time":"12:00"}]}`); code != 200 {
		t.Fatalf("save hours: %d %v", code, body)
	}
	if code, body := do("PUT", profilePath, doc, profile(true)); code != 200 || body["bookable"] != true {
		t.Fatalf("bookable with hours: %d %v", code, body)
	}
	// 4. The hours cannot be wiped while bookable; after turning bookable off they can.
	if code, body := do("PUT", hoursPath, doc, `{"hours":[]}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("clear hours while bookable: %d %v", code, body)
	}
	if code, _ := do("PUT", profilePath, doc, profile(false)); code != 200 {
		t.Fatal("turn bookable off")
	}
	if code, _ := do("PUT", hoursPath, doc, `{"hours":[]}`); code != 200 {
		t.Fatal("clear hours")
	}
	if code, _ := do("PUT", profilePath, doc, profile(true)); code != http.StatusUnprocessableEntity {
		t.Fatalf("hours cleared again, bookable must be refused: %d", code)
	}
	// 5. The slot grid comes from the same Postgres rows (Monday, in the facility time zone).
	do("PUT", hoursPath, doc, `{"hours":[{"weekday":1,"start_time":"08:00","end_time":"09:00"}]}`)
	next := time.Now().UTC().AddDate(0, 0, 1)
	for next.Weekday() != time.Monday {
		next = next.AddDate(0, 0, 1)
	}
	code, body = do("GET", "/api/v1/doctors/"+docID+"/slots?date="+next.Format("2006-01-02"), doc, "")
	if code != 200 || body["working"] != true || len(body["slots"].([]any)) != 2 {
		t.Fatalf("slots: %d %v", code, body)
	}
}
