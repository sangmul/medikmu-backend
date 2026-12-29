package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/emergency/domain"
	"github.com/sangmul/medikmu-backend/internal/emergency/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

type fixture struct {
	st         *store.Postgres
	pool       *pgxpool.Pool
	fac, other string
	user       string
	patient    string
}

func newFixture(t *testing.T) fixture {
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
	cfg, _ := pgxpool.ParseConfig(url)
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
	fx := fixture{st: store.New(pool), pool: pool}
	for _, dst := range []*string{&fx.fac, &fx.other} {
		if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik', 'clinic') RETURNING id`).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ('dr@example.test', 'x', 'dr. Rina') RETURNING id`).Scan(&fx.user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at) VALUES ($1, 'MRN-1', 'Budi Santoso', 'M', '1980-01-01', '0800', 'private', now()) RETURNING id`, fx.fac).Scan(&fx.patient); err != nil {
		t.Fatal(err)
	}
	return fx
}

func iv(v int) *int { return &v }

var t0 = time.Date(2026, 10, 21, 7, 20, 0, 0, time.UTC) // 14:20 in Jakarta

func (f fixture) arrive(t *testing.T, fac string, triage int, at time.Time) domain.Case {
	t.Helper()
	c, err := f.st.Register(context.Background(), fac, domain.NewCase{Name: "Unknown male", Age: "about 40 years", Sex: "unknown", Arrival: "ambulance", Complaint: "Found unconscious",
		Triage: triage, By: f.user, ByName: "Ns. Wulan", Now: at, Year: 2026})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (f fixture) treated(t *testing.T, fac string, triage int, at time.Time) domain.Case {
	t.Helper()
	c := f.arrive(t, fac, triage, at)
	if _, _, err := f.st.StartTreatment(context.Background(), fac, c.ID, f.user, "dr. Rina", at.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRegisterNumbersAndFirstReading(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := domain.Reading{At: t0, By: "Ns. Wulan", HR: iv(120), SpO2: iv(88)}
	c, err := f.st.Register(ctx, f.fac, domain.NewCase{Name: "Unknown male", Sex: "unknown", Arrival: "ambulance", Complaint: "Crash", Triage: 1, First: &r, By: f.user, ByName: "Ns. Wulan", Now: t0, Year: 2026})
	if err != nil || c.Number != "ER-26-001" || c.Status != domain.Waiting || len(c.Readings) != 1 || *c.Readings[0].SpO2 != 88 ||
		len(c.Notes) != 1 || c.Notes[0].Text != "Arrived: Ambulance. Triage level 1." || c.PatientID != "" {
		t.Fatalf("register = %+v err=%v", c, err)
	}
	// The number is a counter, not a row count: another facility starts at 1, a new year restarts.
	if n := f.arrive(t, f.fac, 3, t0).Number; n != "ER-26-002" {
		t.Fatalf("second = %s", n)
	}
	if n := f.arrive(t, f.other, 3, t0).Number; n != "ER-26-001" {
		t.Fatalf("other facility = %s", n)
	}
	if n, _ := f.st.Register(ctx, f.fac, domain.NewCase{Name: "x", Sex: "F", Arrival: "walk_in", Complaint: "abc", Triage: 5, By: f.user, ByName: "n", Now: t0, Year: 2027}); n.Number != "ER-27-001" {
		t.Fatalf("new year = %s", n.Number)
	}
}

func TestNumbersAreUniqueUnderRace(t *testing.T) {
	f := newFixture(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[string]bool{}
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := f.st.Register(context.Background(), f.fac, domain.NewCase{Name: "x", Sex: "F", Arrival: "walk_in", Complaint: "abc", Triage: 4, By: f.user, ByName: "n", Now: t0, Year: 2026})
			mu.Lock()
			defer mu.Unlock()
			if err != nil || seen[c.Number] {
				t.Errorf("number %q err=%v", c.Number, err)
			}
			seen[c.Number] = true
		}()
	}
	wg.Wait()
	if len(seen) != 12 {
		t.Fatalf("%d distinct numbers", len(seen))
	}
}

func TestQueueOrderAndList(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := f.arrive(t, f.fac, 3, t0)                    // level 3, first
	b := f.arrive(t, f.fac, 3, t0.Add(time.Minute))   // level 3, second
	c := f.arrive(t, f.fac, 1, t0.Add(2*time.Minute)) // level 1, last but most urgent
	d := f.arrive(t, f.fac, 5, t0.Add(-time.Hour))    // level 5, oldest
	f.arrive(t, f.other, 1, t0)
	q, err := f.st.Queue(ctx, f.fac)
	if err != nil || len(q) != 4 || q[0].ID != c.ID || q[1].ID != a.ID || q[2].ID != b.ID || q[3].ID != d.ID {
		t.Fatalf("queue = %+v err=%v", q, err)
	}
	if _, _, err := f.st.StartTreatment(ctx, f.fac, c.ID, f.user, "dr. Rina", t0.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if q, _ := f.st.Queue(ctx, f.fac); len(q) != 3 {
		t.Fatalf("a seen case leaves the queue: %d", len(q))
	}
	tests := []struct {
		name string
		f    domain.ListFilter
		want int
	}{
		{"active by default", domain.ListFilter{Statuses: domain.ActiveStatuses}, 4},
		{"waiting only", domain.ListFilter{Statuses: []string{domain.Waiting}}, 3},
		{"in treatment", domain.ListFilter{Statuses: []string{domain.InTreatment}}, 1},
		{"closed", domain.ListFilter{Statuses: []string{domain.Discharged, domain.Referred}}, 0},
		{"by level", domain.ListFilter{Triage: 3}, 2},
		{"by name", domain.ListFilter{Q: "unknown"}, 4},
		{"by number", domain.ListFilter{Q: "ER-26-003"}, 1},
		{"wildcards are literal", domain.ListFilter{Q: "%"}, 0},
	}
	for _, tc := range tests {
		tc.f.Limit = 50
		got, _, err := f.st.List(ctx, f.fac, tc.f)
		if err != nil || len(got) != tc.want {
			t.Errorf("%s: %d, want %d (err=%v)", tc.name, len(got), tc.want, err)
		}
	}
	w, _, _ := f.st.List(ctx, f.fac, domain.ListFilter{Statuses: []string{domain.Waiting}, Limit: 50})
	if w[0].ID != a.ID || w[2].ID != d.ID {
		t.Fatalf("waiting list is in queue order: %+v", w)
	}
	from, to := t0.Add(-30*time.Minute), t0.Add(30*time.Minute)
	if day, _, _ := f.st.List(ctx, f.fac, domain.ListFilter{From: &from, To: &to, Limit: 50}); len(day) != 3 {
		t.Fatalf("arrival window = %d", len(day))
	}
	page, next, _ := f.st.List(ctx, f.fac, domain.ListFilter{Limit: 3})
	rest, end, _ := f.st.List(ctx, f.fac, domain.ListFilter{Limit: 3, Cursor: next})
	if len(page) != 3 || next == "" || len(rest) != 1 || end != "" || rest[0].ID == page[0].ID {
		t.Fatalf("paging: %d %q %d %q", len(page), next, len(rest), end)
	}
	if _, _, err := f.st.List(ctx, f.fac, domain.ListFilter{Limit: 3, Cursor: "junk"}); !errors.Is(err, domain.ErrInvalidCursor) {
		t.Fatalf("bad cursor: %v", err)
	}
	if got, _, _ := f.st.List(ctx, f.other, domain.ListFilter{Limit: 50}); len(got) != 1 {
		t.Fatalf("another facility lists %d", len(got))
	}
}

func TestStartTreatmentStateAndUrgentAhead(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	urgent := f.arrive(t, f.fac, 2, t0)
	calm := f.arrive(t, f.fac, 4, t0.Add(time.Minute))
	same := f.arrive(t, f.fac, 4, t0.Add(2*time.Minute))
	c, ahead, err := f.st.StartTreatment(ctx, f.fac, calm.ID, f.user, "dr. Rina", t0.Add(10*time.Minute))
	if err != nil || c.Status != domain.InTreatment || c.SeenAt == nil || c.AttendedBy != "dr. Rina" || c.Notes[len(c.Notes)-1].Text != "Seen by dr. Rina." {
		t.Fatalf("start = %+v err=%v", c, err)
	}
	if len(ahead) != 1 || ahead[0].ID != urgent.ID {
		t.Fatalf("ahead = %+v: only more urgent waiting cases are listed", ahead)
	}
	if _, _, err := f.st.StartTreatment(ctx, f.fac, calm.ID, f.user, "dr. Rina", t0); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("twice: %v", err)
	}
	if _, _, err := f.st.StartTreatment(ctx, f.other, same.ID, f.user, "x", t0); !errors.Is(err, domain.ErrCaseNotFound) {
		t.Fatalf("foreign: %v", err)
	}
	// Racing takes: one wins.
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, bad := 0, 0
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := f.st.StartTreatment(ctx, f.fac, same.ID, f.user, "dr. Rina", t0.Add(11*time.Minute))
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				ok++
			} else if errors.Is(err, domain.ErrBadTransition) {
				bad++
			} else {
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 1 || bad != 5 {
		t.Fatalf("ok=%d bad=%d", ok, bad)
	}
}

func TestReadingsNotesAndTriage(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := f.arrive(t, f.fac, 3, t0)
	r, triage, err := f.st.AddReading(ctx, f.fac, c.ID, domain.Reading{At: t0.Add(time.Minute), By: "Ns. Wulan", HR: iv(138), Note: "Febrile"})
	if err != nil || triage != 3 || *r.HR != 138 {
		t.Fatalf("reading = %+v triage=%d err=%v", r, triage, err)
	}
	if _, err := f.st.ChangeTriage(ctx, f.fac, c.ID, 3, "same", "Ns. Wulan", t0); !errors.Is(err, domain.ErrSameLevel) {
		t.Fatalf("same level: %v", err)
	}
	up, err := f.st.ChangeTriage(ctx, f.fac, c.ID, 2, "SpO2 dropped to 92%", "Ns. Wulan", t0.Add(2*time.Minute))
	if err != nil || up.Triage != 2 || up.Notes[len(up.Notes)-1].Text != "Triage level 3 to 2: SpO2 dropped to 92%" {
		t.Fatalf("triage = %+v err=%v", up, err)
	}
	if _, err := f.st.AddNote(ctx, f.fac, c.ID, domain.Note{At: t0, By: "x", Text: "IV line placed."}); err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func() error{
		"reading": func() error {
			_, _, err := f.st.AddReading(ctx, f.other, c.ID, domain.Reading{At: t0, HR: iv(80)})
			return err
		},
		"note":   func() error { _, err := f.st.AddNote(ctx, f.other, c.ID, domain.Note{At: t0, Text: "x"}); return err },
		"triage": func() error { _, err := f.st.ChangeTriage(ctx, f.other, c.ID, 1, "reason", "x", t0); return err },
		"get":    func() error { _, err := f.st.Get(ctx, f.other, c.ID); return err },
	} {
		if err := call(); !errors.Is(err, domain.ErrCaseNotFound) {
			t.Errorf("%s from another facility: %v", name, err)
		}
	}
	// A closed case refuses readings and triage changes but still takes notes.
	cl := f.treated(t, f.fac, 4, t0)
	if _, _, err := f.st.AddReading(ctx, f.fac, cl.ID, domain.Reading{At: t0, HR: iv(80)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Close(ctx, f.fac, cl.ID, domain.CloseRecord{Kind: domain.Discharged, Text: "Advice given", ByName: "dr. Rina", Now: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.st.AddReading(ctx, f.fac, cl.ID, domain.Reading{At: t0, HR: iv(80)}); !errors.Is(err, domain.ErrCaseClosed) {
		t.Fatalf("reading after close: %v", err)
	}
	if _, err := f.st.ChangeTriage(ctx, f.fac, cl.ID, 2, "reason", "x", t0); !errors.Is(err, domain.ErrCaseClosed) {
		t.Fatalf("triage after close: %v", err)
	}
	if _, err := f.st.AddNote(ctx, f.fac, cl.ID, domain.Note{At: t0, By: "x", Text: "Late documentation."}); err != nil {
		t.Fatalf("note after close: %v", err)
	}
}

func TestObservationBeds(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	beds, err := f.st.Beds(ctx, f.fac)
	if err != nil || len(beds) != 4 || beds[0].Name != "OBS-1" || beds[3].Name != "OBS-4" {
		t.Fatalf("beds = %+v err=%v", beds, err)
	}
	a := f.treated(t, f.fac, 3, t0)
	b := f.treated(t, f.fac, 3, t0)
	w := f.arrive(t, f.fac, 3, t0)
	if _, err := f.st.StartObservation(ctx, f.fac, w.ID, "OBS-1", 60, "x", t0); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("observation from waiting: %v", err)
	}
	if _, err := f.st.StartObservation(ctx, f.fac, a.ID, "OBS-9", 60, "x", t0); !errors.Is(err, domain.ErrBedNotFound) {
		t.Fatalf("unknown bed: %v", err)
	}
	obs, err := f.st.StartObservation(ctx, f.fac, a.ID, "obs-2", 60, "dr. Rina", t0.Add(10*time.Minute))
	if err != nil || obs.Status != domain.Observation || obs.Bed != "OBS-2" || obs.ReviewAt == nil || !obs.ReviewAt.Equal(t0.Add(70*time.Minute)) ||
		obs.Notes[len(obs.Notes)-1].Text != "Under observation in OBS-2, next review 15:30." {
		t.Fatalf("observation = %+v err=%v", obs, err)
	}
	if _, err := f.st.StartObservation(ctx, f.fac, b.ID, "OBS-2", 60, "x", t0); !errors.Is(err, domain.ErrBedOccupied) {
		t.Fatalf("occupied: %v", err)
	}
	if beds, _ := f.st.Beds(ctx, f.fac); beds[1].CaseID != a.ID || beds[0].CaseID != "" {
		t.Fatalf("beds = %+v", beds)
	}
	if rv, err := f.st.ScheduleReview(ctx, f.fac, a.ID, 30, "x", t0.Add(10*time.Minute)); err != nil || !rv.ReviewAt.Equal(t0.Add(40*time.Minute)) {
		t.Fatalf("review = %+v err=%v", rv, err)
	}
	if _, err := f.st.ScheduleReview(ctx, f.fac, b.ID, 30, "x", t0); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("review outside observation: %v", err)
	}
	// Racing admissions into the one free bed: the unique index lets one in.
	var cases []string
	for i := 0; i < 5; i++ {
		cases = append(cases, f.treated(t, f.fac, 3, t0).ID)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, busy := 0, 0
	for _, id := range cases {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			_, err := f.st.StartObservation(ctx, f.fac, id, "OBS-4", 30, "x", t0)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, domain.ErrBedOccupied):
				busy++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}(id)
	}
	wg.Wait()
	if ok != 1 || busy != 4 {
		t.Fatalf("ok=%d busy=%d", ok, busy)
	}
	// Closing frees the bed.
	if _, err := f.st.Close(ctx, f.fac, a.ID, domain.CloseRecord{Kind: domain.Referred, Text: "Needs CT", Destination: "RSUP", Transport: "Ambulance", ByName: "dr. Rina", Now: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if beds, _ := f.st.Beds(ctx, f.fac); beds[1].CaseID != "" {
		t.Fatalf("bed not freed: %+v", beds)
	}
	// Another facility has its own beds.
	if beds, _ := f.st.Beds(ctx, f.other); len(beds) != 4 || beds[3].CaseID != "" {
		t.Fatalf("other facility beds = %+v", beds)
	}
}

func TestCloseRules(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	disch := func(id string) error {
		_, err := f.st.Close(ctx, f.fac, id, domain.CloseRecord{Kind: domain.Discharged, Text: "Advice given", ByName: "dr. Rina", Now: t0.Add(time.Hour)})
		return err
	}
	w := f.arrive(t, f.fac, 4, t0)
	if err := disch(w.ID); !errors.Is(err, domain.ErrNotSeen) {
		t.Fatalf("waiting case: %v", err)
	}
	c := f.treated(t, f.fac, 4, t0)
	if err := disch(c.ID); !errors.Is(err, domain.ErrNoReadings) {
		t.Fatalf("no readings: %v", err)
	}
	if _, _, err := f.st.AddReading(ctx, f.fac, c.ID, domain.Reading{At: t0, By: "x", Note: "Looks well"}); err != nil {
		t.Fatal(err)
	}
	if err := disch(c.ID); !errors.Is(err, domain.ErrNoReadings) {
		t.Fatalf("a note is not a set of readings: %v", err)
	}
	_, _, _ = f.st.AddReading(ctx, f.fac, c.ID, domain.Reading{At: t0.Add(time.Minute), By: "x", SpO2: iv(91)})
	var worry *domain.WorryingError
	if err := disch(c.ID); !errors.As(err, &worry) || worry.Hint.Level != 2 || worry.Hint.Why != "Oxygen under 94%" {
		t.Fatalf("worrying: %v", err)
	}
	// A referral is not blocked by worrying readings, and needs no readings.
	rc := f.treated(t, f.fac, 2, t0)
	out, err := f.st.Close(ctx, f.fac, rc.ID, domain.CloseRecord{Kind: domain.Referred, Text: "Suspected bleed", Destination: "RSUP Hasan Sadikin", Transport: "Ambulance with a nurse", ByName: "dr. Rina", Now: t0.Add(time.Hour)})
	if err != nil || out.Status != domain.Referred || out.ClosedAt == nil || out.Outcome.Destination != "RSUP Hasan Sadikin" || out.Bed != "" || out.ReviewAt != nil ||
		out.Notes[len(out.Notes)-1].Text != "Referred to RSUP Hasan Sadikin: Suspected bleed" {
		t.Fatalf("referred = %+v err=%v", out, err)
	}
	// A recovered patient goes home; a newer calm reading replaces the worrying one.
	_, _, _ = f.st.AddReading(ctx, f.fac, c.ID, domain.Reading{At: t0.Add(2 * time.Minute), By: "x", SpO2: iv(98)})
	if err := disch(c.ID); err != nil {
		t.Fatalf("discharge: %v", err)
	}
	if err := disch(c.ID); !errors.Is(err, domain.ErrCaseClosed) {
		t.Fatalf("closing twice: %v", err)
	}
	if _, err := f.st.StartObservation(ctx, f.fac, c.ID, "OBS-1", 30, "x", t0); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("a closed case is never reopened: %v", err)
	}
	if _, err := f.st.Close(ctx, f.other, rc.ID, domain.CloseRecord{Kind: domain.Discharged, Text: "abc"}); !errors.Is(err, domain.ErrCaseNotFound) {
		t.Fatalf("foreign: %v", err)
	}
}

func TestLinkPatient(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := f.arrive(t, f.fac, 1, t0)
	p := domain.Ident{PatientID: f.patient, Name: "Budi Santoso", Age: "46 years", Sex: "M"}
	if _, err := f.st.LinkPatient(ctx, f.other, c.ID, p, "x", t0); !errors.Is(err, domain.ErrCaseNotFound) {
		t.Fatalf("foreign: %v", err)
	}
	got, err := f.st.LinkPatient(ctx, f.fac, c.ID, p, "Ns. Wulan", t0.Add(time.Minute))
	if err != nil || got.PatientID != f.patient || got.Name != "Budi Santoso" || got.Sex != "M" || got.Notes[len(got.Notes)-1].Text != "Identified as Budi Santoso (was Unknown male)." {
		t.Fatalf("link = %+v err=%v", got, err)
	}
	if _, err := f.st.LinkPatient(ctx, f.fac, c.ID, p, "x", t0); !errors.Is(err, domain.ErrAlreadyLinked) {
		t.Fatalf("twice: %v", err)
	}
}

func TestSummaryAndExport(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	day := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)
	a := f.arrive(t, f.fac, 1, day.Add(time.Hour))
	b := f.arrive(t, f.fac, 3, day.Add(2*time.Hour))
	f.arrive(t, f.fac, 3, day.Add(3*time.Hour))
	old := f.arrive(t, f.fac, 4, day.Add(-48*time.Hour)) // arrived two days earlier, still waiting
	_ = old
	f.arrive(t, f.other, 1, day.Add(time.Hour))
	_, _, _ = f.st.StartTreatment(ctx, f.fac, a.ID, f.user, "dr. Rina", day.Add(time.Hour+4*time.Minute))    // waited 4
	_, _, _ = f.st.StartTreatment(ctx, f.fac, b.ID, f.user, "dr. Rina", day.Add(2*time.Hour+10*time.Minute)) // waited 10
	_, _, _ = f.st.AddReading(ctx, f.fac, a.ID, domain.Reading{At: day.Add(2 * time.Hour), By: "x", HR: iv(80)})
	if _, err := f.st.Close(ctx, f.fac, a.ID, domain.CloseRecord{Kind: domain.Referred, Text: "Needs CT", Destination: "RSUP", Transport: "Ambulance", ByName: "dr. Rina", Now: day.Add(3 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	s, err := f.st.Summary(ctx, f.fac, day, day.Add(24*time.Hour))
	if err != nil || s.Arrived != 3 || s.Waiting != 2 || s.InTreatment != 1 || s.Observing != 0 || s.Closed != 1 || s.Referred != 1 ||
		s.AvgWaitMinutes == nil || *s.AvgWaitMinutes != 7 || s.ByLevel[1] != 1 || s.ByLevel[3] != 2 || s.ByLevel[2] != 0 || s.ByLevel[4] != 0 {
		t.Fatalf("summary = %+v err=%v", s, err)
	}
	if e, _ := f.st.Summary(ctx, f.fac, day.AddDate(0, 0, 30), day.AddDate(0, 0, 31)); e.AvgWaitMinutes != nil || e.Arrived != 0 {
		t.Fatalf("an empty day = %+v", e)
	}
	rows, err := f.st.Export(ctx, f.fac, day, day.Add(24*time.Hour))
	if err != nil || len(rows) != 3 || rows[0].Case.ID != a.ID || rows[0].Case.Outcome == nil {
		t.Fatalf("export = %d err=%v", len(rows), err)
	}
	if rows, _ := f.st.Export(ctx, f.other, day, day.Add(24*time.Hour)); len(rows) != 1 {
		t.Fatalf("other facility export = %d", len(rows))
	}
}
