package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/links/domain"
	"github.com/sangmul/medikmu-backend/internal/links/linkstest"
	"github.com/sangmul/medikmu-backend/internal/links/service"
	"github.com/sangmul/medikmu-backend/internal/links/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

// newPool runs against a real Postgres (TEST_DATABASE_URL) in a throwaway schema with every migration applied.
func newPool(t *testing.T) *pgxpool.Pool {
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
	return pool
}

type fixture struct {
	pool              *pgxpool.Pool
	st                *store.Postgres
	facA, facB        string
	userA, userB      string
	memA, memA2, memB string
	patKen, patOther  string
	ctx               context.Context
}

func (f *fixture) one(q string, args ...any) string {
	var s string
	if err := f.pool.QueryRow(f.ctx, q, args...).Scan(&s); err != nil {
		panic(fmt.Sprintf("%s: %v", q, err))
	}
	return s
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool := newPool(t)
	f := &fixture{pool: pool, st: store.New(pool), ctx: context.Background()}
	f.facA = f.one(`INSERT INTO facilities (name, kind, address, city, timezone) VALUES ('Klinik Sehat Bersama', 'clinic', 'Jl. Kemang', 'Jakarta Selatan', 'Asia/Jakarta') RETURNING id::text`)
	f.facB = f.one(`INSERT INTO facilities (name, kind, address, city, timezone) VALUES ('Klinik Bali', 'clinic', 'Jl. Sunset', 'Denpasar', 'Asia/Makassar') RETURNING id::text`)
	f.userA = f.account("a@example.com")
	f.userB = f.account("b@example.com")
	f.memA = f.member(f.userA)
	f.memA2 = f.member(f.userA)
	f.memB = f.member(f.userB)
	f.patKen = f.patient(f.facA, "RM-000231", "2024-08-14", "+62 812-3456-5566", "3171234567891234")
	f.patOther = f.patient(f.facB, "RM-000001", "1990-01-01", "081200000000", "")
	return f
}

func (f *fixture) account(email string) string {
	return f.one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Pengguna') RETURNING id::text`, email)
}

func (f *fixture) member(user string) string {
	return f.one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Salsabila', 'child', 'F', '2024-08-14') RETURNING id::text`, user)
}

func (f *fixture) patient(fac, mrn, birth, phone, nik string) string {
	var nikArg any
	if nik != "" {
		nikArg = nik
	}
	return f.one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, nik, payment_type, consent_at)
		VALUES ($1, $2, 'Salsabila Nur', 'F', $3, $4, $5, 'private', now()) RETURNING id::text`, fac, mrn, birth, phone, nikArg)
}

func TestFindCandidate(t *testing.T) {
	f := newFixture(t)
	c, err := f.st.FindCandidate(f.ctx, f.facA, "rm-000231", "2024-08-14")
	if err != nil || c.PatientID != f.patKen || c.Phone != "+62 812-3456-5566" || c.NIK != "3171234567891234" {
		t.Fatalf("find: %+v %v", c, err)
	}
	for name, args := range map[string][3]string{
		"wrong mrn":        {f.facA, "RM-9", "2024-08-14"},
		"wrong birth date": {f.facA, "RM-000231", "2024-08-15"},
		"other facility":   {f.facB, "RM-000231", "2024-08-14"},
	} {
		if _, err := f.st.FindCandidate(f.ctx, args[0], args[1], args[2]); !errors.Is(err, domain.ErrLinkNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE patients SET archived_at = now() WHERE id = $1`, f.patKen); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.FindCandidate(f.ctx, f.facA, "RM-000231", "2024-08-14"); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("archived: %v", err)
	}
}

func TestLinkLifecycleAndUniqueness(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	v, err := f.st.CreateLink(f.ctx, domain.NewLink{FamilyMemberID: f.memA, PatientID: f.patKen, UserID: f.userA, CreatedVia: domain.ViaClaim, ConsentAt: now})
	if err != nil || v.FacilityID != f.facA || v.FacilityName != "Klinik Sehat Bersama" || v.FacilityAddress != "Jakarta Selatan" || v.MRN != "RM-000231" || v.ConsentVersion != "link-v1" {
		t.Fatalf("create: %+v %v", v, err)
	}
	if linked, _ := f.st.Linked(f.ctx, f.facA, f.patKen); !linked {
		t.Error("linked")
	}
	// One account per record; one record per member per facility.
	if _, err := f.st.CreateLink(f.ctx, domain.NewLink{FamilyMemberID: f.memB, PatientID: f.patKen, UserID: f.userB, CreatedVia: domain.ViaClaim, ConsentAt: now}); !errors.Is(err, domain.ErrPatientAlreadyLinked) {
		t.Errorf("other account: %v", err)
	}
	other := f.patient(f.facA, "RM-000232", "2020-01-01", "0811", "")
	if _, err := f.st.CreateLink(f.ctx, domain.NewLink{FamilyMemberID: f.memA, PatientID: other, UserID: f.userA, CreatedVia: domain.ViaClaim, ConsentAt: now}); !errors.Is(err, domain.ErrLinkExists) {
		t.Errorf("second record at a facility: %v", err)
	}
	// The same member may link a record at another facility.
	if _, err := f.st.CreateLink(f.ctx, domain.NewLink{FamilyMemberID: f.memA, PatientID: f.patOther, UserID: f.userA, CreatedVia: domain.ViaCheckIn, ConsentAt: now}); err != nil {
		t.Errorf("other facility: %v", err)
	}
	links, err := f.st.Links(f.ctx, f.userA, f.memA)
	if err != nil || len(links) != 2 {
		t.Fatalf("links: %v %v", links, err)
	}
	if _, err := f.st.Links(f.ctx, f.userB, f.memA); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
		t.Errorf("stranger lists: %v", err)
	}
	if _, err := f.st.Revoke(f.ctx, f.userB, f.memA, v.ID, now); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("stranger revokes: %v", err)
	}
	r, err := f.st.Revoke(f.ctx, f.userA, f.memA, v.ID, now)
	if err != nil || r.Status != "revoked" || r.RevokedAt == nil {
		t.Fatalf("revoke: %+v %v", r, err)
	}
	if _, err := f.st.Revoke(f.ctx, f.userA, f.memA, v.ID, now); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("revoke twice: %v", err)
	}
	// After revoking, the record is free again and the history stays.
	if _, err := f.st.CreateLink(f.ctx, domain.NewLink{FamilyMemberID: f.memB, PatientID: f.patKen, UserID: f.userB, CreatedVia: domain.ViaClaim, ConsentAt: now}); err != nil {
		t.Errorf("relink: %v", err)
	}
	if n := f.one(`SELECT count(*)::text FROM patient_links WHERE patient_id = $1`, f.patKen); n != "2" {
		t.Errorf("history rows: %s", n)
	}
	if got, err := f.st.RevokeByPatient(f.ctx, f.facA, f.patKen, f.userA, now); err != nil || got.FamilyMemberID != f.memB {
		t.Errorf("clinic unlink: %+v %v", got, err)
	}
	if _, err := f.st.RevokeByPatient(f.ctx, f.facB, f.patKen, f.userA, now); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("clinic of another facility: %v", err)
	}
	if _, err := f.st.CreateLink(f.ctx, domain.NewLink{FamilyMemberID: f.memA, PatientID: "00000000-0000-4000-8000-000000000000", UserID: f.userA, CreatedVia: domain.ViaClaim, ConsentAt: now}); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Errorf("unknown patient: %v", err)
	}
}

func TestClinicCodeIsConsumedOnlyWithTheLink(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	hash := linkstest.Hash("K7M29QXA")
	if err := f.st.CreateCode(f.ctx, f.facA, f.patKen, hash, now.Add(time.Hour), f.userA, now); err != nil {
		t.Fatal(err)
	}
	if err := f.st.CreateCode(f.ctx, f.facB, f.patKen, hash, now.Add(time.Hour), f.userA, now); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Errorf("code for another facility's record: %v", err)
	}
	if string(hash) == "" || f.one(`SELECT count(*)::text FROM patient_link_codes WHERE patient_id = $1 AND used_at IS NULL`, f.patKen) != "1" {
		t.Fatal("the other facility's attempt must not retire the code")
	}
	// The link is refused (record already linked), so the code stays usable.
	if _, err := f.st.CreateLink(f.ctx, domain.NewLink{FamilyMemberID: f.memB, PatientID: f.patKen, UserID: f.userB, CreatedVia: domain.ViaClaim, ConsentAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateLink(f.ctx, domain.NewLink{FamilyMemberID: f.memA, PatientID: f.patKen, UserID: f.userA, CreatedVia: domain.ViaClaim, ConsentAt: now, CodeHash: hash}); !errors.Is(err, domain.ErrPatientAlreadyLinked) {
		t.Fatalf("already linked: %v", err)
	}
	if f.one(`SELECT count(*)::text FROM patient_link_codes WHERE used_at IS NULL`) != "1" {
		t.Error("a refused link must not burn the code")
	}
	if _, err := f.st.RevokeByPatient(f.ctx, f.facA, f.patKen, f.userA, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateLink(f.ctx, domain.NewLink{FamilyMemberID: f.memA, PatientID: f.patKen, UserID: f.userA, CreatedVia: domain.ViaClaim, ConsentAt: now, CodeHash: linkstest.Hash("WRONGONE")}); !errors.Is(err, domain.ErrLinkNotFound) {
		t.Errorf("wrong code: %v", err)
	}
	if _, err := f.st.CreateLink(f.ctx, domain.NewLink{FamilyMemberID: f.memA, PatientID: f.patKen, UserID: f.userA, CreatedVia: domain.ViaClaim, ConsentAt: now, CodeHash: hash}); err != nil {
		t.Errorf("right code: %v", err)
	}
}

func TestParallelClaimsOfOneRecordCreateOneLink(t *testing.T) {
	f := newFixture(t)
	var wg sync.WaitGroup
	var won, refused atomic.Int32
	for i := 0; i < 30; i++ {
		user := f.account(fmt.Sprintf("racer%d@example.com", i))
		mem := f.member(user)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.st.CreateLink(f.ctx, domain.NewLink{FamilyMemberID: mem, PatientID: f.patKen, UserID: user, CreatedVia: domain.ViaClaim, ConsentAt: time.Now()})
			switch {
			case err == nil:
				won.Add(1)
			case errors.Is(err, domain.ErrPatientAlreadyLinked):
				refused.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 || refused.Load() != 29 {
		t.Errorf("won %d, refused %d", won.Load(), refused.Load())
	}
}

func TestAttemptLimitsUnderConcurrency(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	var wg sync.WaitGroup
	var ok, limited atomic.Int32
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.st.BeginAttempt(f.ctx, f.userA, now)
			var rl *domain.RateLimitedError
			switch {
			case err == nil:
				ok.Add(1)
			case errors.As(err, &rl) && rl.RetryAfter > 0 && rl.RetryAfter <= time.Hour:
				limited.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != domain.MaxAttemptsPerHour || limited.Load() != 20-domain.MaxAttemptsPerHour {
		t.Errorf("allowed %d, limited %d", ok.Load(), limited.Load())
	}
	// Another account and the next hour are not limited.
	if _, err := f.st.BeginAttempt(f.ctx, f.userB, now); err != nil {
		t.Errorf("other account: %v", err)
	}
	if _, err := f.st.BeginAttempt(f.ctx, f.userA, now.Add(61*time.Minute)); err != nil {
		t.Errorf("next hour: %v", err)
	}
}

// The service on real Postgres must satisfy the shared access rule (and so must any other Resolver).
func TestAccessRuleOnPostgres(t *testing.T) {
	f := newFixture(t)
	svc := service.New(f.st, &audit.Memory{})
	v, err := svc.Claim(f.ctx, authctx.Principal{UserID: f.userA}, f.memA, service.ClaimInput{FacilityID: f.facA, MRN: "RM-000231", BirthDate: "2024-08-14", Method: domain.MethodPhoneLast4, Value: "5566"})
	if err != nil {
		t.Fatal(err)
	}
	linkstest.CheckAccessRule(t, linkstest.Fixture{Resolver: svc, Owner: f.userA, Stranger: f.userB, Member: f.memA, Unlinked: f.memA2, LinkedPatient: f.patKen,
		Revoke: func(t *testing.T) {
			if err := svc.Unlink(f.ctx, authctx.Principal{UserID: f.userA}, f.memA, v.ID); err != nil {
				t.Fatal(err)
			}
		}})
	// A wrong birth date and a right one with the wrong phone answer the same.
	_, e1 := svc.Claim(f.ctx, authctx.Principal{UserID: f.userB}, f.memB, service.ClaimInput{FacilityID: f.facA, MRN: "RM-000231", BirthDate: "2024-08-15", Method: domain.MethodPhoneLast4, Value: "5566"})
	_, e2 := svc.Claim(f.ctx, authctx.Principal{UserID: f.userB}, f.memB, service.ClaimInput{FacilityID: f.facA, MRN: "RM-000231", BirthDate: "2024-08-14", Method: domain.MethodPhoneLast4, Value: "0000"})
	if !errors.Is(e1, domain.ErrLinkNotFound) || !errors.Is(e2, domain.ErrLinkNotFound) {
		t.Errorf("mismatches: %v / %v", e1, e2)
	}
	// Deleting the family member deletes its links (no orphan access).
	if _, err := f.pool.Exec(f.ctx, `DELETE FROM family_members WHERE id = $1`, f.memA); err != nil {
		t.Fatal(err)
	}
	if linked, _ := f.st.Linked(f.ctx, f.facA, f.patKen); linked {
		t.Error("link survived the member")
	}
}
