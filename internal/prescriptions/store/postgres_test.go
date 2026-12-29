package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/store"
)

type fixture struct {
	st             *store.Postgres
	pool           *pgxpool.Pool
	facA, facB     string
	doc, doc2      string
	patA, patB     string
	visitA, visitB string
	visitOfOther   string // a visit of facility A for another patient
}

// newFixture runs against a real Postgres (TEST_DATABASE_URL) in a throwaway schema with every migration applied.
// maxConns sizes the pool: concurrency tests use 2 to expose a transaction that also asks the pool for a connection.
func newFixture(t *testing.T, maxConns int32) *fixture {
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
	pool.Close()
	cfg.MaxConns = maxConns
	pool, err = pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	f := &fixture{st: store.New(pool), pool: pool}
	one := func(dst *string, q string, args ...any) {
		t.Helper()
		if err := pool.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	one(&f.facA, `INSERT INTO facilities (name, kind) VALUES ('Klinik A', 'clinic') RETURNING id::text`)
	one(&f.facB, `INSERT INTO facilities (name, kind) VALUES ('Klinik B', 'clinic') RETURNING id::text`)
	one(&f.doc, `INSERT INTO users (email, password_hash, full_name) VALUES ('dok@a.test', 'x', 'dr. Anindya') RETURNING id::text`)
	one(&f.doc2, `INSERT INTO users (email, password_hash, full_name) VALUES ('dok2@a.test', 'x', 'dr. Budi') RETURNING id::text`)
	patient := func(dst *string, fac, mrn, name string) {
		one(dst, `INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
			VALUES ($1, $2, $3, 'F', '2024-07-14', '0812', 'private', now()) RETURNING id::text`, fac, mrn, name)
	}
	patient(&f.patA, f.facA, "RM-1", "Salsabila")
	patient(&f.patB, f.facB, "RM-1", "Bob")
	var other string
	patient(&other, f.facA, "RM-2", "Kenzo")
	visit := func(dst *string, fac, pat, start string) {
		one(dst, `INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status)
			VALUES ($1, $2, $3, $4::timestamptz, 30, 'in_room') RETURNING id::text`, fac, f.doc, pat, start)
	}
	visit(&f.visitA, f.facA, f.patA, "2026-12-01T02:00:00Z")
	visit(&f.visitB, f.facB, f.patB, "2026-12-01T02:00:00Z")
	visit(&f.visitOfOther, f.facA, other, "2026-12-01T05:00:00Z")
	return f
}

func intp(n int) *int { return &n }

func items() []domain.Item {
	return []domain.Item{
		{MedicineCode: "PARACETAMOL_SYR_120", Name: "Paracetamol syrup", Strength: "120 mg / 5 mL", Dose: "5 mL", Frequency: "3 times a day, after meals", DosesPerDay: intp(3),
			Duration: "3 days", Quantity: "1 bottle (60 mL)", Instructions: "Give only if fever is above 38 C."},
		{Name: "Compound powder packets", Strength: "3 ingredients", Dose: "1 packet", Frequency: "3 times a day", DosesPerDay: intp(3), Duration: "3 days", Quantity: "10 packets",
			QuantityCount: intp(10), Compound: &domain.Compound{Form: "powder_packets", Ingredients: []domain.Ingredient{
				{AgentCode: "PARACETAMOL", Name: "Paracetamol", Amount: "120"}, {Name: "Ambroxol", Amount: "5"}}}},
	}
}

var at = time.Date(2026, 12, 2, 3, 14, 0, 0, time.UTC)

func (f *fixture) draft(t *testing.T, doc string, when time.Time) domain.Prescription {
	t.Helper()
	kg := 11.8
	p, err := f.st.CreateDraft(t.Context(), f.facA, domain.NewDraft{PatientID: f.patA, VisitID: f.visitA, DoctorID: doc, WeightKg: &kg, WeightSource: "measured", Items: items(), At: when})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	return p
}

func (f *fixture) sign(t *testing.T, p domain.Prescription, when time.Time) string {
	t.Helper()
	n, err := f.st.Sign(t.Context(), f.facA, p.ID, domain.SignInput{ActorID: f.doc, Destination: domain.Destination{Kind: "paper"}, Status: "signed", At: when, ExpectedUpdatedAt: p.UpdatedAt})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return n
}

func TestDraftRoundTrip(t *testing.T) {
	f := newFixture(t, 10)
	p := f.draft(t, f.doc, at)
	if p.Status != "draft" || p.Number != "" || p.SignedAt != nil || p.VisitID != f.visitA || p.Patient.FullName != "Salsabila" || p.Patient.MRN != "RM-1" ||
		p.Patient.BirthDate != "2024-07-14" || p.Doctor.FullName != "dr. Anindya" || *p.WeightKg != 11.8 || p.WeightSource != "measured" || p.Destination != nil || len(p.History) != 0 {
		t.Fatalf("draft: %+v", p)
	}
	if len(p.Items) != 2 || p.Items[0].ID == "" || *p.Items[0].DosesPerDay != 3 || p.Items[0].MedicineCode != "PARACETAMOL_SYR_120" || p.Items[1].MedicineCode != "" ||
		p.Items[1].Compound == nil || p.Items[1].Compound.Form != "powder_packets" || len(p.Items[1].Compound.Ingredients) != 2 || p.Items[1].Compound.Ingredients[0].AgentCode != "PARACETAMOL" ||
		*p.Items[1].QuantityCount != 10 || p.Items[0].Compound != nil || p.Items[0].Instructions != "Give only if fever is above 38 C." {
		t.Fatalf("items: %+v", p.Items)
	}
	if !p.CreatedAt.Equal(at) || !p.UpdatedAt.Equal(at) {
		t.Errorf("times: %v %v", p.CreatedAt, p.UpdatedAt)
	}

	// Replace: new lines, no visit, no weight.
	later := at.Add(time.Hour)
	u, err := f.st.ReplaceDraft(t.Context(), f.facA, p.ID, domain.DraftContent{Items: items()[:1], At: later})
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Items) != 1 || u.Items[0].ID == p.Items[0].ID || u.VisitID != "" || u.WeightKg != nil || u.WeightSource != "" || !u.UpdatedAt.Equal(later) || !u.CreatedAt.Equal(at) {
		t.Errorf("replaced: %+v", u)
	}
	// ... and back to a visit of the patient; a visit of someone else (or of another facility) is refused.
	if _, err := f.st.ReplaceDraft(t.Context(), f.facA, p.ID, domain.DraftContent{VisitID: f.visitA, Items: items(), At: later}); err != nil {
		t.Errorf("own visit: %v", err)
	}
	for name, v := range map[string]string{"other patient": f.visitOfOther, "other facility": f.visitB} {
		if _, err := f.st.ReplaceDraft(t.Context(), f.facA, p.ID, domain.DraftContent{VisitID: v, Items: items(), At: later}); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("visit of %s: %v", name, err)
		}
	}
	if got, _ := f.st.Get(t.Context(), f.facA, p.ID); len(got.Items) != 2 || got.VisitID != f.visitA {
		t.Errorf("a refused replace changes nothing: %+v", got)
	}

	if err := f.st.DeleteDraft(t.Context(), f.facA, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Get(t.Context(), f.facA, p.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("deleted: %v", err)
	}
	var n int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM prescription_items WHERE prescription_id = $1`, p.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("the items go with the draft: %d %v", n, err)
	}
	if err := f.st.DeleteDraft(t.Context(), f.facA, p.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("delete twice: %v", err)
	}
}

func TestFacilityIsolation(t *testing.T) {
	f := newFixture(t, 10)
	p := f.draft(t, f.doc, at)
	n := f.sign(t, p, at)
	if n == "" {
		t.Fatal("no number")
	}
	// Another facility's ids are 404 everywhere, including a patient or visit of facility B used in A and the reverse.
	if _, err := f.st.Get(t.Context(), f.facB, p.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("get: %v", err)
	}
	if err := f.st.Void(t.Context(), f.facB, p.ID, domain.VoidInput{ActorID: f.doc, Reason: "x", At: at}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("void: %v", err)
	}
	if err := f.st.DeleteDraft(t.Context(), f.facB, p.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("delete: %v", err)
	}
	if _, err := f.st.Sign(t.Context(), f.facB, p.ID, domain.SignInput{Status: "signed", Destination: domain.Destination{Kind: "paper"}, At: at, ExpectedUpdatedAt: p.UpdatedAt}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("sign: %v", err)
	}
	if _, err := f.st.CreateDraft(t.Context(), f.facA, domain.NewDraft{PatientID: f.patB, DoctorID: f.doc, Items: items(), At: at}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("patient of B in A: %v", err)
	}
	if _, err := f.st.CreateDraft(t.Context(), f.facA, domain.NewDraft{PatientID: f.patA, VisitID: f.visitB, DoctorID: f.doc, Items: items(), At: at}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("visit of B in A: %v", err)
	}
	if _, err := f.st.CreateDraft(t.Context(), f.facA, domain.NewDraft{PatientID: f.patA, VisitID: f.visitOfOther, DoctorID: f.doc, Items: items(), At: at}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("visit of another patient: %v", err)
	}
	rows, err := f.st.List(t.Context(), f.facB, domain.ListFilter{ViewerID: f.doc, Limit: 10})
	if err != nil || len(rows) != 0 {
		t.Errorf("list: %v %v", rows, err)
	}
	if m, _ := f.st.CurrentMedicines(t.Context(), f.facB, f.patA, at.AddDate(0, 0, -90)); len(m) != 0 {
		t.Errorf("medicines: %v", m)
	}
	if ids, _ := f.st.IDsForVisit(t.Context(), f.facB, f.visitA); len(ids) != 0 {
		t.Errorf("visit ids: %v", ids)
	}
	var count int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM prescriptions WHERE facility_id = $1`, f.facB).Scan(&count); err != nil || count != 0 {
		t.Errorf("nothing was written to B: %d %v", count, err)
	}
}

func TestSignNumbersAndImmutability(t *testing.T) {
	f := newFixture(t, 10)
	a, b := f.draft(t, f.doc, at), f.draft(t, f.doc, at.Add(time.Minute))
	if n := f.sign(t, a, at); n != "RX-26-000001" {
		t.Errorf("first number %s", n)
	}
	// A stale signature is refused and does not use a number.
	if _, err := f.st.Sign(t.Context(), f.facA, b.ID, domain.SignInput{Status: "signed", Destination: domain.Destination{Kind: "paper"}, At: at, ExpectedUpdatedAt: b.UpdatedAt.Add(-time.Second)}); !errors.Is(err, domain.ErrChanged) {
		t.Errorf("stale: %v", err)
	}
	// Sent to a pharmacy: the pharmacy facility and name are kept, the safety snapshot too.
	n, err := f.st.Sign(t.Context(), f.facA, b.ID, domain.SignInput{ActorID: f.doc, Status: "sent_to_pharmacy", At: at.Add(time.Hour), ExpectedUpdatedAt: b.UpdatedAt,
		Destination: domain.Destination{Kind: "pharmacy", PharmacyID: f.facB, PharmacyName: "Apotek B"},
		Safety:      []domain.SafetyIssue{{ItemIndex: 0, Level: "warning", Code: "x", Message: "check"}}})
	if err != nil || n != "RX-26-000002" {
		t.Fatalf("second: %s %v", n, err)
	}
	got, _ := f.st.Get(t.Context(), f.facA, b.ID)
	if got.Status != "sent_to_pharmacy" || got.Number != n || got.Destination == nil || got.Destination.PharmacyName != "Apotek B" || got.Destination.PharmacyID != f.facB ||
		got.SignedAt == nil || !got.SignedAt.Equal(at.Add(time.Hour)) || len(got.History) != 1 || got.History[0].Status != "sent_to_pharmacy" {
		t.Errorf("sent: %+v", got)
	}
	var snap string
	if err := f.pool.QueryRow(t.Context(), `SELECT safety_snapshot::text FROM prescriptions WHERE id = $1`, b.ID).Scan(&snap); err != nil || snap == "" || snap == "[]" {
		t.Errorf("snapshot %q %v", snap, err)
	}
	// Signed means immutable, in the store and in the database.
	if _, err := f.st.ReplaceDraft(t.Context(), f.facA, b.ID, domain.DraftContent{Items: items(), At: at}); !errors.Is(err, domain.ErrSigned) {
		t.Errorf("replace: %v", err)
	}
	if err := f.st.DeleteDraft(t.Context(), f.facA, b.ID); !errors.Is(err, domain.ErrSigned) {
		t.Errorf("delete: %v", err)
	}
	if _, err := f.st.Sign(t.Context(), f.facA, b.ID, domain.SignInput{Status: "signed", Destination: domain.Destination{Kind: "paper"}, At: at, ExpectedUpdatedAt: got.UpdatedAt}); !errors.Is(err, domain.ErrSigned) {
		t.Errorf("sign twice: %v", err)
	}
	for name, q := range map[string]string{
		"edit weight":   `UPDATE prescriptions SET weight_kg = 20 WHERE id = $1`,
		"edit author":   `UPDATE prescriptions SET doctor_user_id = (SELECT id FROM users WHERE email = 'dok2@a.test') WHERE id = $1`,
		"change number": `UPDATE prescriptions SET number = 'RX-26-999999' WHERE id = $1`,
		"delete":        `DELETE FROM prescriptions WHERE id = $1`,
		"edit item":     `UPDATE prescription_items SET dose = '50 mL' WHERE prescription_id = $1`,
		"delete item":   `DELETE FROM prescription_items WHERE prescription_id = $1`,
		"add item": `INSERT INTO prescription_items (prescription_id, facility_id, position, name, dose, frequency, duration)
			SELECT id, facility_id, 9, 'X', '1', '1', '1' FROM prescriptions WHERE id = $1`,
		"edit event": `UPDATE prescription_events SET status = 'draft' WHERE prescription_id = $1`,
	} {
		if _, err := f.pool.Exec(t.Context(), q, b.ID); err == nil {
			t.Errorf("%s must be refused by the database", name)
		}
	}
	// A draft can still be changed freely.
	if _, err := f.pool.Exec(t.Context(), `UPDATE prescription_items SET dose = '6 mL' WHERE prescription_id = (SELECT id FROM prescriptions WHERE status = 'draft' LIMIT 1)`); err != nil {
		t.Errorf("edit draft item: %v", err)
	}
	// A draft cannot claim a number, and a pharmacy destination needs a pharmacy.
	c := f.draft(t, f.doc, at)
	if _, err := f.pool.Exec(t.Context(), `UPDATE prescriptions SET number = 'RX-26-000009' WHERE id = $1`, c.ID); err == nil {
		t.Error("a draft with a number must be refused")
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE prescriptions SET status = 'signed', number = 'RX-26-000010', signed_at = now(), destination_kind = 'pharmacy' WHERE id = $1`, c.ID); err == nil {
		t.Error("a pharmacy destination without a pharmacy must be refused")
	}
}

func TestNumberYearUsesTheFacilityTimezone(t *testing.T) {
	f := newFixture(t, 10)
	if _, err := f.pool.Exec(t.Context(), `UPDATE facilities SET timezone = 'Asia/Jakarta' WHERE id = $1`, f.facA); err != nil {
		t.Fatal(err)
	}
	// 2026-12-31 18:00 UTC is already 2027-01-01 in Jakarta, and the counter restarts with the year.
	p := f.draft(t, f.doc, at)
	if n := f.sign(t, p, time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)); n != "RX-27-000001" {
		t.Errorf("number %s", n)
	}
	q := f.draft(t, f.doc, at)
	if n := f.sign(t, q, time.Date(2026, 12, 31, 16, 0, 0, 0, time.UTC)); n != "RX-26-000001" {
		t.Errorf("number %s", n)
	}
}

// TestParallelSignaturesGetUniqueGaplessNumbers signs many drafts at once on a pool of 2 connections: a transaction that
// asked the pool for a second connection while holding its own would deadlock here, and a number allocation that is not
// serialized would hand out duplicates or gaps.
func TestParallelSignaturesGetUniqueGaplessNumbers(t *testing.T) {
	f := newFixture(t, 2)
	const n = 24
	drafts := make([]domain.Prescription, n)
	for i := range drafts {
		drafts[i] = f.draft(t, f.doc, at.Add(time.Duration(i)*time.Second))
	}
	numbers := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range drafts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			numbers[i], errs[i] = f.st.Sign(t.Context(), f.facA, drafts[i].ID, domain.SignInput{ActorID: f.doc, Status: "signed", Destination: domain.Destination{Kind: "paper"},
				At: at.Add(time.Hour), ExpectedUpdatedAt: drafts[i].UpdatedAt})
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("sign %d: %v", i, err)
		}
	}
	slices.Sort(numbers)
	for i, num := range numbers {
		if want := fmt.Sprintf("RX-26-%06d", i+1); num != want {
			t.Fatalf("numbers must be 1..%d without gaps or duplicates, got %v", n, numbers)
		}
	}
}

// TestParallelMixedWritesOnTwoConnections runs every transactional path at once on a pool of 2 connections.
func TestParallelMixedWritesOnTwoConnections(t *testing.T) {
	f := newFixture(t, 2)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := f.st.CreateDraft(t.Context(), f.facA, domain.NewDraft{PatientID: f.patA, VisitID: f.visitA, DoctorID: f.doc, Items: items(), At: at})
			if err != nil {
				t.Errorf("create %d: %v", i, err)
				return
			}
			if _, err := f.st.ReplaceDraft(t.Context(), f.facA, p.ID, domain.DraftContent{Items: items()[:1], At: at.Add(time.Second)}); err != nil {
				t.Errorf("replace %d: %v", i, err)
				return
			}
			switch i % 3 {
			case 0:
				if err := f.st.DeleteDraft(t.Context(), f.facA, p.ID); err != nil {
					t.Errorf("delete %d: %v", i, err)
				}
			case 1:
				p, _ = f.st.Get(t.Context(), f.facA, p.ID)
				if _, err := f.st.Sign(t.Context(), f.facA, p.ID, domain.SignInput{ActorID: f.doc, Status: "signed", Destination: domain.Destination{Kind: "paper"}, At: at.Add(time.Minute), ExpectedUpdatedAt: p.UpdatedAt}); err != nil {
					t.Errorf("sign %d: %v", i, err)
				}
			default:
				p, _ = f.st.Get(t.Context(), f.facA, p.ID)
				if _, err := f.st.Sign(t.Context(), f.facA, p.ID, domain.SignInput{ActorID: f.doc, Status: "signed", Destination: domain.Destination{Kind: "paper"}, At: at.Add(time.Minute), ExpectedUpdatedAt: p.UpdatedAt}); err != nil {
					t.Errorf("sign %d: %v", i, err)
					return
				}
				if err := f.st.Void(t.Context(), f.facA, p.ID, domain.VoidInput{ActorID: f.doc, Reason: "x", At: at.Add(2 * time.Minute)}); err != nil {
					t.Errorf("void %d: %v", i, err)
				}
			}
		}()
	}
	wg.Wait()
}

// TestSimultaneousSignAndEditOfOneDraft: of a sign and an edit racing on one draft, the signature either carries the
// edit (edit first) or is refused as changed (edit slipped in between the read and the lock): never a signed
// prescription whose lines differ from what was checked.
func TestSimultaneousSignAndReplace(t *testing.T) {
	f := newFixture(t, 2)
	for range 10 {
		p := f.draft(t, f.doc, at)
		var signErr, replErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, signErr = f.st.Sign(t.Context(), f.facA, p.ID, domain.SignInput{ActorID: f.doc, Status: "signed", Destination: domain.Destination{Kind: "paper"}, At: at.Add(time.Minute), ExpectedUpdatedAt: p.UpdatedAt})
		}()
		go func() {
			defer wg.Done()
			_, replErr = f.st.ReplaceDraft(t.Context(), f.facA, p.ID, domain.DraftContent{Items: items()[:1], At: at.Add(time.Second)})
		}()
		wg.Wait()
		switch {
		case signErr == nil && replErr == nil:
			t.Fatal("both succeeded: the edit changed a prescription that was signed on the old content")
		case signErr == nil && !errors.Is(replErr, domain.ErrSigned):
			t.Fatalf("sign won, replace: %v", replErr)
		case signErr != nil && replErr != nil:
			t.Fatalf("both failed: %v / %v", signErr, replErr)
		case replErr == nil && !errors.Is(signErr, domain.ErrChanged):
			t.Fatalf("replace won, sign: %v", signErr)
		}
	}
}

func TestVoidRules(t *testing.T) {
	f := newFixture(t, 10)
	p := f.draft(t, f.doc, at)
	if err := f.st.Void(t.Context(), f.facA, p.ID, domain.VoidInput{ActorID: f.doc, Reason: "x", At: at}); !errors.Is(err, domain.ErrNotSigned) {
		t.Errorf("draft: %v", err)
	}
	// The pharmacy hand-off (#24) moves a sent prescription through these states.
	ph := f.pharmacies(t)
	p = f.sendTo(t, ph.p1, at)
	step := func(to string) {
		t.Helper()
		in := domain.TransitionInput{To: to, ActorID: ph.apt1, At: at}
		switch to {
		case "collected":
			in.Collection = &domain.Collection{Kind: "patient_or_guardian"}
		case "returned_to_doctor":
			in.Reason = "Wrong dose"
		}
		if _, err := f.st.PharmacyTransition(t.Context(), ph.p1, p.ID, in); err != nil {
			t.Fatal(err)
		}
	}
	voidWant := func(status string, want error) {
		t.Helper()
		if err := f.st.Void(t.Context(), f.facA, p.ID, domain.VoidInput{ActorID: f.doc, Reason: "x", At: at}); !errors.Is(err, want) {
			t.Errorf("%s: %v", status, err)
		}
	}
	step("preparing")
	voidWant("preparing", domain.ErrInPreparation)
	step("ready_for_pickup")
	voidWant("ready_for_pickup", domain.ErrInPreparation)
	step("collected")
	voidWant("collected", domain.ErrCollected)

	p = f.sendTo(t, ph.p1, at)
	step("returned_to_doctor")
	if err := f.st.Void(t.Context(), f.facA, p.ID, domain.VoidInput{ActorID: f.doc, Reason: "Wrong dose", At: at.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	got, _ := f.st.Get(t.Context(), f.facA, p.ID)
	if got.Status != "void" || got.VoidedAt == nil || got.VoidReason != "Wrong dose" || got.History[len(got.History)-1].Status != "void" {
		t.Errorf("void: %+v", got)
	}
	if err := f.st.Void(t.Context(), f.facA, p.ID, domain.VoidInput{ActorID: f.doc, Reason: "again", At: at}); !errors.Is(err, domain.ErrAlreadyVoid) {
		t.Errorf("twice: %v", err)
	}
}

func TestListAndCursor(t *testing.T) {
	f := newFixture(t, 10)
	var ids []string
	for i := range 5 {
		doc := f.doc
		if i == 3 {
			doc = f.doc2
		}
		p := f.draft(t, doc, at.Add(time.Duration(i)*time.Minute))
		if i != 2 && i != 4 {
			f.sign(t, p, at.Add(time.Duration(i)*time.Minute))
		}
		ids = append(ids, p.ID)
	}
	collect := func(fl domain.ListFilter) []string {
		t.Helper()
		rows, err := f.st.List(t.Context(), f.facA, fl)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	// Doctor 1 sees theirs (a draft included), newest first, and not doctor 2's draft-or-not unless asked for the whole facility.
	if got := collect(domain.ListFilter{ViewerID: f.doc, DoctorID: f.doc, Limit: 10}); !slices.Equal(got, []string{ids[4], ids[2], ids[1], ids[0]}) {
		t.Errorf("doctor: %v", got)
	}
	// An admin sees every signed prescription but no one's draft.
	if got := collect(domain.ListFilter{ViewerID: f.doc2 /* an admin has no drafts */, Limit: 10}); !slices.Equal(got, []string{ids[3], ids[1], ids[0]}) {
		t.Errorf("facility: %v", got)
	}
	if got := collect(domain.ListFilter{ViewerID: f.doc, DoctorID: f.doc, Statuses: []string{"draft"}, Limit: 10}); !slices.Equal(got, []string{ids[4], ids[2]}) {
		t.Errorf("status: %v", got)
	}
	if got := collect(domain.ListFilter{ViewerID: f.doc, DoctorID: f.doc, VisitID: f.visitA, PatientID: f.patA, From: "2026-12-02", To: "2026-12-02", Limit: 10}); len(got) != 4 {
		t.Errorf("filters: %v", got)
	}
	if got := collect(domain.ListFilter{ViewerID: f.doc, DoctorID: f.doc, From: "2026-12-03", Limit: 10}); len(got) != 0 {
		t.Errorf("from: %v", got)
	}
	// Keyset paging: Limit+1 rows come back and the cursor continues after the last shown row.
	first, _ := f.st.List(t.Context(), f.facA, domain.ListFilter{ViewerID: f.doc, DoctorID: f.doc, Limit: 2})
	if len(first) != 3 {
		t.Fatalf("limit+1: %d", len(first))
	}
	cur := &domain.Cursor{At: first[1].CreatedAt, ID: first[1].ID}
	if got := collect(domain.ListFilter{ViewerID: f.doc, DoctorID: f.doc, Limit: 2, Cursor: cur}); !slices.Equal(got, []string{ids[1], ids[0]}) {
		t.Errorf("page 2: %v", got)
	}
	rows, _ := f.st.List(t.Context(), f.facA, domain.ListFilter{ViewerID: f.doc, DoctorID: f.doc, Limit: 10})
	if rows[0].ItemsSummary != "Paracetamol syrup, Compound powder packets" || rows[0].PatientName != "Salsabila" || rows[0].Status != "draft" || rows[0].Number != "" {
		t.Errorf("summary: %+v", rows[0])
	}
}

func TestCurrentMedicinesAndVisitIDs(t *testing.T) {
	f := newFixture(t, 10)
	if _, err := f.pool.Exec(t.Context(), `UPDATE facilities SET timezone = 'Asia/Jakarta' WHERE id = $1`, f.facA); err != nil {
		t.Fatal(err)
	}
	old := f.draft(t, f.doc, at.AddDate(0, 0, -100))
	f.sign(t, old, at.AddDate(0, 0, -100))
	voided := f.draft(t, f.doc, at)
	f.sign(t, voided, at)
	if err := f.st.Void(t.Context(), f.facA, voided.ID, domain.VoidInput{ActorID: f.doc, Reason: "x", At: at}); err != nil {
		t.Fatal(err)
	}
	f.draft(t, f.doc, at) // a draft
	good := f.draft(t, f.doc, at)
	// Signed at 20:00 UTC: the facility-local day is the next one in Jakarta.
	f.sign(t, good, time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC))

	rows, err := f.st.CurrentMedicines(t.Context(), f.facA, f.patA, at.AddDate(0, 0, -90))
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows: %+v %v", rows, err)
	}
	if rows[0].PrescriptionID != good.ID || rows[0].Item.Name != "Paracetamol syrup" || rows[1].Item.Name != "Compound powder packets" || rows[0].SinceDate != "2026-12-03" ||
		rows[0].Item.Dose != "5 mL" || rows[0].Item.Frequency != "3 times a day, after meals" || rows[0].Item.Duration != "3 days" {
		t.Errorf("rows: %+v", rows)
	}
	ids, err := f.st.IDsForVisit(t.Context(), f.facA, f.visitA)
	if err != nil || !slices.Equal(ids, []string{old.ID, good.ID}) {
		t.Errorf("visit ids %v (old %s good %s): %v", ids, old.ID, good.ID, err)
	}
}
