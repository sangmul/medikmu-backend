package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/appointments/store"
)

func newParent(t *testing.T, pool *pgxpool.Pool) (userID, memberID string) {
	t.Helper()
	ctx := context.Background()
	email := "parent-" + time.Now().Format("150405.000000000") + "@example.com"
	if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Ibu Bayu') RETURNING id::text`, email).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO family_members (user_id, full_name, relation, sex, birth_date)
		VALUES ($1, 'Bayu Kurniawan', 'child', 'M', '2022-04-18') RETURNING id::text`, userID).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	return userID, memberID
}

func newRequest(facility, doctor, parent, member string, preferred time.Time) domain.Request {
	r := domain.Request{
		FacilityID: facility, RequestedByUserID: parent, FamilyMemberID: member,
		Patient:           domain.RequestedPatient{FullName: "Bayu Kurniawan", BirthDate: "2022-04-18", Sex: "M", FamilyMemberID: member},
		PreferredStartsAt: preferred, VisitType: domain.VisitInPerson, Reason: "Fever", WhyRequest: domain.WhyOutsideHours,
		ContactPhone: "+6281233445566",
	}
	if doctor != "" {
		r.Doctor = &domain.Person{ID: doctor}
	}
	return r
}

func approval(a domain.Appointment, actor string, at time.Time) domain.Approval {
	a.Source = domain.SourceRequest
	return domain.Approval{Appointment: a, ActorID: actor, At: at}
}

func requested(facility, doctor string, start time.Time, minutes int, code string) domain.Appointment {
	return domain.Appointment{FacilityID: facility, Doctor: domain.Person{ID: doctor}, StartsAt: start, Minutes: minutes,
		Kind: domain.KindNew, VisitType: domain.VisitInPerson, Reason: "Fever", BookingCode: code,
		RequestedPatient: &domain.RequestedPatient{FullName: "Bayu Kurniawan", BirthDate: "2022-04-18", Sex: "M"}}
}

func TestRequestCreateGetListAndTotal(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac, other := newFacility(t, pool, "Asia/Jakarta"), newFacility(t, pool, "Asia/Jakarta")
	docA := newMember(t, pool, fac, "dr. A", "doctor")
	docB := newMember(t, pool, fac, "dr. B", "doctor")
	docOther := newMember(t, pool, other, "dr. O", "doctor")
	parent, member := newParent(t, pool)

	r1, err := st.CreateRequest(ctx, newRequest(fac, docA, parent, member, base))
	if err != nil {
		t.Fatal(err)
	}
	if r1.Status != domain.RequestPending || r1.Doctor == nil || r1.Doctor.FullName != "dr. A" || r1.ContactPhone != "+6281233445566" ||
		r1.Patient.FullName != "Bayu Kurniawan" || r1.FamilyMemberID != member || !r1.PreferredStartsAt.Equal(base) || r1.ResolvedAt != nil {
		t.Fatalf("created: %+v", r1)
	}
	r2, err := st.CreateRequest(ctx, newRequest(fac, docB, parent, "", base.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	r3, err := st.CreateRequest(ctx, newRequest(fac, "", parent, "", base.Add(2*time.Hour)))
	if err != nil || r3.Doctor != nil {
		t.Fatalf("no doctor: %+v %v", r3, err)
	}
	if _, err := st.CreateRequest(ctx, newRequest(other, docOther, parent, "", base)); err != nil {
		t.Fatal(err)
	}

	if _, err := st.CreateRequest(ctx, newRequest(fac, docOther, parent, "", base)); !errors.Is(err, domain.ErrDoctorNotFound) {
		t.Fatalf("doctor of another facility: %v", err)
	}
	if _, err := st.CreateRequest(ctx, newRequest(fac, "not-a-uuid", parent, "", base)); !errors.Is(err, domain.ErrDoctorNotFound) {
		t.Fatalf("malformed doctor: %v", err)
	}

	ids := func(rs []domain.Request) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.ID)
		}
		return out
	}
	all, err := st.ListRequests(ctx, fac, domain.RequestFilter{Status: domain.RequestPending, Limit: 10})
	if err != nil || len(all) != 3 {
		t.Fatalf("list: %v %v", ids(all), err)
	}
	if all[0].ID != r1.ID || all[1].ID != r2.ID || all[2].ID != r3.ID {
		t.Fatalf("order: %v", ids(all))
	}
	mine, err := st.ListRequests(ctx, fac, domain.RequestFilter{Status: domain.RequestPending, DoctorID: docA, Limit: 10})
	if err != nil || len(mine) != 2 || mine[0].ID != r1.ID || mine[1].ID != r3.ID {
		t.Fatalf("doctor scope: %v %v", ids(mine), err)
	}
	// Keyset paging: limit 1 returns two rows (one extra), the cursor continues after the first.
	page, err := st.ListRequests(ctx, fac, domain.RequestFilter{Limit: 1})
	if err != nil || len(page) != 2 {
		t.Fatalf("page: %v %v", ids(page), err)
	}
	next, err := st.ListRequests(ctx, fac, domain.RequestFilter{Limit: 5, Cursor: &domain.RequestCursor{CreatedAt: page[0].CreatedAt, ID: page[0].ID}})
	if err != nil || len(next) != 2 || next[0].ID != r2.ID {
		t.Fatalf("after cursor: %v %v", ids(next), err)
	}
	if n, err := st.PendingRequestTotal(ctx, fac); err != nil || n != 3 {
		t.Fatalf("total: %d %v", n, err)
	}
	if n, _ := st.PendingRequestTotal(ctx, other); n != 1 {
		t.Fatalf("total of other facility: %d", n)
	}

	// Facility isolation on every method.
	if _, err := st.GetRequest(ctx, other, r1.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("get across facilities: %v", err)
	}
	if _, err := st.DeclineRequest(ctx, other, r1.ID, "", "no", time.Now()); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("decline across facilities: %v", err)
	}
	if _, _, err := st.ApproveRequest(ctx, other, r1.ID, approval(requested(other, docOther, base, 30, "AP-0001"), "", time.Now())); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("approve across facilities: %v", err)
	}
	if _, err := st.GetRequest(ctx, fac, "not-a-uuid"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("malformed id: %v", err)
	}
	if got, _ := st.GetRequest(ctx, fac, r1.ID); got.Status != domain.RequestPending {
		t.Fatalf("a request of another facility was changed: %+v", got)
	}
}

func TestApproveRequestIsAtomic(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	staffID := newMember(t, pool, fac, "Rina", "staff")
	pat := newPatient(t, pool, fac, "Kenzo", "RM-000001")
	parent, member := newParent(t, pool)
	now := time.Now().UTC().Truncate(time.Second)

	req, err := st.CreateRequest(ctx, newRequest(fac, doc, parent, member, base))
	if err != nil {
		t.Fatal(err)
	}
	// The slot is taken: the approval fails and the request stays pending (no half-done state).
	if _, err := st.Create(ctx, booking(fac, doc, pat, base, 30), ""); err != nil {
		t.Fatal(err)
	}
	var taken *domain.SlotTakenError
	if _, _, err := st.ApproveRequest(ctx, fac, req.ID, approval(requested(fac, doc, base, 30, "AP-1111"), staffID, now)); !errors.As(err, &taken) {
		t.Fatalf("want slot taken, got %v", err)
	}
	got, _ := st.GetRequest(ctx, fac, req.ID)
	if got.Status != domain.RequestPending || got.ResolvedAt != nil || got.ResolvedBy != "" || got.AppointmentID != "" {
		t.Fatalf("request changed by a failed approval: %+v", got)
	}
	// An unknown patient, an unknown doctor and a taken booking code also leave it pending.
	bad := requested(fac, doc, base.Add(time.Hour), 30, "AP-1111")
	bad.RequestedPatient, bad.Patient = nil, &domain.PatientRef{ID: "c0000000-0000-4000-8000-0000000000bb"}
	if _, _, err := st.ApproveRequest(ctx, fac, req.ID, approval(bad, staffID, now)); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Fatalf("unknown patient: %v", err)
	}
	if _, _, err := st.ApproveRequest(ctx, fac, req.ID, approval(requested(fac, "c0000000-0000-4000-8000-0000000000cc", base.Add(time.Hour), 30, "AP-1111"), staffID, now)); !errors.Is(err, domain.ErrDoctorNotFound) {
		t.Fatalf("unknown doctor: %v", err)
	}
	if _, err := st.Create(ctx, bookingWithCode(booking(fac, doc, pat, base.Add(5*time.Hour), 30), "AP-2222"), ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ApproveRequest(ctx, fac, req.ID, approval(requested(fac, doc, base.Add(time.Hour), 30, "AP-2222"), staffID, now)); !errors.Is(err, domain.ErrCodeTaken) {
		t.Fatalf("code taken: %v", err)
	}
	if got, _ := st.GetRequest(ctx, fac, req.ID); got.Status != domain.RequestPending {
		t.Fatalf("still pending expected: %+v", got)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM appointments WHERE facility_id = $1 AND source = 'request'`, fac).Scan(&n); err != nil || n != 0 {
		t.Fatalf("failed approvals left %d appointments (%v)", n, err)
	}

	// Success: both rows, the event, and the link.
	resolved, appt, err := st.ApproveRequest(ctx, fac, req.ID, approval(requested(fac, doc, base.Add(time.Hour), 45, "AP-3333"), staffID, now))
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Status != domain.RequestApproved || resolved.AppointmentID != appt.ID || resolved.ResolvedBy != staffID ||
		resolved.ResolvedAt == nil || !resolved.ResolvedAt.Equal(now) {
		t.Fatalf("request: %+v", resolved)
	}
	if appt.Status != domain.StatusBooked || appt.Source != domain.SourceRequest || appt.BookingCode != "AP-3333" || appt.Minutes != 45 ||
		appt.RequestedPatient == nil || appt.RequestedPatient.FullName != "Bayu Kurniawan" || appt.Kind != domain.KindNew {
		t.Fatalf("appointment: %+v", appt)
	}
	if evs, err := st.Events(ctx, fac, appt.ID); err != nil || len(evs) != 1 || evs[0].Status != domain.StatusBooked {
		t.Fatalf("events: %+v %v", evs, err)
	}
	if _, _, err := st.ApproveRequest(ctx, fac, req.ID, approval(requested(fac, doc, base.Add(3*time.Hour), 30, "AP-4444"), staffID, now)); !errors.Is(err, domain.ErrRequestResolved) {
		t.Fatalf("second approval: %v", err)
	}
	if _, err := st.DeclineRequest(ctx, fac, req.ID, staffID, "late", now); !errors.Is(err, domain.ErrRequestResolved) {
		t.Fatalf("decline after approval: %v", err)
	}
}

func bookingWithCode(a domain.Appointment, code string) domain.Appointment {
	a.BookingCode = code
	return a
}

// Two staff approving the same request: exactly one succeeds. The pool has two connections, so a store that asked the
// pool for another connection while holding its transaction would deadlock here.
func TestParallelApprovalsOfOneRequestOnASmallPool(t *testing.T) {
	st, pool := newStoreSized(t, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	staffID := newMember(t, pool, fac, "Rina", "staff")
	parent, member := newParent(t, pool)
	req, err := st.CreateRequest(ctx, newRequest(fac, doc, parent, member, base))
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
			_, _, errs[i] = st.ApproveRequest(ctx, fac, req.ID, approval(requested(fac, doc, base, 30, "AP-"+string(rune('1'+i))+"000"), staffID, time.Now()))
		}()
	}
	close(start)
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, domain.ErrRequestResolved):
		default:
			t.Errorf("unexpected: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d approvals succeeded, want exactly 1", ok)
	}
	var appts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM appointments WHERE facility_id = $1`, fac).Scan(&appts); err != nil || appts != 1 {
		t.Fatalf("appointments: %d %v", appts, err)
	}
}

// Different requests for the same slot: the exclusion constraint lets exactly one approval in, the others report a
// taken slot and stay pending, again on a two-connection pool.
func TestParallelApprovalsForOneSlotOnASmallPool(t *testing.T) {
	st, pool := newStoreSized(t, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	parent, member := newParent(t, pool)

	const n = 6
	reqs := make([]domain.Request, n)
	for i := range n {
		r, err := st.CreateRequest(ctx, newRequest(fac, doc, parent, member, base))
		if err != nil {
			t.Fatal(err)
		}
		reqs[i] = r
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, errs[i] = st.ApproveRequest(ctx, fac, reqs[i].ID, approval(requested(fac, doc, base, 30, "AP-"+string(rune('1'+i))+"111"), "", time.Now()))
		}()
	}
	close(start)
	wg.Wait()
	ok := 0
	for _, err := range errs {
		var taken *domain.SlotTakenError
		switch {
		case err == nil:
			ok++
		case errors.As(err, &taken):
		default:
			t.Errorf("unexpected: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d approvals succeeded, want exactly 1", ok)
	}
	if total, err := st.PendingRequestTotal(ctx, fac); err != nil || total != n-1 {
		t.Fatalf("pending after: %d %v", total, err)
	}
}

func TestDeclineAndExpireRequests(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac, other := newFacility(t, pool, "Asia/Jakarta"), newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	docOther := newMember(t, pool, other, "dr. O", "doctor")
	staffID := newMember(t, pool, fac, "Rina", "staff")
	parent, member := newParent(t, pool)
	now := time.Now().UTC().Truncate(time.Second) // created_at defaults to the database's now()

	declined, err := st.CreateRequest(ctx, newRequest(fac, doc, parent, member, now.Add(48*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	d, err := st.DeclineRequest(ctx, fac, declined.ID, staffID, "Doctor is not available.", now)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != domain.RequestDeclined || d.DeclineReason != "Doctor is not available." || d.ResolvedBy != staffID || d.ResolvedAt == nil {
		t.Fatalf("declined: %+v", d)
	}
	if _, err := st.DeclineRequest(ctx, fac, declined.ID, staffID, "", now); !errors.Is(err, domain.ErrRequestResolved) {
		t.Fatalf("decline twice: %v", err)
	}
	if d2, err := st.DeclineRequest(ctx, fac, mustCreate(t, st, newRequest(fac, doc, parent, "", now.Add(48*time.Hour))).ID, "", "", now); err != nil || d2.DeclineReason != "" {
		t.Fatalf("decline without reason or actor: %+v %v", d2, err)
	}

	pastPreferred := mustCreate(t, st, newRequest(fac, doc, parent, "", now.Add(-time.Hour)))
	fresh := mustCreate(t, st, newRequest(fac, doc, parent, "", now.Add(48*time.Hour)))
	otherFac := mustCreate(t, st, newRequest(other, docOther, parent, "", now.Add(-time.Hour)))
	old := mustCreate(t, st, newRequest(fac, doc, parent, "", now.Add(30*24*time.Hour)))
	if _, err := pool.Exec(ctx, `UPDATE appointment_requests SET created_at = $2 WHERE id = $1`, old.ID, now.Add(-8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	approvedAlready := mustCreate(t, st, newRequest(fac, doc, parent, "", now.Add(-time.Hour)))
	if _, _, err := st.ApproveRequest(ctx, fac, approvedAlready.ID, approval(requested(fac, doc, now.Add(5*time.Hour), 30, "AP-5555"), staffID, now)); err != nil {
		t.Fatal(err)
	}

	expired, err := st.ExpireRequests(ctx, now, now.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]domain.Request{}
	for _, r := range expired {
		got[r.ID] = r
	}
	if len(got) != 3 || got[pastPreferred.ID].ID == "" || got[old.ID].ID == "" || got[otherFac.ID].ID == "" {
		t.Fatalf("expired: %d %+v", len(got), got)
	}
	if r := got[pastPreferred.ID]; r.Status != domain.RequestExpired || r.ResolvedAt == nil || r.Doctor == nil || r.Patient.FullName == "" {
		t.Fatalf("expired row: %+v", r)
	}
	for id, want := range map[string]string{fresh.ID: domain.RequestPending, approvedAlready.ID: domain.RequestApproved, declined.ID: domain.RequestDeclined} {
		r, _ := st.GetRequest(ctx, fac, id)
		if r.Status != want {
			t.Errorf("%s is %s, want %s", id, r.Status, want)
		}
	}
	if again, err := st.ExpireRequests(ctx, now, now.Add(-7*24*time.Hour)); err != nil || len(again) != 0 {
		t.Fatalf("second run: %d %v", len(again), err)
	}
	if _, err := st.DeclineRequest(ctx, fac, pastPreferred.ID, staffID, "", now); !errors.Is(err, domain.ErrRequestResolved) {
		t.Fatalf("decline expired: %v", err)
	}
}

func mustCreate(t *testing.T, st *store.Postgres, r domain.Request) domain.Request {
	t.Helper()
	out, err := st.CreateRequest(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRequestResolvedConstraint(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	parent, _ := newParent(t, pool)
	r := mustCreate(t, st, newRequest(fac, "", parent, "", base))
	if _, err := pool.Exec(ctx, `UPDATE appointment_requests SET status = 'declined' WHERE id = $1`, r.ID); err == nil {
		t.Fatal("a resolved status without resolved_at must be rejected")
	}
}
