package store_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/notifications/domain"
	"github.com/sangmul/medikmu-backend/internal/notifications/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

// newStore runs against a real Postgres (TEST_DATABASE_URL) in a throwaway schema with every migration applied.
func newStore(t *testing.T) (*store.Postgres, *pgxpool.Pool) {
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
	cfg.MaxConns = 20
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	unlock := dbtest.Lock(ctx, t, url) // migrations (pg_trgm) must not run in parallel with other test processes
	files, _ := filepath.Glob("../../../migrations/*.up.sql")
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
	return store.New(pool), pool
}

type world struct {
	pool       *pgxpool.Pool
	alice, bob string
	f1, f2     string
	child      string
}

func str(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func setup(t *testing.T, pool *pgxpool.Pool) *world {
	t.Helper()
	w := &world{pool: pool}
	user := func(name, email string) string {
		return str(t, pool, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id`, email, name)
	}
	w.alice, w.bob = user("Alice", "alice@example.com"), user("Bob", "bob@example.com")
	w.f1 = str(t, pool, `INSERT INTO facilities (name, kind) VALUES ('Klinik Satu', 'clinic') RETURNING id`)
	w.f2 = str(t, pool, `INSERT INTO facilities (name, kind) VALUES ('Klinik Dua', 'clinic') RETURNING id`)
	for _, m := range [][2]string{{w.alice, w.f1}, {w.alice, w.f2}} {
		if _, err := pool.Exec(context.Background(), `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, m[0], m[1]); err != nil {
			t.Fatal(err)
		}
	}
	w.child = str(t, pool, `INSERT INTO family_members (user_id, full_name, relation, sex, birth_date, avatar_tone) VALUES ($1, 'Salsabila', 'child', 'F', '2020-01-01', 'purple') RETURNING id`, w.alice)
	return w
}

var since = time.Now().Add(-time.Hour)

func ids(ns []domain.Notification) []string {
	var out []string
	for _, n := range ns {
		out = append(out, n.Kind)
	}
	return out
}

func TestScopeAndMembership(t *testing.T) {
	st, pool := newStore(t)
	w := setup(t, pool)
	ctx := context.Background()
	up := func(user, fac, kind string) domain.Notification {
		n, err := st.Upsert(ctx, domain.Notification{UserID: user, FacilityID: fac, Kind: kind, Data: map[string]any{"count": 2}})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	up(w.alice, w.f1, "message")
	up(w.alice, w.f2, "document")
	up(w.alice, "", "lab")
	up(w.bob, "", "lab")

	list := func(sc domain.Scope) []domain.Notification {
		out, err := st.List(ctx, sc, domain.ListFilter{Since: since}, nil, 50)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := ids(list(domain.Scope{UserID: w.alice, FacilityID: w.f1})); fmt.Sprint(got) != "[message]" {
		t.Fatalf("facility 1: %v", got)
	}
	if got := ids(list(domain.Scope{UserID: w.alice, FacilityID: w.f2})); fmt.Sprint(got) != "[document]" {
		t.Fatalf("facility 2: %v", got)
	}
	if got := ids(list(domain.Scope{UserID: w.alice})); fmt.Sprint(got) != "[lab]" {
		t.Fatalf("personal context: %v", got)
	}
	if got := list(domain.Scope{UserID: w.bob, FacilityID: w.f1}); len(got) != 0 {
		t.Fatalf("bob is not a member and owns nothing there: %v", ids(got))
	}
	if n, _ := st.UnreadCount(ctx, domain.Scope{UserID: w.alice, FacilityID: w.f1}, since); n != 1 {
		t.Fatalf("unread: %d", n)
	}
	// Data round-trips as JSON.
	if got := list(domain.Scope{UserID: w.alice, FacilityID: w.f1}); got[0].Data["count"] != float64(2) {
		t.Fatalf("data: %v", got[0].Data)
	}

	// Removing the membership hides the facility's notifications immediately.
	if _, err := pool.Exec(ctx, `DELETE FROM memberships WHERE user_id = $1 AND facility_id = $2`, w.alice, w.f1); err != nil {
		t.Fatal(err)
	}
	if got := list(domain.Scope{UserID: w.alice, FacilityID: w.f1}); len(got) != 0 {
		t.Fatalf("removed member still sees: %v", ids(got))
	}
	if n, _ := st.UnreadCount(ctx, domain.Scope{UserID: w.alice, FacilityID: w.f1}, since); n != 0 {
		t.Fatalf("removed member unread: %d", n)
	}
	if n, _ := st.MarkRead(ctx, domain.Scope{UserID: w.alice, FacilityID: w.f1}, nil, true, since); n != 0 {
		t.Fatalf("removed member marked %d", n)
	}
}

func TestDedupeMarkReadAndKeyset(t *testing.T) {
	st, pool := newStore(t)
	w := setup(t, pool)
	ctx := context.Background()
	sc := domain.Scope{UserID: w.alice, FacilityID: w.f1}
	ev := domain.Notification{UserID: w.alice, FacilityID: w.f1, Kind: "appointment_request", DedupeKey: "appt", Data: map[string]any{"count": 1}}
	first, _ := st.Upsert(ctx, ev)
	if n, _ := st.MarkRead(ctx, sc, []string{first.ID}, false, since); n != 1 {
		t.Fatalf("mark read: %d", n)
	}
	if n, _ := st.MarkRead(ctx, sc, []string{first.ID}, false, since); n != 0 {
		t.Fatalf("second mark read must change nothing, changed %d", n)
	}
	ev.Data = map[string]any{"count": 3}
	again, err := st.Upsert(ctx, ev)
	if err != nil || again.ID != first.ID || again.ReadAt != nil || again.Data["count"] != float64(3) {
		t.Fatalf("dedupe must update in place and mark unread: %v %+v", err, again)
	}
	if rows, _ := st.List(ctx, sc, domain.ListFilter{Since: since}, nil, 10); len(rows) != 1 {
		t.Fatalf("one row expected, got %d", len(rows))
	}
	// Dedupe is per user: another user with the same key gets their own row.
	if other, _ := st.Upsert(ctx, domain.Notification{UserID: w.bob, Kind: "system", DedupeKey: "appt"}); other.ID == first.ID {
		t.Fatal("dedupe key must be scoped to the user")
	}

	for i := 0; i < 4; i++ {
		if _, err := pool.Exec(ctx, `INSERT INTO notifications (user_id, facility_id, kind, created_at) VALUES ($1, $2, 'message', now() - ($3 || ' minutes')::interval)`, w.alice, w.f1, fmt.Sprint(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	p1, _ := st.List(ctx, sc, domain.ListFilter{Since: since}, nil, 3)
	last := p1[2]
	p2, _ := st.List(ctx, sc, domain.ListFilter{Since: since}, &domain.Cursor{At: last.CreatedAt, ID: last.ID}, 3)
	seen := map[string]bool{}
	for _, n := range append(p1, p2...) {
		if seen[n.ID] {
			t.Fatalf("keyset pages overlap on %s", n.ID)
		}
		seen[n.ID] = true
	}
	if len(seen) != 5 {
		t.Fatalf("all 5 rows across pages, got %d", len(seen))
	}
	// Retention: since excludes old rows, purge removes them.
	if _, err := pool.Exec(ctx, `INSERT INTO notifications (user_id, facility_id, kind, created_at) VALUES ($1, $2, 'message', now() - interval '100 days')`, w.alice, w.f1); err != nil {
		t.Fatal(err)
	}
	if rows, _ := st.List(ctx, sc, domain.ListFilter{Since: time.Now().Add(-domain.Retention)}, nil, 50); len(rows) != 5 {
		t.Fatalf("expired rows must not be listed: %d", len(rows))
	}
	if n, _ := st.Purge(ctx, time.Now().Add(-domain.Retention)); n != 1 {
		t.Fatalf("purge removed %d", n)
	}
}

func TestMarkReadConcurrentlyChangesEachRowOnce(t *testing.T) {
	st, pool := newStore(t)
	w := setup(t, pool)
	ctx := context.Background()
	sc := domain.Scope{UserID: w.alice}
	var idList []string
	for i := 0; i < 20; i++ {
		n, _ := st.Upsert(ctx, domain.Notification{UserID: w.alice, Kind: "system", DedupeKey: fmt.Sprint(i)})
		idList = append(idList, n.ID)
	}
	var total atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := st.MarkRead(ctx, sc, idList, false, since)
			if err != nil {
				t.Error(err)
			}
			total.Add(int64(n))
		}()
	}
	wg.Wait()
	if total.Load() != 20 {
		t.Fatalf("each row changes exactly once across concurrent calls, got %d", total.Load())
	}
	if n, _ := st.UnreadCount(ctx, sc, since); n != 0 {
		t.Fatalf("unread: %d", n)
	}
}

func TestPreferencesRoundTrip(t *testing.T) {
	st, pool := newStore(t)
	w := setup(t, pool)
	ctx := context.Background()
	if _, ok, _ := st.StaffPrefs(ctx, w.alice); ok {
		t.Fatal("no prefs yet")
	}
	if err := st.SaveStaffPrefs(ctx, w.alice, domain.StaffPrefs{Messages: true, DailySummary: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveStaffPrefs(ctx, w.alice, domain.StaffPrefs{AbnormalLabs: true}); err != nil {
		t.Fatal(err)
	}
	if p, ok, _ := st.StaffPrefs(ctx, w.alice); !ok || p != (domain.StaffPrefs{AbnormalLabs: true}) {
		t.Fatalf("staff prefs: %v %+v", ok, p)
	}
	// Staff and patient documents live side by side.
	if _, ok, _ := st.PatientPrefs(ctx, w.alice); ok {
		t.Fatal("patient prefs were never saved")
	}
	want := domain.DefaultPatientPrefs()
	want.Email = true
	want.Categories["medicine"] = domain.CategoryPref{Push: true, LeadMinutes: 30}
	if err := st.SavePatientPrefs(ctx, w.alice, want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := st.PatientPrefs(ctx, w.alice)
	if err != nil || !ok || got.Email != true || got.Categories["medicine"].LeadMinutes != 30 || got.QuietFrom != "22:00" || len(got.Categories) != 7 {
		t.Fatalf("patient prefs: %v %v %+v", err, ok, got)
	}
	if p, _, _ := st.StaffPrefs(ctx, w.alice); !p.AbnormalLabs {
		t.Fatal("saving patient prefs must not touch staff prefs")
	}
}

func TestDevices(t *testing.T) {
	st, pool := newStore(t)
	w := setup(t, pool)
	ctx := context.Background()
	d, created, err := st.UpsertDevice(ctx, domain.Device{UserID: w.alice, DeviceID: "dev-1", Platform: "android", Token: "tok-A", Timezone: "Asia/Jakarta"})
	if err != nil || !created || d.ID == "" {
		t.Fatalf("create: %v %v %+v", err, created, d)
	}
	d2, created, err := st.UpsertDevice(ctx, domain.Device{UserID: w.alice, DeviceID: "dev-1", Platform: "android", Token: "tok-B", AppVersion: "2.0"})
	if err != nil || created || d2.ID != d.ID {
		t.Fatalf("token rotation updates in place: %v %v %+v", err, created, d2)
	}
	if devs, _ := st.Devices(ctx, w.alice); len(devs) != 1 || devs[0].Token != "tok-B" || devs[0].AppVersion != "2.0" {
		t.Fatalf("devices: %+v", devs)
	}
	// Web: no device id, upsert by token.
	if _, created, _ := st.UpsertDevice(ctx, domain.Device{UserID: w.alice, Platform: "web", Token: "tok-W", DeviceName: "Chrome"}); !created {
		t.Fatal("web create")
	}
	if _, created, _ := st.UpsertDevice(ctx, domain.Device{UserID: w.alice, Platform: "web", Token: "tok-W", DeviceName: "Chrome 2"}); created {
		t.Fatal("web refresh by token")
	}
	// A token seen under another account moves.
	if _, _, err := st.UpsertDevice(ctx, domain.Device{UserID: w.bob, DeviceID: "dev-9", Platform: "android", Token: "tok-B"}); err != nil {
		t.Fatal(err)
	}
	if devs, _ := st.Devices(ctx, w.alice); len(devs) != 1 || devs[0].Token != "tok-W" {
		t.Fatalf("alice keeps only her web token: %+v", devs)
	}
	if devs, _ := st.Devices(ctx, w.bob); len(devs) != 1 || devs[0].Token != "tok-B" {
		t.Fatalf("bob owns tok-B: %+v", devs)
	}
	// Ownership on delete, by client id and by registration id.
	if err := st.DeleteDevice(ctx, w.alice, "dev-9"); err != nil {
		t.Fatal(err)
	}
	if devs, _ := st.Devices(ctx, w.bob); len(devs) != 1 {
		t.Fatal("alice deleted bob's device")
	}
	bobs, _ := st.Devices(ctx, w.bob)
	if err := st.DeleteDevice(ctx, w.bob, bobs[0].ID); err != nil {
		t.Fatal(err)
	}
	if devs, _ := st.Devices(ctx, w.bob); len(devs) != 0 {
		t.Fatal("delete by registration id")
	}
	// Tokens are stored for sending but are unique by hash and removable.
	if err := st.RemoveToken(ctx, "tok-W"); err != nil {
		t.Fatal(err)
	}
	if devs, _ := st.Devices(ctx, w.alice); len(devs) != 0 {
		t.Fatalf("RemoveToken: %+v", devs)
	}
	if email, _ := st.RecipientEmail(ctx, w.alice); email != "alice@example.com" {
		t.Fatalf("recipient email: %q", email)
	}
	if email, err := st.RecipientEmail(ctx, "00000000-0000-4000-8000-000000000000"); err != nil || email != "" {
		t.Fatalf("unknown user: %q %v", email, err)
	}
}

func TestFamilyMemberDeleteCascades(t *testing.T) {
	st, pool := newStore(t)
	w := setup(t, pool)
	ctx := context.Background()
	if _, err := st.Upsert(ctx, domain.Notification{UserID: w.alice, Kind: "lab", FamilyMemberID: w.child, TargetType: "lab_result", TargetID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM family_members WHERE id = $1`, w.child); err != nil {
		t.Fatal(err)
	}
	if rows, _ := st.List(ctx, domain.Scope{UserID: w.alice}, domain.ListFilter{Since: since}, nil, 10); len(rows) != 0 {
		t.Fatalf("notifications about a deleted family member go with it: %d", len(rows))
	}
}
