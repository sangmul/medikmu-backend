package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/directory/domain"
	"github.com/sangmul/medikmu-backend/internal/directory/store"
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
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	unlock := dbtest.Lock(ctx, t, url) // migrations (pg_trgm) must not run in parallel with other test processes
	files, err := filepath.Glob("../../../migrations/*.up.sql")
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
	return store.New(pool), pool
}

type world struct {
	t    *testing.T
	pool *pgxpool.Pool
}

func (w world) exec(q string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(context.Background(), q, args...); err != nil {
		w.t.Fatalf("%s: %v", q, err)
	}
}

func (w world) one(q string, args ...any) string {
	w.t.Helper()
	var s string
	if err := w.pool.QueryRow(context.Background(), q, args...).Scan(&s); err != nil {
		w.t.Fatalf("%s: %v", q, err)
	}
	return s
}

func (w world) facility(name, kind, city, tz string) string {
	return w.one(`INSERT INTO facilities (name, kind, address, city, timezone) VALUES ($1, $2, 'Jl. Kemang Raya No. 18', $3, $4) RETURNING id::text`, name, kind, city, tz)
}

// doctor adds a member with a profile; it returns the user id and the public profile id.
func (w world) doctor(facility, name, specialty string, fee, videoFee int64, bookable, listed bool) (string, string) {
	uid := w.one(`INSERT INTO users (email, password_hash, full_name, phone) VALUES ($1, 'x', $2, '0812' || lpad((floor(random() * 100000000))::text, 8, '0')) RETURNING id::text`, strings.ReplaceAll(strings.ToLower(name), " ", ".")+"@x.test", name)
	w.exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, uid, facility)
	pid := w.one(`INSERT INTO doctor_profiles (facility_id, user_id, specialty, bio, slot_minutes, fee_in_person_idr, fee_video_idr, bookable, listed_publicly, str_number, sip_number)
		VALUES ($1, $2, $3, 'About me', 30, $4, $5, $6, $7, 'STR-SECRET-1', 'SIP-SECRET-1') RETURNING id::text`, facility, uid, specialty, fee, videoFee, bookable, listed)
	return uid, pid
}

func names(ds []domain.Doctor) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.Name
	}
	return out
}

func TestOnlyListedBookableDoctorsAppear(t *testing.T) {
	s, pool := newStore(t)
	w := world{t, pool}
	ctx := context.Background()
	clinic := w.facility("Klinik Sehat Bersama", "clinic", "Jakarta Selatan", "Asia/Jakarta")
	w.doctor(clinic, "dr. Anindya Prameswari, Sp.A", "pediatrics", 150000, 120000, true, true)
	w.doctor(clinic, "dr. Hidden Unlisted", "pediatrics", 1, 0, true, false)
	w.doctor(clinic, "dr. Not Bookable", "pediatrics", 1, 0, false, true)
	removedUID, _ := w.doctor(clinic, "dr. Removed Member", "pediatrics", 1, 0, true, true)
	w.exec(`DELETE FROM memberships WHERE user_id = $1`, removedUID)
	nurseUID, _ := w.doctor(clinic, "Nurse Turned", "pediatrics", 1, 0, true, true)
	w.exec(`UPDATE memberships SET role = 'nurse' WHERE user_id = $1`, nurseUID)
	pharmacy := w.facility("Apotek X", "pharmacy", "", "Asia/Jakarta")
	w.doctor(pharmacy, "dr. In Pharmacy", "general_practice", 1, 0, true, true)

	got, err := s.Candidates(ctx, domain.Filter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if n := names(got); len(n) != 1 || n[0] != "dr. Anindya Prameswari, Sp.A" {
		t.Fatalf("listed doctors: %v", n)
	}
	d := got[0]
	if d.Facility.Address != "Jakarta Selatan" || d.Facility.Timezone != "Asia/Jakarta" || d.FeeVideo != 120000 || !d.SupportsVideo() || d.Rating != nil || d.ReviewCount != 0 || d.LicenceVerified {
		t.Errorf("doctor: %+v", d)
	}
	if _, err := s.Doctor(ctx, d.ID); err != nil {
		t.Errorf("by public id: %v", err)
	}
	if _, err := s.Doctor(ctx, strings.ToUpper(d.ID)); err != nil {
		t.Errorf("upper-case id: %v", err)
	}
	for _, id := range []string{"not-a-uuid", "00000000-0000-0000-0000-000000000000", d.UserID} {
		if _, err := s.Doctor(ctx, id); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%q: %v", id, err)
		}
	}
	// A doctor who stops being listed disappears at once.
	w.exec(`UPDATE doctor_profiles SET listed_publicly = false WHERE id::text = $1`, d.ID)
	if _, err := s.Doctor(ctx, d.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unlisted: %v", err)
	}
}

func TestFiltersSpecialtiesAndSearch(t *testing.T) {
	s, pool := newStore(t)
	w := world{t, pool}
	ctx := context.Background()
	a := w.facility("Klinik Sehat Bersama", "clinic", "Jakarta", "Asia/Jakarta")
	b := w.facility("RS Bali Medika", "hospital", "Denpasar", "Asia/Makassar")
	w.doctor(a, "dr. Anindya Prameswari, Sp.A", "pediatrics", 150000, 120000, true, true)
	w.doctor(a, "dr. Budi Santoso", "general_practice", 80000, 0, true, true)
	w.doctor(b, "dr. Citra 100%_Wayan", "dermatology", 200000, 0, true, true)

	list := func(f domain.Filter) []string {
		f.Limit = 50
		got, err := s.Candidates(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		return names(got)
	}
	if got := list(domain.Filter{}); len(got) != 3 || got[0] != "dr. Anindya Prameswari, Sp.A" || got[2] != "dr. Citra 100%_Wayan" {
		t.Errorf("order: %v", got)
	}
	if got := list(domain.Filter{Specialty: "pediatrics"}); len(got) != 1 {
		t.Errorf("specialty: %v", got)
	}
	if got := list(domain.Filter{Query: "budi"}); len(got) != 1 || got[0] != "dr. Budi Santoso" {
		t.Errorf("name: %v", got)
	}
	if got := list(domain.Filter{Query: "bali"}); len(got) != 1 {
		t.Errorf("facility name: %v", got)
	}
	if got := list(domain.Filter{Query: "anak"}); len(got) != 1 {
		t.Errorf("specialty label: %v", got)
	}
	if got := list(domain.Filter{Query: "100%_"}); len(got) != 1 {
		t.Errorf("wildcards are literal: %v", got)
	}
	if got := list(domain.Filter{Query: "%"}); len(got) != 1 {
		t.Errorf("a bare percent matches only the literal one: %v", got)
	}
	if got := list(domain.Filter{VideoOnly: true}); len(got) != 1 || got[0] != "dr. Anindya Prameswari, Sp.A" {
		t.Errorf("video only: %v", got)
	}
	if got := list(domain.Filter{FacilityID: b}); len(got) != 1 {
		t.Errorf("facility: %v", got)
	}
	if got := list(domain.Filter{FacilityID: "garbage"}); len(got) != 0 {
		t.Errorf("malformed facility id must match nothing, not fail: %v", got)
	}
	sp, err := s.Specialties(ctx)
	if err != nil || len(sp) != 3 || sp[0] != "dermatology" {
		t.Errorf("specialties: %v %v", sp, err)
	}
}

func TestReviewsRatingAndPaging(t *testing.T) {
	s, pool := newStore(t)
	w := world{t, pool}
	ctx := context.Background()
	f := w.facility("Klinik", "clinic", "", "Asia/Jakarta")
	_, pid := w.doctor(f, "dr. Anindya", "pediatrics", 100, 0, true, true)
	_, other := w.doctor(f, "dr. Other", "pediatrics", 100, 0, true, true)
	base := time.Date(2026, 10, 1, 4, 0, 0, 0, time.UTC)
	for i, rating := range []int{5, 4, 5, 5, 4, 5, 5} {
		w.exec(`INSERT INTO doctor_reviews (doctor_profile_id, rating, text, author_label, created_at) VALUES ($1, $2, $3, 'Ibu Rina, orang tua 3 th', $4)`,
			pid, rating, fmt.Sprintf("review %d", i), base.Add(time.Duration(i)*time.Hour))
	}
	w.exec(`INSERT INTO doctor_reviews (doctor_profile_id, rating, author_label) VALUES ($1, 1, 'Someone')`, other)
	d, err := s.Doctor(ctx, pid)
	if err != nil || d.Rating == nil || *d.Rating != 4.7 || d.ReviewCount != 7 {
		t.Fatalf("rating: %+v %v", d, err)
	}
	var all []domain.Review
	var cur *domain.ReviewCursor
	for {
		page, err := s.Reviews(ctx, pid, cur, 3)
		if err != nil {
			t.Fatal(err)
		}
		more := len(page) > 3
		if more {
			page = page[:3]
		}
		all = append(all, page...)
		if !more {
			break
		}
		last := page[len(page)-1]
		cur = &domain.ReviewCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	if len(all) != 7 || all[0].Text != "review 6" || all[6].Text != "review 0" {
		t.Errorf("paging: %d first=%q last=%q", len(all), all[0].Text, all[len(all)-1].Text)
	}
	if err := pool.QueryRow(ctx, `SELECT 1`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO doctor_reviews (doctor_profile_id, rating, author_label) VALUES ($1, 6, 'x')`, pid); err == nil {
		t.Error("rating 6 accepted")
	}
}

func TestLicenceVerified(t *testing.T) {
	s, pool := newStore(t)
	w := world{t, pool}
	f := w.facility("Klinik", "clinic", "", "Asia/Jakarta")
	uid, pid := w.doctor(f, "dr. Anindya", "pediatrics", 100, 0, true, true)
	if d, _ := s.Doctor(context.Background(), pid); d.LicenceVerified {
		t.Error("verified without credentials")
	}
	w.exec(`INSERT INTO practitioner_credentials (user_id, licence_verified_at) VALUES ($1, now())`, uid)
	if d, _ := s.Doctor(context.Background(), pid); !d.LicenceVerified {
		t.Error("verified credentials not shown")
	}
}
