package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
)

func tr(from []string, to string) domain.Transition {
	return domain.Transition{From: from, To: to, At: base}
}

func TestTransitionColumnsEventsAndCallSeq(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. Anindya", "doctor")
	nurse := newMember(t, pool, fac, "Dewi", "nurse")
	pat := newPatient(t, pool, fac, "Kenzo Pratama", "RM-000014")
	if _, err := pool.Exec(ctx, `UPDATE patients SET allergies = ARRAY['Penicillin'] WHERE id = $1`, pat); err != nil {
		t.Fatal(err)
	}
	a, err := st.Create(ctx, booking(fac, doc, pat, base, 30), "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.Create(ctx, booking(fac, doc, pat, base.Add(time.Hour), 30), "")
	if err != nil {
		t.Fatal(err)
	}

	in := base.Add(-10 * time.Minute)
	got, err := st.Transition(ctx, fac, a.ID, domain.Transition{From: []string{"booked"}, To: "waiting", ActorID: nurse, At: in})
	if err != nil || got.Status != "waiting" || got.CheckedInAt == nil || !got.CheckedInAt.Equal(in) || got.Patient == nil ||
		len(got.Patient.Allergies) != 1 || got.Patient.Allergies[0] != "Penicillin" {
		t.Fatalf("check-in: %+v %v", got, err)
	}
	// First call: in_room, call_count 1, call_seq 1, in_room_at set. Call again: count 2, seq 3 after B's call.
	call := func(id string, at time.Time) domain.Appointment {
		t.Helper()
		x, err := st.Transition(ctx, fac, id, domain.Transition{From: domain.CallFrom, To: "in_room", ActorID: doc, At: at, Call: true})
		if err != nil {
			t.Fatalf("call %s: %v", id, err)
		}
		return x
	}
	c1 := call(a.ID, base)
	if c1.Status != "in_room" || c1.CallCount != 1 || c1.CallSeq != 1 || c1.InRoomAt == nil || !c1.InRoomAt.Equal(base) || !c1.CalledAt.Equal(base) {
		t.Fatalf("first call: %+v", c1)
	}
	if _, err := st.Transition(ctx, fac, b.ID, domain.Transition{From: []string{"booked"}, To: "waiting", At: in}); err != nil {
		t.Fatal(err)
	}
	if c := call(b.ID, base.Add(time.Minute)); c.CallSeq != 2 {
		t.Fatalf("second visit call_seq %d", c.CallSeq)
	}
	c3 := call(a.ID, base.Add(2*time.Minute))
	if c3.CallCount != 2 || c3.CallSeq != 3 || !c3.InRoomAt.Equal(base) || !c3.CalledAt.Equal(base.Add(2*time.Minute)) {
		t.Fatalf("call again: %+v", c3)
	}
	// Lab round trip and completion.
	for _, step := range []struct {
		from []string
		to   string
	}{
		{[]string{"in_room"}, "at_lab"}, {domain.BackFromLabFrom, "back_from_lab"}, {domain.CompleteFrom, "done"},
	} {
		if got, err = st.Transition(ctx, fac, a.ID, tr(step.from, step.to)); err != nil || got.Status != step.to {
			t.Fatalf("%s: %+v %v", step.to, got, err)
		}
	}
	if got.CompletedAt == nil || !got.CompletedAt.Equal(base) {
		t.Fatalf("completed_at: %+v", got)
	}
	ev, err := st.Events(ctx, fac, a.ID) // booked, waiting, in_room, in_room (again), at_lab, back_from_lab, done
	counts := map[string]int{}
	for _, e := range ev { // the test uses one instant for several steps, so the order within it is not asserted
		counts[e.Status]++
	}
	if err != nil || len(ev) != 7 || counts["in_room"] != 2 || counts["done"] != 1 || counts["at_lab"] != 1 || counts["back_from_lab"] != 1 {
		t.Fatalf("events: %+v %v", ev, err)
	}
	// A terminal visit no longer moves; the error names the current status.
	_, err = st.Transition(ctx, fac, a.ID, tr(domain.CallFrom, "in_room"))
	var inv *domain.InvalidTransitionError
	if !errors.As(err, &inv) || inv.From != "done" || inv.To != "in_room" {
		t.Fatalf("done -> in_room: %v", err)
	}
	// Undo a check-in clears checked_in_at; cancelling stores the reason.
	undo, err := st.Transition(ctx, fac, b.ID, tr([]string{"in_room"}, "waiting"))
	if err != nil || undo.Status != "waiting" {
		t.Fatalf("in_room -> waiting: %+v %v", undo, err)
	}
	back, err := st.Transition(ctx, fac, b.ID, tr([]string{"waiting"}, "booked"))
	if err != nil || back.CheckedInAt != nil {
		t.Fatalf("undo check-in: %+v %v", back, err)
	}
	if _, err := st.Transition(ctx, fac, b.ID, domain.Transition{From: []string{"booked"}, To: "cancelled", At: base, Reason: "changed mind"}); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := pool.QueryRow(ctx, `SELECT cancel_reason FROM appointments WHERE id = $1`, b.ID).Scan(&reason); err != nil || reason != "changed mind" {
		t.Fatalf("cancel reason %q %v", reason, err)
	}
}

func TestTransitionLinksPatientAtCheckIn(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac, other := newFacility(t, pool, "Asia/Jakarta"), newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	pat := newPatient(t, pool, fac, "Salsabila Nur", "RM-000009")
	foreign := newPatient(t, pool, other, "Bob", "RM-000001")
	req := booking(fac, doc, "", base, 30)
	req.Source = domain.SourceBooking
	req.RequestedPatient = &domain.RequestedPatient{FullName: "Salsabila Nur", BirthDate: "2024-07-14", Sex: "F"}
	a, err := st.Create(ctx, req, "")
	if err != nil {
		t.Fatal(err)
	}
	checkIn := domain.Transition{From: []string{"booked"}, To: "waiting", At: base}
	if _, err := st.Transition(ctx, fac, a.ID, checkIn); !errors.Is(err, domain.ErrPatientRequired) {
		t.Fatalf("no patient: %v", err)
	}
	checkIn.PatientID = foreign
	if _, err := st.Transition(ctx, fac, a.ID, checkIn); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Fatalf("foreign patient: %v", err)
	}
	checkIn.PatientID = "not-a-uuid"
	if _, err := st.Transition(ctx, fac, a.ID, checkIn); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Fatalf("malformed patient: %v", err)
	}
	if cur, _ := st.Get(ctx, fac, a.ID); cur.Status != "booked" || cur.Patient != nil {
		t.Fatalf("failed attempts must change nothing: %+v", cur)
	}
	checkIn.PatientID = pat
	got, err := st.Transition(ctx, fac, a.ID, checkIn)
	if err != nil || got.Status != "waiting" || got.Patient == nil || got.Patient.ID != pat || got.Patient.MRN != "RM-000009" || got.RequestedPatient == nil {
		t.Fatalf("link: %+v %v", got, err)
	}
}

func TestTransitionFacilityIsolation(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	facA, facB := newFacility(t, pool, "Asia/Jakarta"), newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, facA, "dr. A", "doctor")
	pat := newPatient(t, pool, facA, "Kenzo", "RM-000001")
	a, err := st.Create(ctx, booking(facA, doc, pat, base, 30), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Transition(ctx, facB, a.ID, tr([]string{"booked"}, "waiting")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other facility: %v", err)
	}
	if _, err := st.Transition(ctx, facA, "nope", tr([]string{"booked"}, "waiting")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("malformed id: %v", err)
	}
	if cur, _ := st.Get(ctx, facA, a.ID); cur.Status != "booked" {
		t.Fatalf("status changed through the wrong facility: %s", cur.Status)
	}
	// Call settings and the call sequence are per facility.
	if err := st.SaveCallSettings(ctx, facA, "", domain.CallSettings{SpeechTemplate: "A {nama}", ScreenTemplate: "S", Room: "R", Repeat: 3}); err != nil {
		t.Fatal(err)
	}
	if c, err := st.CallSettings(ctx, facB); err != nil || c != domain.DefaultCallSettings() {
		t.Fatalf("B must see defaults: %+v %v", c, err)
	}
	if c, err := st.CallSettings(ctx, facA); err != nil || c.Repeat != 3 || c.SpeechTemplate != "A {nama}" {
		t.Fatalf("A settings: %+v %v", c, err)
	}
}

func TestCallSettingsKeepSequenceOnSave(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	pat := newPatient(t, pool, fac, "Kenzo", "RM-000001")
	a, _ := st.Create(ctx, booking(fac, doc, pat, base, 30), "")
	if _, err := st.Transition(ctx, fac, a.ID, tr([]string{"booked"}, "waiting")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Transition(ctx, fac, a.ID, domain.Transition{From: domain.CallFrom, To: "in_room", At: base, Call: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCallSettings(ctx, fac, doc, domain.CallSettings{SpeechTemplate: "x {nama}", ScreenTemplate: "y", Room: "ruang 2", Repeat: 1}); err != nil {
		t.Fatal(err)
	}
	var seq int64
	if err := pool.QueryRow(ctx, `SELECT call_seq FROM facility_call_settings WHERE facility_id = $1`, fac).Scan(&seq); err != nil || seq != 1 {
		t.Fatalf("saving settings must not reset the call sequence: %d %v", seq, err)
	}
	c, err := st.CallSettings(ctx, fac)
	if err != nil || c.Room != "ruang 2" || c.Repeat != 1 {
		t.Fatalf("settings: %+v %v", c, err)
	}
}

// Two simultaneous check-ins of one visit: exactly one wins, the other sees an invalid transition and the state is
// consistent. Run on a 2-connection pool: every Transition holds one connection for its transaction and must not ask
// the pool for another while it does (CI pools are small).
func TestParallelCheckInExactlyOneWinsSmallPool(t *testing.T) {
	st, pool := newStoreSized(t, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	pat := newPatient(t, pool, fac, "Kenzo", "RM-000001")
	a, err := st.Create(ctx, booking(fac, doc, pat, base, 30), "")
	if err != nil {
		t.Fatal(err)
	}
	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = st.Transition(ctx, fac, a.ID, domain.Transition{From: []string{"booked"}, To: "waiting", At: base})
		}()
	}
	close(start)
	wg.Wait()
	won := 0
	for _, err := range errs {
		var inv *domain.InvalidTransitionError
		switch {
		case err == nil:
			won++
		case errors.As(err, &inv) && inv.From == "waiting":
		default:
			t.Errorf("unexpected: %v", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d check-ins won, want 1", won)
	}
	ev, _ := st.Events(ctx, fac, a.ID)
	if len(ev) != 2 { // booked + exactly one waiting
		t.Fatalf("events: %+v", ev)
	}
}

// Simultaneous calls: the first moves the visit into the room, the rest are "call again". All succeed, call_count equals
// the number of calls and every call got a distinct call_seq (also with two visits called at once).
func TestParallelCallsConsistentSmallPool(t *testing.T) {
	st, pool := newStoreSized(t, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	pat := newPatient(t, pool, fac, "Kenzo", "RM-000001")
	a, _ := st.Create(ctx, booking(fac, doc, pat, base, 30), "")
	b, _ := st.Create(ctx, booking(fac, doc, pat, base.Add(time.Hour), 30), "")
	for _, id := range []string{a.ID, b.ID} {
		if _, err := st.Transition(ctx, fac, id, tr([]string{"booked"}, "waiting")); err != nil {
			t.Fatal(err)
		}
	}
	const perVisit = 5
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, id := range []string{a.ID, b.ID} {
		for range perVisit {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, err := st.Transition(ctx, fac, id, domain.Transition{From: domain.CallFrom, To: "in_room", At: base, Call: true}); err != nil {
					t.Errorf("call: %v", err)
				}
			}()
		}
	}
	close(start)
	wg.Wait()
	finals := map[int64]bool{}
	for _, id := range []string{a.ID, b.ID} {
		got, err := st.Get(ctx, fac, id)
		if err != nil || got.Status != "in_room" || got.CallCount != perVisit {
			t.Fatalf("visit %s: %+v %v", id, got, err)
		}
		finals[got.CallSeq] = true
	}
	var last int64
	if err := pool.QueryRow(ctx, `SELECT call_seq FROM facility_call_settings WHERE facility_id = $1`, fac).Scan(&last); err != nil || last != 2*perVisit {
		t.Fatalf("facility call_seq %d (%v), want %d", last, err, 2*perVisit)
	}
	if len(finals) != 2 || !finals[last] {
		t.Fatalf("the visits' latest call_seq must be distinct and include the facility's latest (%d): %v", last, finals)
	}
}
