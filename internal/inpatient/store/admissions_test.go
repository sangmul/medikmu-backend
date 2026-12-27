package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/store"
)

type fixture struct {
	st    *store.Postgres
	pool  *pgxpool.Pool
	fac   string
	other string
	doc   string
	beds  []domain.Bed
}

func newFixture(t *testing.T, beds int) fixture {
	t.Helper()
	st, pool, a, b := newStore(t)
	ctx := context.Background()
	var doc string
	if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ('dr@example.test', 'x', 'dr. Rina') RETURNING id`).Scan(&doc); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Save(ctx, a, "", domain.SettingsInput{Enabled: true, OnDutyConfirmed: true, BedCount: beds}); err != nil {
		t.Fatal(err)
	}
	bl, _ := st.Beds(ctx, a, domain.BedFilter{})
	return fixture{st: st, pool: pool, fac: a, other: b, doc: doc, beds: bl}
}

func (f fixture) patient(t *testing.T, name string) string {
	t.Helper()
	var id string
	err := f.pool.QueryRow(context.Background(), `INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at) VALUES ($1, $2, $3, 'F', '2020-01-01', '0800', 'private', now()) RETURNING id`,
		f.fac, "RM-"+name, name).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f fixture) rec(bed string, patient string, max int) domain.AdmitRecord {
	name := "Walk-in"
	if patient != "" {
		name = "Registered"
	}
	return domain.AdmitRecord{Snapshot: domain.Snapshot{PatientID: patient, Name: name, Age: "4 years", Sex: "F"}, Source: domain.SourceDirect, Diagnosis: "Dengue fever",
		DoctorID: f.doc, DoctorName: "dr. Rina", BedID: bed, ByName: "Ns. Wulan", Year: 2026, MaxActive: max, Now: time.Now()}
}

func (f fixture) admit(t *testing.T, bed int) domain.Admission {
	t.Helper()
	a, err := f.st.Admit(context.Background(), f.fac, f.rec(f.beds[bed].ID, "", 30))
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	return a
}

func TestAdmitRulesAndNumbering(t *testing.T) {
	f := newFixture(t, 4)
	ctx := context.Background()
	a1 := f.admit(t, 0)
	a2 := f.admit(t, 1)
	if a1.Number != "RI-26-001" || a2.Number != "RI-26-002" || a1.BedName != "A-01" || a1.Status != domain.Admitted {
		t.Fatalf("admissions = %+v %+v", a1, a2)
	}
	beds, _ := f.st.Beds(ctx, f.fac, domain.BedFilter{Status: domain.StatusOccupied})
	if len(beds) != 2 {
		t.Fatalf("occupied beds = %d", len(beds))
	}
	var occ *domain.BedOccupiedError
	if _, err := f.st.Admit(ctx, f.fac, f.rec(f.beds[0].ID, "", 30)); !errors.As(err, &occ) || occ.Admission != "RI-26-001" {
		t.Fatalf("occupied bed: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE beds SET status = 'cleaning' WHERE id = $1`, f.beds[2].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Admit(ctx, f.fac, f.rec(f.beds[2].ID, "", 30)); !errors.Is(err, domain.ErrBedCleaning) {
		t.Fatalf("cleaning bed: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE beds SET status = 'out_of_service' WHERE id = $1`, f.beds[2].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Admit(ctx, f.fac, f.rec(f.beds[2].ID, "", 30)); !errors.Is(err, domain.ErrBedOutOfService) {
		t.Fatalf("out of service bed: %v", err)
	}
	if _, err := f.st.Admit(ctx, f.fac, f.rec("0192b100-0000-7000-8000-000000000099", "", 30)); !errors.Is(err, domain.ErrBedNotFound) {
		t.Fatalf("unknown bed: %v", err)
	}
	if _, err := f.st.Admit(ctx, f.other, f.rec(f.beds[3].ID, "", 30)); !errors.Is(err, domain.ErrBedNotFound) {
		t.Fatalf("a foreign facility's bed: %v", err)
	}
	// Capacity comes before the duplicate-patient rule, and the bed rules come before both.
	if _, err := f.st.Admit(ctx, f.fac, f.rec(f.beds[3].ID, "", 2)); !errors.Is(err, domain.ErrAllBedsInUse) {
		t.Fatalf("capacity: %v", err)
	}
	p := f.patient(t, "Aisyah")
	if _, err := f.st.Admit(ctx, f.fac, f.rec(f.beds[3].ID, p, 30)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE beds SET status = 'available' WHERE id = $1`, f.beds[2].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Admit(ctx, f.fac, f.rec(f.beds[2].ID, p, 30)); !errors.Is(err, domain.ErrAlreadyAdmitted) {
		t.Fatalf("same patient twice: %v", err)
	}
}

func TestConcurrentAdmitSameBed(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = f.st.Admit(ctx, f.fac, f.rec(f.beds[0].ID, "", 30))
		}()
	}
	wg.Wait()
	wins := 0
	for _, err := range errs {
		var occ *domain.BedOccupiedError
		switch {
		case err == nil:
			wins++
		case !errors.As(err, &occ):
			t.Fatalf("a loser must see bed_occupied, got %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d admissions won the bed, want 1", wins)
	}
}

func TestDatabaseHoldsOneActiveStayPerBed(t *testing.T) {
	f := newFixture(t, 1)
	f.admit(t, 0)
	_, err := f.pool.Exec(context.Background(), `INSERT INTO admissions (facility_id, number, name, age_label, sex, source, diagnosis, doctor_name, bed_id, bed_name, bed_ward, admitted_by_name)
		VALUES ($1, 'X-1', 'n', '1', 'F', 'direct', 'dx', 'dr', $2, 'A-01', 'A', 'ns')`, f.fac, f.beds[0].ID)
	if err == nil {
		t.Fatal("the partial unique index must refuse a second active stay in one bed")
	}
}

func TestTransfer(t *testing.T) {
	f := newFixture(t, 3)
	ctx := context.Background()
	a := f.admit(t, 0)
	other := f.admit(t, 1)
	if _, err := f.st.Transfer(ctx, f.fac, a.ID, f.beds[0].ID, "", "", "Ns. Wulan", time.Now()); !errors.Is(err, domain.ErrSameBed) {
		t.Fatalf("same bed: %v", err)
	}
	var occ *domain.BedOccupiedError
	if _, err := f.st.Transfer(ctx, f.fac, a.ID, f.beds[1].ID, "", "", "Ns. Wulan", time.Now()); !errors.As(err, &occ) || occ.Admission != other.Number {
		t.Fatalf("occupied target: %v", err)
	}
	if _, err := f.st.Transfer(ctx, f.other, a.ID, f.beds[2].ID, "", "", "x", time.Now()); !errors.Is(err, domain.ErrAdmissionNotFound) {
		t.Fatalf("foreign facility: %v", err)
	}
	got, err := f.st.Transfer(ctx, f.fac, a.ID, f.beds[2].ID, "Isolation needed", "", "Ns. Wulan", time.Now())
	if err != nil || got.BedName != "A-03" || len(got.Moves) != 1 || got.Moves[0].From != "A-01" || got.Moves[0].To != "A-03" || got.Moves[0].Reason != "Isolation needed" {
		t.Fatalf("transfer = %+v err=%v", got, err)
	}
	beds, _ := f.st.Beds(ctx, f.fac, domain.BedFilter{})
	if beds[0].Status != domain.StatusCleaning || beds[2].Status != domain.StatusOccupied {
		t.Fatalf("bed states = %s %s", beds[0].Status, beds[2].Status)
	}
	chart, _ := f.st.Chart(ctx, f.fac, a.ID)
	if last := chart.Events[len(chart.Events)-1].Text; last != "Moved from A-01 to A-03." {
		t.Fatalf("event = %q", last)
	}
}

func TestChartWritesNeedAnAdmittedStay(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	a := f.admit(t, 0)
	temp, sp := 38.4, 96
	if _, err := f.st.AddVitals(ctx, f.fac, a.ID, "", "Ns. Wulan", domain.VitalInput{Temp: &temp, SpO2: &sp}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE admissions SET status = 'discharged', discharged_at = now() WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	checks := map[string]error{
		"vitals": func() error {
			_, err := f.st.AddVitals(ctx, f.fac, a.ID, "", "n", domain.VitalInput{Temp: &temp}, now)
			return err
		}(),
		"note": func() error { _, err := f.st.AddNote(ctx, f.fac, a.ID, "n", "text", now); return err }(),
		"order": func() error {
			_, err := f.st.AddOrder(ctx, f.fac, a.ID, "", "n", "diet", "Soft diet", "", now)
			return err
		}(),
		"round": func() error {
			_, err := f.st.SaveRound(ctx, f.fac, a.ID, "", "n", "2026-10-02", 2, domain.RoundInput{}, now)
			return err
		}(),
		"eating":   f.st.SetEatingWalking(ctx, f.fac, a.ID, "n", true, now),
		"transfer": func() error { _, err := f.st.Transfer(ctx, f.fac, a.ID, f.beds[1].ID, "", "", "n", now); return err }(),
	}
	for name, err := range checks {
		if !errors.Is(err, domain.ErrNotAdmitted) {
			t.Errorf("%s after discharge: %v, want not_admitted", name, err)
		}
	}
	// The SEP number and the BPJS package may still be set after discharge, the diagnosis may not.
	sep, pkg := "0301R0010626V000123", int64(4200000)
	if got, err := f.st.Update(ctx, f.fac, a.ID, domain.Patch{SEP: &sep, SEPSet: true, BPJSPackage: &pkg, PackageSet: true}); err != nil || got.SEP != sep || *got.BPJSPackage != pkg {
		t.Fatalf("update sep = %+v err=%v", got, err)
	}
	dx := "Other"
	if _, err := f.st.Update(ctx, f.fac, a.ID, domain.Patch{Diagnosis: &dx}); !errors.Is(err, domain.ErrNotAdmitted) {
		t.Fatalf("diagnosis after discharge: %v", err)
	}
}

func TestOrdersLifecycle(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	a := f.admit(t, 0)
	now := time.Now()
	o, err := f.st.AddOrder(ctx, f.fac, a.ID, f.doc, "dr. Rina", "investigation", "Complete blood count", "Repeat tomorrow morning.", now)
	if err != nil || o.Kind != "investigation" || o.DoneAt != nil {
		t.Fatalf("order = %+v err=%v", o, err)
	}
	done, err := f.st.CompleteOrder(ctx, f.fac, a.ID, o.ID, "Ns. Wulan", "Platelets 82,000", now)
	if err != nil || done.DoneAt == nil || done.Result != "Platelets 82,000" {
		t.Fatalf("complete = %+v err=%v", done, err)
	}
	if _, err := f.st.StopOrder(ctx, f.fac, a.ID, o.ID, "dr. Rina", now); !errors.Is(err, domain.ErrOrderClosed) {
		t.Fatalf("stop a done order: %v", err)
	}
	if _, err := f.st.CompleteOrder(ctx, f.fac, a.ID, "0192b400-0000-7000-8000-000000000099", "n", "", now); !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("unknown order: %v", err)
	}
	o2, _ := f.st.AddOrder(ctx, f.fac, a.ID, f.doc, "dr. Rina", "diet", "Soft diet", "", now)
	if s, err := f.st.StopOrder(ctx, f.fac, a.ID, o2.ID, "dr. Rina", now); err != nil || s.StoppedAt == nil {
		t.Fatalf("stop = %+v err=%v", s, err)
	}
}

func TestRoundStateMachine(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	a := f.admit(t, 0)
	now := time.Now()
	in := domain.RoundInput{S: "Fever less.", O: "T 37.6", A: "Dengue, improving.", P: "Continue fluids.", Orders: []string{"repeat_cbc_tomorrow", "discharge_today"}}
	draft, err := f.st.SaveRound(ctx, f.fac, a.ID, f.doc, "dr. Rina", "2026-10-02", 2, in, now)
	if err != nil || draft.Status != "draft" || draft.Day != 2 {
		t.Fatalf("draft = %+v err=%v", draft, err)
	}
	in.S = "Fever gone."
	again, err := f.st.SaveRound(ctx, f.fac, a.ID, f.doc, "dr. Rina", "2026-10-02", 2, in, now)
	if err != nil || again.ID != draft.ID || again.S != "Fever gone." {
		t.Fatalf("the same date updates the draft: %+v err=%v", again, err)
	}
	if _, err := f.st.AddAddendum(ctx, f.fac, a.ID, draft.ID, "dr. Rina", "Note", now); !errors.Is(err, domain.ErrRoundNotSigned) {
		t.Fatalf("addendum on a draft: %v", err)
	}
	signed, err := f.st.SignRound(ctx, f.fac, a.ID, f.doc, "dr. Rina", "2026-10-02", 2, in, now)
	if err != nil || signed.Status != "signed" || signed.SignedAt == nil || signed.ID != draft.ID {
		t.Fatalf("signed = %+v err=%v", signed, err)
	}
	if _, err := f.st.SaveRound(ctx, f.fac, a.ID, f.doc, "dr. Rina", "2026-10-02", 2, in, now); !errors.Is(err, domain.ErrRoundSigned) {
		t.Fatalf("edit after sign: %v", err)
	}
	if _, err := f.st.SignRound(ctx, f.fac, a.ID, f.doc, "dr. Rina", "2026-10-02", 2, in, now); !errors.Is(err, domain.ErrRoundSigned) {
		t.Fatalf("sign twice: %v", err)
	}
	if _, err := f.st.AddAddendum(ctx, f.fac, a.ID, draft.ID, "dr. Rina", "CBC seen: platelets 82,000.", now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AddAddendum(ctx, f.fac, a.ID, "0192b500-0000-7000-8000-000000000099", "dr. Rina", "text", now); !errors.Is(err, domain.ErrRoundNotFound) {
		t.Fatalf("unknown round: %v", err)
	}
	// Another day is a new round.
	if _, err := f.st.SaveRound(ctx, f.fac, a.ID, f.doc, "dr. Rina", "2026-10-03", 3, in, now); err != nil {
		t.Fatalf("next day: %v", err)
	}
	chart, err := f.st.Chart(ctx, f.fac, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(chart.Rounds) != 2 || len(chart.Rounds[0].Addenda) != 1 || chart.Rounds[0].Addenda[0].Text != "CBC seen: platelets 82,000." {
		t.Fatalf("rounds = %+v", chart.Rounds)
	}
	// Side effects of the signature: an investigation order, the discharge flag and the timeline.
	if len(chart.Orders) != 1 || chart.Orders[0].Label != "Complete blood count" {
		t.Fatalf("orders = %+v", chart.Orders)
	}
	got, _ := f.st.Get(ctx, f.fac, a.ID)
	if !got.DischargeToday {
		t.Fatal("discharge_today must be set by the signed round")
	}
	var signedEvent, orderEvent bool
	for _, e := range chart.Events {
		signedEvent = signedEvent || e.Text == "Round signed, day 2: Dengue, improving."
		orderEvent = orderEvent || e.Text == "Round order: Discharge today."
	}
	if !signedEvent || !orderEvent {
		t.Fatalf("events = %+v", chart.Events)
	}
}

func TestTimelineIsAppendOnly(t *testing.T) {
	f := newFixture(t, 1)
	f.admit(t, 0)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE admission_events SET text = 'edited'`); err == nil {
		t.Fatal("update of the timeline must fail")
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM admission_events`); err == nil {
		t.Fatal("delete from the timeline must fail")
	}
}

func TestListFiltersPagingAndIsolation(t *testing.T) {
	f := newFixture(t, 12)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		f.admit(t, i)
	}
	f.admit(t, 10) // ward B
	page1, next, err := f.st.List(ctx, f.fac, domain.ListFilter{Status: domain.Admitted, Limit: 4})
	if err != nil || len(page1) != 4 || next == "" {
		t.Fatalf("page 1 = %d next=%q err=%v", len(page1), next, err)
	}
	page2, next2, err := f.st.List(ctx, f.fac, domain.ListFilter{Status: domain.Admitted, Limit: 4, Cursor: next})
	if err != nil || len(page2) != 2 || next2 != "" {
		t.Fatalf("page 2 = %d next=%q err=%v", len(page2), next2, err)
	}
	seen := map[string]bool{}
	for _, a := range append(page1, page2...) {
		if seen[a.ID] {
			t.Fatalf("admission %s on two pages", a.ID)
		}
		seen[a.ID] = true
	}
	if b, _, _ := f.st.List(ctx, f.fac, domain.ListFilter{Status: domain.Admitted, Ward: "B", Limit: 10}); len(b) != 1 {
		t.Fatalf("ward B = %d", len(b))
	}
	if q, _, _ := f.st.List(ctx, f.fac, domain.ListFilter{Status: domain.Admitted, Q: "RI-26-003", Limit: 10}); len(q) != 1 {
		t.Fatalf("q by number = %d", len(q))
	}
	if q, _, _ := f.st.List(ctx, f.fac, domain.ListFilter{Status: domain.Admitted, Q: "100%", Limit: 10}); len(q) != 0 {
		t.Fatalf("a percent sign must not match everything, got %d", len(q))
	}
	if o, _, _ := f.st.List(ctx, f.other, domain.ListFilter{Status: domain.Admitted, Limit: 10}); len(o) != 0 {
		t.Fatalf("facility B sees %d admissions of A", len(o))
	}
	if _, _, err := f.st.List(ctx, f.fac, domain.ListFilter{Status: domain.Admitted, Limit: 1, Cursor: "garbage"}); !errors.Is(err, domain.ErrInvalidCursor) {
		t.Fatalf("bad cursor: %v", err)
	}
	if d, _, _ := f.st.List(ctx, f.fac, domain.ListFilter{Status: domain.Discharged, Limit: 10}); len(d) != 0 {
		t.Fatalf("discharged = %d", len(d))
	}
	adm := page1[0]
	if _, err := f.st.Get(ctx, f.other, adm.ID); !errors.Is(err, domain.ErrAdmissionNotFound) {
		t.Fatalf("get across facilities: %v", err)
	}
	if _, err := f.st.Chart(ctx, f.other, adm.ID); err != nil {
		t.Fatalf("chart of a foreign admission must be empty, not an error: %v", err)
	}
	stays, _ := f.st.Stays(ctx, f.fac)
	if len(stays) != 6 {
		t.Fatalf("stays = %d", len(stays))
	}
	if n, _ := f.st.AdmittedSince(ctx, f.fac, time.Now().Add(-time.Hour)); n != 6 {
		t.Fatalf("admitted since = %d", n)
	}
}

func TestVitalsPaging(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	a := f.admit(t, 0)
	base := time.Now().Add(-10 * time.Hour)
	for i := 0; i < 5; i++ {
		hr := 80 + i
		if _, err := f.st.AddVitals(ctx, f.fac, a.ID, "", "Ns. Wulan", domain.VitalInput{HR: &hr}, base.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	p1, next, err := f.st.Vitals(ctx, f.fac, a.ID, 3, "")
	if err != nil || len(p1) != 3 || next == "" || *p1[0].HR != 80 {
		t.Fatalf("page 1 = %d next=%q err=%v", len(p1), next, err)
	}
	p2, next, err := f.st.Vitals(ctx, f.fac, a.ID, 3, next)
	if err != nil || len(p2) != 2 || next != "" || *p2[0].HR != 83 {
		t.Fatalf("page 2 = %d next=%q err=%v", len(p2), next, err)
	}
}

func TestFlowCountsByLocalDay(t *testing.T) {
	f := newFixture(t, 4)
	ctx := context.Background()
	a1, a2, a3 := f.admit(t, 0), f.admit(t, 1), f.admit(t, 2)
	set := func(id, col, at string) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, `UPDATE admissions SET `+col+` = $2::timestamptz WHERE id = $1`, id, at); err != nil {
			t.Fatal(err)
		}
	}
	set(a1.ID, "admitted_at", "2026-12-01T16:30:00Z") // 23:30 WIB on Dec 1
	set(a2.ID, "admitted_at", "2026-12-01T17:30:00Z") // 00:30 WIB on Dec 2
	set(a3.ID, "admitted_at", "2026-11-20T03:00:00Z") // outside the window
	if _, err := f.pool.Exec(ctx, `UPDATE admissions SET status = 'discharged', discharged_at = $2::timestamptz WHERE id = $1`, a1.ID, "2026-12-02T03:00:00Z"); err != nil {
		t.Fatal(err)
	}
	from, to := time.Date(2026, 11, 26, 0, 0, 0, 0, time.FixedZone("WIB", 7*3600)), time.Date(2026, 12, 3, 0, 0, 0, 0, time.FixedZone("WIB", 7*3600))
	got, err := f.st.Flow(ctx, f.fac, from, to, "Asia/Jakarta")
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.FlowDay{{Date: "2026-12-01", Admitted: 1}, {Date: "2026-12-02", Admitted: 1, Discharged: 1}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("flow = %+v, want %+v", got, want)
	}
	if o, err := f.st.Flow(ctx, f.other, from, to, "Asia/Jakarta"); err != nil || len(o) != 0 {
		t.Fatalf("another facility sees %+v, %v", o, err)
	}
}
