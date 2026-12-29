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

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/appointments/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

// newStore runs against a real Postgres (TEST_DATABASE_URL) in a throwaway schema with every migration applied.
// Skipped when the variable is not set.
func newStore(t *testing.T) (*store.Postgres, *pgxpool.Pool) {
	t.Helper()
	return newStoreSized(t, 20)
}

// newStoreSized is newStore with an explicit pool size, to prove the store never needs a second connection
// while it holds one.
func newStoreSized(t *testing.T, maxConns int32) (*store.Postgres, *pgxpool.Pool) {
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
	cfg.MaxConns = maxConns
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

func newFacility(t *testing.T, pool *pgxpool.Pool, tz string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(), `INSERT INTO facilities (name, kind, timezone) VALUES ('Klinik', 'clinic', $1) RETURNING id::text`, tz).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func newMember(t *testing.T, pool *pgxpool.Pool, facilityID, name, role string) string {
	t.Helper()
	var id string
	email := fmt.Sprintf("%s-%d@example.com", role, time.Now().UnixNano())
	if err := pool.QueryRow(context.Background(), `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, email, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	addMembership(t, pool, id, facilityID, role)
	return id
}

func addMembership(t *testing.T, pool *pgxpool.Pool, userID, facilityID, role string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, userID, facilityID, role); err != nil {
		t.Fatal(err)
	}
}

func newPatient(t *testing.T, pool *pgxpool.Pool, facilityID, name, mrn string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, $2, $3, 'M', '2021-03-09', '0812', 'private', now()) RETURNING id::text`, facilityID, mrn, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

var base = time.Date(2030, 3, 4, 1, 0, 0, 0, time.UTC) // 08:00 WIB, a Monday far in the future

func booking(facility, doctor, patient string, start time.Time, minutes int) domain.Appointment {
	a := domain.Appointment{FacilityID: facility, Doctor: domain.Person{ID: doctor}, StartsAt: start, Minutes: minutes,
		Kind: domain.KindInPerson, VisitType: domain.VisitInPerson, Source: domain.SourceStaff, Reason: "Check-up"}
	if patient != "" {
		a.Patient = &domain.PatientRef{ID: patient}
	}
	return a
}

func TestCreateGetAndEvents(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. Anindya", "doctor")
	front := newMember(t, pool, fac, "Rina", "staff")
	pat := newPatient(t, pool, fac, "Kenzo Pratama", "RM-000014")

	in := booking(fac, doc, pat, base, 30)
	in.BookingCode, in.Room, in.Note, in.ReminderRequested = "AP-4821", "R1", "Bring the vaccine card", true
	a, err := st.Create(ctx, in, front)
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == "" || a.Status != "booked" || !a.EndsAt.Equal(base.Add(30*time.Minute)) || a.Doctor.FullName != "dr. Anindya" ||
		a.Patient == nil || a.Patient.MRN != "RM-000014" || a.Patient.BirthDate.Format("2006-01-02") != "2021-03-09" ||
		a.BookingCode != "AP-4821" || a.Room != "R1" || !a.ReminderRequested || a.CreatedBy != front {
		t.Fatalf("created: %+v", a)
	}
	got, err := st.Get(ctx, fac, a.ID)
	if err != nil || got.ID != a.ID || got.Patient == nil {
		t.Fatalf("get: %+v %v", got, err)
	}
	ev, err := st.Events(ctx, fac, a.ID)
	if err != nil || len(ev) != 1 || ev[0].Status != "booked" || ev[0].Actor == nil || ev[0].Actor.FullName != "Rina" {
		t.Fatalf("events: %+v %v", ev, err)
	}
	// A patient-app booking keeps its snapshot and has no patients row yet.
	req := booking(fac, doc, "", base.Add(time.Hour), 30)
	req.Source, req.BookedByUserID = domain.SourceBooking, front
	req.RequestedPatient = &domain.RequestedPatient{FullName: "Salsabila Nur", BirthDate: "2024-07-14", Sex: "F", Phone: "+628123456789"}
	r, err := st.Create(ctx, req, front)
	if err != nil || r.Patient != nil || r.RequestedPatient == nil || r.RequestedPatient.FullName != "Salsabila Nur" || r.RequestedPatient.Phone != "+628123456789" || r.BookedByUserID != front {
		t.Fatalf("requested: %+v %v", r, err)
	}
	// Booking codes are unique per facility.
	dup := booking(fac, doc, pat, base.Add(2*time.Hour), 30)
	dup.BookingCode = "AP-4821"
	if _, err := st.Create(ctx, dup, front); !errors.Is(err, domain.ErrCodeTaken) {
		t.Fatalf("dup code: %v", err)
	}
	// Malformed or foreign ids are simply not found.
	for _, id := range []string{"nope", "00000000-0000-4000-8000-000000000000"} {
		if _, err := st.Get(ctx, fac, id); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("get %s: %v", id, err)
		}
	}
}

func TestOverlapConstraintAndConflictLookup(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Makassar") // UTC+8
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	doc2 := newMember(t, pool, fac, "dr. B", "doctor")
	pat := newPatient(t, pool, fac, "Kenzo", "RM-000001")

	first, err := st.Create(ctx, booking(fac, doc, pat, base, 30), "")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		doctor string
		start  time.Time
		mins   int
		taken  bool
	}{
		{"same", doc, base, 30, true},
		{"inside", doc, base.Add(10 * time.Minute), 10, true},
		{"partial before", doc, base.Add(-20 * time.Minute), 30, true},
		{"back to back after", doc, base.Add(30 * time.Minute), 30, false},
		{"back to back before", doc, base.Add(-30 * time.Minute), 30, false},
		{"other doctor", doc2, base, 30, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := st.Create(ctx, booking(fac, tt.doctor, pat, tt.start, tt.mins), "")
			var s *domain.SlotTakenError
			if tt.taken {
				if !errors.As(err, &s) || s.ConflictID != first.ID || s.ConflictTime != "09:00" { // 01:00Z = 09:00 WITA
					t.Fatalf("want slot taken by %s at 09:00, got %v", first.ID, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
	// Cancelled, no-show and open blocks do not occupy the slot (the partial exclusion predicate).
	if _, err := st.Cancel(ctx, fac, first.ID, "", "changed my mind", time.Now()); err != nil {
		t.Fatal(err)
	}
	again, err := st.Create(ctx, booking(fac, doc, pat, base, 30), "")
	if err != nil {
		t.Fatalf("slot freed by cancel: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE appointments SET status = 'no_show' WHERE id = $1`, again.ID); err != nil {
		t.Fatal(err)
	}
	open := booking(fac, doc, "", base, 60)
	open.Kind = domain.KindOpen
	if _, err := st.Create(ctx, open, ""); err != nil {
		t.Fatalf("open block: %v", err)
	}
	if _, err := st.Create(ctx, booking(fac, doc, pat, base, 30), ""); err != nil {
		t.Fatalf("slot freed by no-show, open block does not block: %v", err)
	}
	// A direct insert that bypasses the store hits the constraint itself (the database is the guard).
	_, err = pool.Exec(ctx, `INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes)
		VALUES ($1, $2, $3, $4, 30)`, fac, doc, pat, base)
	if err == nil {
		t.Fatal("raw overlapping insert must be rejected by appointments_no_overlap")
	}
	// Un-cancelling into an overlap is rejected too (UPDATE path of the exclusion constraint).
	if _, err := pool.Exec(ctx, `UPDATE appointments SET status = 'booked' WHERE id = $1`, first.ID); err == nil {
		t.Fatal("reviving a cancelled visit into an occupied slot must fail")
	}
}

func TestParallelBookingsExactlyOneWins(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	pat := newPatient(t, pool, fac, "Kenzo", "RM-000001")

	const n = 12
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = st.Create(ctx, booking(fac, doc, pat, base, 30), "")
		}()
	}
	close(start)
	wg.Wait()
	ok, taken := 0, 0
	for _, err := range errs {
		var s *domain.SlotTakenError
		switch {
		case err == nil:
			ok++
		case errors.As(err, &s):
			taken++
		default:
			t.Errorf("unexpected: %v", err)
		}
	}
	if ok != 1 || taken != n-1 {
		t.Fatalf("created %d, slot_taken %d (want 1 and %d)", ok, taken, n-1)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM appointments WHERE doctor_user_id = $1`, doc).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows %d %v", rows, err)
	}
}

// A pool smaller than the number of racers must not deadlock: a conflicting insert may not hold its transaction's
// connection while it looks up the visit it clashed with (this hung CI, whose pool is smaller than a laptop's).
func TestParallelConflictsDoNotDeadlockASmallPool(t *testing.T) {
	st, pool := newStoreSized(t, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	pat := newPatient(t, pool, fac, "Kenzo", "RM-000001")

	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = st.Create(ctx, booking(fac, doc, pat, base, 30), "")
		}()
	}
	close(start)
	wg.Wait()
	ok := 0
	for _, err := range errs {
		var s *domain.SlotTakenError
		switch {
		case err == nil:
			ok++
		case errors.As(err, &s):
		default:
			t.Errorf("unexpected: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("created %d, want exactly 1", ok)
	}
}

func TestFacilityIsolation(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	facA, facB := newFacility(t, pool, "Asia/Jakarta"), newFacility(t, pool, "Asia/Jakarta")
	docA := newMember(t, pool, facA, "dr. A", "doctor")
	docB := newMember(t, pool, facB, "dr. B", "doctor")
	nurseA := newMember(t, pool, facA, "Ners", "nurse")
	patA := newPatient(t, pool, facA, "Kenzo", "RM-000001")
	patB := newPatient(t, pool, facB, "Bob", "RM-000001")

	// A patient of B or a doctor of B cannot be used from A.
	if _, err := st.Create(ctx, booking(facA, docA, patB, base, 30), ""); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Errorf("patient of B: %v", err)
	}
	if _, err := st.Create(ctx, booking(facA, docB, patA, base, 30), ""); !errors.Is(err, domain.ErrDoctorNotFound) {
		t.Errorf("doctor of B: %v", err)
	}
	// A nurse is not a doctor.
	if _, err := st.Create(ctx, booking(facA, nurseA, patA, base, 30), ""); !errors.Is(err, domain.ErrDoctorNotFound) {
		t.Errorf("nurse as doctor: %v", err)
	}
	// An archived patient cannot be booked.
	arch := newPatient(t, pool, facA, "Archived", "RM-000009")
	if _, err := pool.Exec(ctx, `UPDATE patients SET archived_at = now() WHERE id = $1`, arch); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Create(ctx, booking(facA, docA, arch, base, 30), ""); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Errorf("archived patient: %v", err)
	}

	a, err := st.Create(ctx, booking(facA, docA, patA, base, 30), "")
	if err != nil {
		t.Fatal(err)
	}
	// One person who is a doctor in both facilities can have a visit at the same time in each: the overlap rule is per
	// facility, and neither clinic learns about the other's calendar.
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, docA, facB); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Create(ctx, booking(facB, docA, patB, base, 30), ""); err != nil {
		t.Errorf("same doctor in another facility: %v", err)
	}

	from, to := base.Add(-24*time.Hour), base.Add(24*time.Hour)
	if _, err := st.Get(ctx, facB, a.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("get from B: %v", err)
	}
	if _, err := st.Update(ctx, facB, a.ID, domain.Change{Note: strp("x")}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("update from B: %v", err)
	}
	if _, err := st.Cancel(ctx, facB, a.ID, "", "", time.Now()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("cancel from B: %v", err)
	}
	if ev, _ := st.Events(ctx, facB, a.ID); len(ev) != 0 {
		t.Errorf("events from B: %v", ev)
	}
	listB, _ := st.List(ctx, facB, domain.ListFilter{From: from, To: to, Limit: 50})
	for _, x := range listB {
		if x.FacilityID != facB {
			t.Errorf("list B leaks %+v", x)
		}
	}
	if busy, _ := st.Busy(ctx, facB, docB, from, to); len(busy) != 0 {
		t.Errorf("busy of B's own doctor: %v", busy)
	}
	if v, _ := st.PatientVisits(ctx, facB, "Asia/Jakarta", []string{patA}, time.Now()); len(v) != 0 {
		t.Errorf("visits of A's patient from B: %v", v)
	}
	if bk, _ := st.Booked(ctx, facB, docA, from, to); len(bk) != 1 { // only B's own visit of that person
		t.Errorf("booked in B: %v", bk)
	}
	// The conflict lookup is facility scoped: a clash in B names a visit of B.
	if _, err := st.Create(ctx, booking(facB, docA, patB, base, 30), ""); err != nil {
		var s *domain.SlotTakenError
		if !errors.As(err, &s) {
			t.Errorf("want slot taken in B: %v", err)
		} else if x, _ := st.Get(ctx, facB, s.ConflictID); x.FacilityID != facB {
			t.Errorf("conflict from another facility: %+v", x)
		}
	} else {
		t.Error("second booking in B at the same time must clash")
	}
}

func strp(s string) *string { return &s }

func TestUpdateMoveAndCancel(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	doc2 := newMember(t, pool, fac, "dr. B", "doctor")
	nurse := newMember(t, pool, fac, "Ners", "nurse")
	pat := newPatient(t, pool, fac, "Kenzo", "RM-000001")
	a, _ := st.Create(ctx, booking(fac, doc, pat, base, 30), "")
	b, _ := st.Create(ctx, booking(fac, doc, pat, base.Add(time.Hour), 30), "")

	t.Run("move time and doctor, room replaced", func(t *testing.T) {
		start := base.Add(3 * time.Hour)
		got, err := st.Update(ctx, fac, a.ID, domain.Change{DoctorID: &doc2, StartsAt: &start, Room: strp("R2"), RequireBooked: true})
		if err != nil || got.Doctor.ID != doc2 || !got.StartsAt.Equal(start) || got.Room != "R2" || got.Doctor.FullName != "dr. B" {
			t.Fatalf("%+v %v", got, err)
		}
	})
	t.Run("overlap names the other visit and leaves the row alone", func(t *testing.T) {
		start := base.Add(70 * time.Minute)
		_, err := st.Update(ctx, fac, a.ID, domain.Change{DoctorID: &doc, StartsAt: &start, RequireBooked: true})
		var s *domain.SlotTakenError
		if !errors.As(err, &s) || s.ConflictID != b.ID || s.ConflictTime != "09:00" {
			t.Fatalf("want slot taken by b at 09:00: %v", err)
		}
		if cur, _ := st.Get(ctx, fac, a.ID); cur.Doctor.ID != doc2 {
			t.Fatalf("failed move changed the row: %+v", cur)
		}
	})
	t.Run("a visit can be shifted over its own old time", func(t *testing.T) {
		start := b.StartsAt.Add(10 * time.Minute)
		if _, err := st.Update(ctx, fac, b.ID, domain.Change{StartsAt: &start, RequireBooked: true}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("not a doctor of the facility", func(t *testing.T) {
		if _, err := st.Update(ctx, fac, b.ID, domain.Change{DoctorID: &nurse}); !errors.Is(err, domain.ErrDoctorNotFound) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("require booked is checked atomically", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `UPDATE appointments SET status = 'waiting' WHERE id = $1`, b.ID); err != nil {
			t.Fatal(err)
		}
		start := base.Add(5 * time.Hour)
		if _, err := st.Update(ctx, fac, b.ID, domain.Change{StartsAt: &start, RequireBooked: true}); !errors.Is(err, domain.ErrNotMovable) {
			t.Fatalf("%v", err)
		}
		got, err := st.Update(ctx, fac, b.ID, domain.Change{Reason: strp("new reason"), Note: strp("n")})
		if err != nil || got.Reason != "new reason" || got.Note != "n" || got.Status != "waiting" {
			t.Fatalf("text edit while waiting: %+v %v", got, err)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		c, err := st.Cancel(ctx, fac, b.ID, nurse, "patient called", time.Now())
		if err != nil || c.Status != "cancelled" {
			t.Fatalf("%+v %v", c, err)
		}
		var reason string
		if err := pool.QueryRow(ctx, `SELECT cancel_reason FROM appointments WHERE id = $1`, b.ID).Scan(&reason); err != nil || reason != "patient called" {
			t.Fatalf("cancel reason %q %v", reason, err)
		}
		ev, _ := st.Events(ctx, fac, b.ID)
		if len(ev) != 2 || ev[1].Status != "cancelled" || ev[1].Actor == nil || ev[1].Actor.ID != nurse {
			t.Fatalf("events: %+v", ev)
		}
		if again, err := st.Cancel(ctx, fac, b.ID, nurse, "", time.Now()); err != nil || again.Status != "cancelled" {
			t.Fatalf("again: %+v %v", again, err)
		}
		if ev, _ = st.Events(ctx, fac, b.ID); len(ev) != 2 {
			t.Fatalf("a repeated cancel must not add events: %+v", ev)
		}
	})
	t.Run("cannot cancel once in the room", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `UPDATE appointments SET status = 'in_room' WHERE id = $1`, a.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Cancel(ctx, fac, a.ID, "", "", time.Now()); !errors.Is(err, domain.ErrNotCancellable) {
			t.Fatalf("%v", err)
		}
	})
}

func TestListCountsBusyBooked(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta") // UTC+7
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	doc2 := newMember(t, pool, fac, "dr. B", "doctor")
	pat := newPatient(t, pool, fac, "Kenzo", "RM-000001")
	day := time.Date(2030, 3, 4, 0, 0, 0, 0, time.FixedZone("WIB", 7*3600))
	local := func(d, h, m int) time.Time {
		return day.AddDate(0, 0, d).Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute).UTC()
	}

	mk := func(doctor string, start time.Time, kind string) domain.Appointment {
		in := booking(fac, doctor, pat, start, 30)
		if kind == domain.KindOpen {
			in.Kind, in.Patient = kind, nil
		}
		a, err := st.Create(ctx, in, "")
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a1 := mk(doc, local(0, 8, 0), "inperson")
	a2 := mk(doc, local(0, 9, 0), "inperson")
	mk(doc2, local(0, 9, 0), "inperson")
	a4 := mk(doc, local(1, 0, 15), "inperson") // 00:15 WIB on the 5th is still the 4th in UTC
	mk(doc, local(1, 8, 0), "open")
	gone := mk(doc, local(1, 9, 0), "inperson")
	if _, err := st.Cancel(ctx, fac, gone.ID, "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE appointments SET status = 'done' WHERE id = $1`, a1.ID); err != nil {
		t.Fatal(err)
	}

	from, to := local(0, 0, 0), local(7, 0, 0)
	all, err := st.List(ctx, fac, domain.ListFilter{From: from, To: to, Limit: 50})
	if err != nil || len(all) != 6 {
		t.Fatalf("list: %d %v", len(all), err)
	}
	if !all[0].StartsAt.Before(all[len(all)-1].StartsAt) {
		t.Fatalf("not ordered by start: %v", all)
	}
	for name, f := range map[string]domain.ListFilter{
		"doctor": {DoctorID: doc2}, "status": {Statuses: []string{"done", "cancelled"}}, "kind": {Kinds: []string{"open"}}, "patient": {PatientID: pat},
	} {
		f.From, f.To, f.Limit = from, to, 50
		rows, err := st.List(ctx, fac, f)
		want := map[string]int{"doctor": 1, "status": 2, "kind": 1, "patient": 5}[name]
		if err != nil || len(rows) != want {
			t.Errorf("filter %s: %d (want %d) %v", name, len(rows), want, err)
		}
	}
	// Keyset paging returns each row exactly once.
	seen := map[string]bool{}
	var cur *domain.Cursor
	for i := 0; i < 10; i++ {
		rows, err := st.List(ctx, fac, domain.ListFilter{From: from, To: to, Limit: 2, Cursor: cur})
		if err != nil {
			t.Fatal(err)
		}
		page := rows
		if len(rows) > 2 {
			page = rows[:2]
		}
		for _, r := range page {
			if seen[r.ID] {
				t.Fatalf("repeated %s", r.ID)
			}
			seen[r.ID] = true
		}
		if len(rows) <= 2 {
			break
		}
		cur = &domain.Cursor{StartsAt: page[1].StartsAt, ID: page[1].ID}
	}
	if len(seen) != 6 {
		t.Fatalf("paged %d rows", len(seen))
	}

	counts, err := st.Counts(ctx, fac, "Asia/Jakarta", from, to, "")
	want := []domain.DayCount{{Date: "2030-03-04", Count: 3}, {Date: "2030-03-05", Count: 1}} // open + cancelled excluded; done counts
	if err != nil || fmt.Sprint(counts) != fmt.Sprint(want) {
		t.Fatalf("counts %v %v", counts, err)
	}
	if c, _ := st.Counts(ctx, fac, "Asia/Jakarta", from, to, doc2); fmt.Sprint(c) != fmt.Sprint([]domain.DayCount{{Date: "2030-03-04", Count: 1}}) {
		t.Fatalf("doctor counts %v", c)
	}

	busy, err := st.Busy(ctx, fac, doc, from, to)
	if err != nil || len(busy) != 3 { // a1 (done still occupies), a2, a4; open and cancelled do not
		t.Fatalf("busy %v %v", busy, err)
	}
	if b, _ := st.Busy(ctx, fac, doc, a2.StartsAt.Add(30*time.Minute), a2.StartsAt.Add(time.Hour)); len(b) != 0 {
		t.Fatalf("half-open: %v", b)
	}
	booked, err := st.Booked(ctx, fac, doc, from, to)
	if err != nil || len(booked) != 2 || booked[0].ID != a2.ID || booked[1].ID != a4.ID || booked[0].PatientName != "Kenzo" || booked[0].Status != "booked" {
		t.Fatalf("booked %+v %v", booked, err)
	}
}

func TestPatientVisitsGroupedQuery(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	p1 := newPatient(t, pool, fac, "Kenzo", "RM-000001")
	p2 := newPatient(t, pool, fac, "Salsa", "RM-000002")
	p3 := newPatient(t, pool, fac, "Nobody", "RM-000003")
	now := time.Now()
	future := now.Add(48 * time.Hour).Truncate(time.Minute)
	later := future.Add(24 * time.Hour)

	next, err := st.Create(ctx, booking(fac, doc, p1, future, 30), "")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.Create(ctx, booking(fac, doc, p1, later, 30), "")
	cancelled, _ := st.Create(ctx, booking(fac, doc, p1, future.Add(-12*time.Hour), 30), "")
	_, _ = st.Cancel(ctx, fac, cancelled.ID, "", "", now)
	// Finished visits in the past: the DB allows past rows (only the service forbids creating them).
	d1, _ := st.Create(ctx, booking(fac, doc, p2, now.Add(-72*time.Hour), 30), "")
	d2, _ := st.Create(ctx, booking(fac, doc, p2, now.Add(-24*time.Hour), 30), "")
	if _, err := pool.Exec(ctx, `UPDATE appointments SET status = 'done', completed_at = starts_at + interval '20 minutes' WHERE id = ANY($1::uuid[])`, []string{d1.ID, d2.ID}); err != nil {
		t.Fatal(err)
	}

	got, err := st.PatientVisits(ctx, fac, "Asia/Jakarta", []string{p1, p2, p3, "not-a-uuid"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if v := got[p1]; v.NextAppointmentAt == nil || !v.NextAppointmentAt.Equal(next.StartsAt) || v.LastVisitDate != "" {
		t.Errorf("p1: %+v", v)
	}
	wantLast := d2.StartsAt.Add(20 * time.Minute).In(time.FixedZone("WIB", 7*3600)).Format("2006-01-02")
	if v := got[p2]; v.NextAppointmentAt != nil || v.LastVisitDate != wantLast {
		t.Errorf("p2: %+v want last %s", v, wantLast)
	}
	if _, ok := got[p3]; ok {
		t.Errorf("p3 should be absent: %+v", got[p3])
	}
}

func TestTimezoneAndDoctor(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jayapura")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	nurse := newMember(t, pool, fac, "N", "nurse")
	if tz, err := st.Timezone(ctx, fac); err != nil || tz != "Asia/Jayapura" {
		t.Fatalf("tz %q %v", tz, err)
	}
	if _, err := st.Timezone(ctx, "00000000-0000-4000-8000-000000000000"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown facility: %v", err)
	}
	if d, err := st.Doctor(ctx, fac, doc); err != nil || d.FullName != "dr. A" {
		t.Fatalf("doctor %+v %v", d, err)
	}
	for _, id := range []string{nurse, "nope"} {
		if _, err := st.Doctor(ctx, fac, id); !errors.Is(err, domain.ErrDoctorNotFound) {
			t.Errorf("%s: %v", id, err)
		}
	}
}

func TestWhoConstraint(t *testing.T) {
	_, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	// A visit needs a patient or a snapshot; an open block must have neither.
	if _, err := pool.Exec(ctx, `INSERT INTO appointments (facility_id, doctor_user_id, starts_at, minutes) VALUES ($1, $2, $3, 30)`, fac, doc, base); err == nil {
		t.Error("a visit without any patient must be rejected")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO appointments (facility_id, doctor_user_id, starts_at, minutes, kind, requested_patient)
		VALUES ($1, $2, $3, 30, 'open', '{"full_name":"x"}')`, fac, doc, base); err == nil {
		t.Error("an open block with a patient snapshot must be rejected")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO appointments (facility_id, doctor_user_id, starts_at, minutes, status, requested_patient)
		VALUES ($1, $2, $3, 30, 'in-room', '{"full_name":"x"}')`, fac, doc, base); err == nil {
		t.Error("the hyphenated status must be rejected: the vocabulary is snake_case")
	}
}

// Malformed ids can never match a row; they must not surface as database errors (500s).
func TestMalformedIDsAreNotFoundNotErrors(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	pat := newPatient(t, pool, fac, "Kenzo", "RM-000001")
	a, err := st.Create(ctx, booking(fac, doc, pat, base, 30), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Create(ctx, booking(fac, doc, "nope", base.Add(time.Hour), 30), ""); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Errorf("create bad patient: %v", err)
	}
	if _, err := st.Create(ctx, booking(fac, "nope", pat, base.Add(time.Hour), 30), ""); !errors.Is(err, domain.ErrDoctorNotFound) {
		t.Errorf("create bad doctor: %v", err)
	}
	bad := "nope"
	if _, err := st.Update(ctx, fac, a.ID, domain.Change{DoctorID: &bad}); !errors.Is(err, domain.ErrDoctorNotFound) {
		t.Errorf("update bad doctor: %v", err)
	}
	if _, err := st.Cancel(ctx, fac, "nope", "", "", time.Now()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("cancel bad id: %v", err)
	}
	from, to := base.Add(-time.Hour), base.Add(time.Hour)
	if rows, err := st.List(ctx, fac, domain.ListFilter{From: from, To: to, DoctorID: "nope", Limit: 10}); err != nil || len(rows) != 0 {
		t.Errorf("list bad doctor: %v %v", rows, err)
	}
	if rows, err := st.List(ctx, fac, domain.ListFilter{From: from, To: to, PatientID: "nope", Limit: 10}); err != nil || len(rows) != 0 {
		t.Errorf("list bad patient: %v %v", rows, err)
	}
	if c, err := st.Counts(ctx, fac, "Asia/Jakarta", from, to, "nope"); err != nil || len(c) != 0 {
		t.Errorf("counts bad doctor: %v %v", c, err)
	}
	if b, err := st.Busy(ctx, fac, "nope", from, to); err != nil || len(b) != 0 {
		t.Errorf("busy bad doctor: %v %v", b, err)
	}
}
