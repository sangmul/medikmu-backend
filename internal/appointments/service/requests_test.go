package service_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/appointments/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
)

const (
	parent = "f0000000-0000-4000-8000-000000000001"
	member = "6b7c8d9e-0f1a-4b2c-8d3e-4f5a6b7c8d9e"
)

func (e *env) request(t *testing.T, mut func(*service.CreateRequestInput)) domain.Request {
	t.Helper()
	in := service.CreateRequestInput{
		FacilityID: facA, ActorID: parent, DoctorID: docA, FamilyMemberID: member, PreferredStartsAt: at(3, 10, 0),
		Requested: domain.RequestedPatient{FullName: "Bayu Kurniawan", BirthDate: "2022-04-18", Sex: "M"},
		VisitType: domain.VisitInPerson, Reason: "Fever", WhyRequest: domain.WhyOutsideHours, ContactPhone: "+6281233445566",
	}
	if mut != nil {
		mut(&in)
	}
	r, err := e.svc.CreateRequest(t.Context(), in)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	return r
}

func TestCreateRequest(t *testing.T) {
	e := newEnv(t)
	r := e.request(t, nil)
	if r.Status != domain.RequestPending || r.Doctor == nil || r.Doctor.FullName != "dr. Anindya" || r.Patient.FamilyMemberID != member ||
		r.Patient.Phone != "" || r.ContactPhone != "+6281233445566" {
		t.Fatalf("created: %+v", r)
	}
	if !slices.Equal(e.audit.Actions(), []string{"appointment_request.create"}) {
		t.Fatalf("audit: %v", e.audit.Actions())
	}
	if blob := auditBlob(e.audit); strings.Contains(blob, "Bayu") || strings.Contains(blob, "+62812") || strings.Contains(blob, "Fever") {
		t.Fatalf("audit leaks PII: %s", blob)
	}

	t.Run("no doctor is allowed", func(t *testing.T) {
		r := e.request(t, func(in *service.CreateRequestInput) { in.DoctorID, in.WhyRequest = "", domain.WhyNoSlotChosen })
		if r.Doctor != nil {
			t.Fatalf("doctor: %+v", r.Doctor)
		}
	})

	cases := []struct {
		name  string
		mut   func(*service.CreateRequestInput)
		field string
	}{
		{"no name", func(in *service.CreateRequestInput) { in.Requested.FullName = " " }, "requested_patient.full_name"},
		{"bad sex", func(in *service.CreateRequestInput) { in.Requested.Sex = "X" }, "requested_patient.sex"},
		{"bad birth date", func(in *service.CreateRequestInput) { in.Requested.BirthDate = "18-04-2022" }, "requested_patient.birth_date"},
		{"bad why", func(in *service.CreateRequestInput) { in.WhyRequest = "because" }, "why_request"},
		{"bad visit type", func(in *service.CreateRequestInput) { in.VisitType = "phone" }, "visit_type"},
		{"past", func(in *service.CreateRequestInput) { in.PreferredStartsAt = clock.Add(-time.Hour) }, "preferred_starts_at"},
		{"zero time", func(in *service.CreateRequestInput) { in.PreferredStartsAt = time.Time{} }, "preferred_starts_at"},
		{"long reason", func(in *service.CreateRequestInput) { in.Reason = strings.Repeat("a", 201) }, "reason"},
		{"long phone", func(in *service.CreateRequestInput) { in.ContactPhone = strings.Repeat("1", 31) }, "contact_phone"},
		{"bad family member id", func(in *service.CreateRequestInput) { in.FamilyMemberID = "x" }, "family_member_id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := service.CreateRequestInput{FacilityID: facA, ActorID: parent, PreferredStartsAt: at(3, 10, 0),
				Requested:  domain.RequestedPatient{FullName: "Bayu", BirthDate: "2022-04-18", Sex: "M"},
				WhyRequest: domain.WhyNewPatient}
			c.mut(&in)
			_, err := e.svc.CreateRequest(t.Context(), in)
			if _, ok := fields(t, err)[c.field]; !ok {
				t.Fatalf("want field %s, got %v", c.field, err)
			}
		})
	}
	t.Run("unknown doctor and no facility", func(t *testing.T) {
		_, err := e.svc.CreateRequest(t.Context(), service.CreateRequestInput{FacilityID: facA, ActorID: parent, DoctorID: docB,
			PreferredStartsAt: at(3, 10, 0), WhyRequest: domain.WhyNewPatient,
			Requested: domain.RequestedPatient{FullName: "Bayu", BirthDate: "2022-04-18", Sex: "M"}})
		if !errors.Is(err, domain.ErrDoctorNotFound) { // docB is a doctor of facility B only
			t.Fatalf("got %v", err)
		}
		if _, err := e.svc.CreateRequest(t.Context(), service.CreateRequestInput{}); !errors.Is(err, domain.ErrForbidden) {
			t.Fatalf("got %v", err)
		}
	})
}

func auditBlob(a *audit.Memory) string { return fmt.Sprintf("%+v", a.Entries) }

func TestListRequestsRolesScopeAndPendingTotal(t *testing.T) {
	e := newEnv(t)
	forA := e.request(t, nil)
	forA2 := e.request(t, func(in *service.CreateRequestInput) { in.DoctorID = docA2 })
	nobody := e.request(t, func(in *service.CreateRequestInput) { in.DoctorID, in.WhyRequest = "", domain.WhyNoSlotChosen })
	other, err := e.svc.CreateRequest(t.Context(), service.CreateRequestInput{FacilityID: facB, ActorID: parent, PreferredStartsAt: at(3, 10, 0),
		WhyRequest: domain.WhyNewPatient, Requested: domain.RequestedPatient{FullName: "X", BirthDate: "2022-04-18", Sex: "M"}})
	if err != nil {
		t.Fatal(err)
	}

	ids := func(p service.RequestPage) []string {
		var out []string
		for _, r := range p.Requests {
			out = append(out, r.ID)
		}
		return out
	}
	t.Run("front desk sees all pending with a facility total", func(t *testing.T) {
		p, err := e.svc.ListRequests(t.Context(), who("staff", staff), service.RequestQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ids(p), []string{forA.ID, forA2.ID, nobody.ID}) || p.PendingTotal != 3 {
			t.Fatalf("ids %v total %d", ids(p), p.PendingTotal)
		}
		if p.Requests[0].Date != "2026-12-03" || p.Requests[0].Time != "10:00" {
			t.Fatalf("local date/time: %+v", p.Requests[0])
		}
	})
	t.Run("a doctor sees theirs and unaddressed, total stays the facility's", func(t *testing.T) {
		p, err := e.svc.ListRequests(t.Context(), who("doctor", docA), service.RequestQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ids(p), []string{forA.ID, nobody.ID}) || p.PendingTotal != 3 {
			t.Fatalf("ids %v total %d", ids(p), p.PendingTotal)
		}
	})
	t.Run("pending_total ignores the page size", func(t *testing.T) {
		p, err := e.svc.ListRequests(t.Context(), who("admin", admin), service.RequestQuery{Limit: 1})
		if err != nil || len(p.Requests) != 1 || p.Next == nil || p.PendingTotal != 3 {
			t.Fatalf("%+v %v", p, err)
		}
		p2, err := e.svc.ListRequests(t.Context(), who("admin", admin), service.RequestQuery{Limit: 2, Cursor: p.Next})
		if err != nil || len(p2.Requests) != 2 || p2.Next != nil {
			t.Fatalf("%+v %v", p2, err)
		}
	})
	t.Run("facility isolation", func(t *testing.T) {
		for _, id := range ids(mustList(t, e, "all")) {
			if id == other.ID {
				t.Fatal("request of facility B listed in A")
			}
		}
		bWho := who("staff", staff)
		bWho.FacilityID = facB
		p, err := e.svc.ListRequests(t.Context(), bWho, service.RequestQuery{})
		if err != nil || !slices.Equal(ids(p), []string{other.ID}) || p.PendingTotal != 1 {
			t.Fatalf("%v %+v %v", ids(p), p, err)
		}
		if _, err := e.svc.ApproveRequest(t.Context(), bWho, forA.ID, service.ApproveInput{}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("approve across facilities: %v", err)
		}
		if _, err := e.svc.DeclineRequest(t.Context(), bWho, forA.ID, ""); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("decline across facilities: %v", err)
		}
	})
	t.Run("status filter and validation", func(t *testing.T) {
		if _, err := e.svc.DeclineRequest(t.Context(), who("staff", staff), forA.ID, ""); err != nil {
			t.Fatal(err)
		}
		if p := mustList(t, e, ""); len(p.Requests) != 2 || p.PendingTotal != 2 {
			t.Fatalf("pending: %+v", p)
		}
		if p := mustList(t, e, "declined"); !slices.Equal(ids(p), []string{forA.ID}) {
			t.Fatalf("declined: %v", ids(p))
		}
		if p := mustList(t, e, "all"); len(p.Requests) != 3 {
			t.Fatalf("all: %v", ids(p))
		}
		for _, q := range []service.RequestQuery{{Status: "weird"}, {Limit: 201}, {Limit: -1}} {
			if _, err := e.svc.ListRequests(t.Context(), who("staff", staff), q); err == nil {
				t.Fatalf("%+v accepted", q)
			}
		}
	})
	t.Run("audited without PII", func(t *testing.T) {
		if !slices.Contains(e.audit.Actions(), "appointment_request.list") {
			t.Fatalf("audit: %v", e.audit.Actions())
		}
	})
}

func mustList(t *testing.T, e *env, status string) service.RequestPage {
	t.Helper()
	p, err := e.svc.ListRequests(t.Context(), who("staff", staff), service.RequestQuery{Status: status})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRequestRolesPharmacistFinanceForbidden(t *testing.T) {
	e := newEnv(t)
	r := e.request(t, nil)
	for _, role := range []string{"pharmacist", "finance", ""} {
		w := who(role, "e0000000-0000-4000-8000-0000000000ff")
		if _, err := e.svc.ListRequests(t.Context(), w, service.RequestQuery{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%q list: %v", role, err)
		}
		if _, err := e.svc.ApproveRequest(t.Context(), w, r.ID, service.ApproveInput{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%q approve: %v", role, err)
		}
		if _, err := e.svc.DeclineRequest(t.Context(), w, r.ID, ""); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%q decline: %v", role, err)
		}
	}
	noFacility := who("admin", admin)
	noFacility.FacilityID = ""
	if _, err := e.svc.ListRequests(t.Context(), noFacility, service.RequestQuery{}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("no facility: %v", err)
	}
}

func TestApproveRequest(t *testing.T) {
	t.Run("defaults create a booked appointment with the requested patient", func(t *testing.T) {
		e := newEnv(t)
		r := e.request(t, func(in *service.CreateRequestInput) { in.WhyRequest = domain.WhyNewPatient })
		res, err := e.svc.ApproveRequest(t.Context(), who("nurse", nurse), r.ID, service.ApproveInput{})
		if err != nil {
			t.Fatal(err)
		}
		a := res.Appointment
		if res.Request.Status != domain.RequestApproved || res.Request.AppointmentID != a.ID || res.Request.ResolvedAt == nil {
			t.Fatalf("request: %+v", res.Request)
		}
		if a.Status != domain.StatusBooked || a.Source != domain.SourceRequest || a.Kind != domain.KindNew || a.Minutes != 30 ||
			!a.StartsAt.Equal(at(3, 10, 0)) || a.Doctor.ID != docA || a.BookingCode == "" || a.Patient != nil ||
			a.RequestedPatient == nil || a.RequestedPatient.FullName != "Bayu Kurniawan" || a.FamilyMemberID != member ||
			a.BookedByUserID != nurse || a.Reason != "Fever" {
			t.Fatalf("appointment: %+v", a)
		}
		if res.Warnings == nil || len(res.Warnings) != 0 {
			t.Fatalf("warnings: %#v", res.Warnings)
		}
		want := []string{"appointment_request.create", "appointment_request.approve", "appointment.create"}
		if !slices.Equal(e.audit.Actions(), want) {
			t.Fatalf("audit: %v", e.audit.Actions())
		}
		if blob := auditBlob(e.audit); strings.Contains(blob, "Bayu") || strings.Contains(blob, "+62812") {
			t.Fatalf("audit leaks PII: %s", blob)
		}
	})
	t.Run("overrides, existing patient and outside-hours warning", func(t *testing.T) {
		e := newEnv(t)
		e.sched.Within = func(time.Time, int) bool { return false }
		r := e.request(t, func(in *service.CreateRequestInput) { in.DoctorID = ""; in.WhyRequest = domain.WhyNoSlotChosen })
		start := at(4, 14, 0)
		res, err := e.svc.ApproveRequest(t.Context(), who("staff", staff), r.ID,
			service.ApproveInput{DoctorID: docA2, StartsAt: &start, Minutes: 45, PatientID: patKen})
		if err != nil {
			t.Fatal(err)
		}
		a := res.Appointment
		if a.Doctor.ID != docA2 || a.Minutes != 45 || !a.StartsAt.Equal(start) || a.Patient == nil || a.Patient.ID != patKen ||
			a.RequestedPatient != nil || a.Kind != domain.KindInPerson {
			t.Fatalf("appointment: %+v", a)
		}
		if !slices.Equal(res.Warnings, []string{domain.WarningOutsideHours}) {
			t.Fatalf("warnings: %v", res.Warnings)
		}
	})
	t.Run("doctor_required unless a doctor approves", func(t *testing.T) {
		e := newEnv(t)
		r := e.request(t, func(in *service.CreateRequestInput) { in.DoctorID = ""; in.WhyRequest = domain.WhyNoSlotChosen })
		if _, err := e.svc.ApproveRequest(t.Context(), who("staff", staff), r.ID, service.ApproveInput{}); !errors.Is(err, domain.ErrDoctorRequired) {
			t.Fatalf("got %v", err)
		}
		res, err := e.svc.ApproveRequest(t.Context(), who("doctor", docA2), r.ID, service.ApproveInput{})
		if err != nil || res.Appointment.Doctor.ID != docA2 {
			t.Fatalf("doctor defaults to themself: %+v %v", res, err)
		}
	})
	t.Run("doctor visibility and no handing over", func(t *testing.T) {
		e := newEnv(t)
		r := e.request(t, nil) // addressed to docA
		if _, err := e.svc.ApproveRequest(t.Context(), who("doctor", docA2), r.ID, service.ApproveInput{}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("colleague's request: %v", err)
		}
		if _, err := e.svc.DeclineRequest(t.Context(), who("doctor", docA2), r.ID, ""); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("colleague's decline: %v", err)
		}
		if _, err := e.svc.ApproveRequest(t.Context(), who("doctor", docA), r.ID, service.ApproveInput{DoctorID: docA2}); !errors.Is(err, domain.ErrForbidden) {
			t.Fatalf("handing over: %v", err)
		}
		if res, err := e.svc.ApproveRequest(t.Context(), who("doctor", docA), r.ID, service.ApproveInput{}); err != nil || res.Appointment.Doctor.ID != docA {
			t.Fatalf("own request: %+v %v", res, err)
		}
	})
	t.Run("failures leave the request pending", func(t *testing.T) {
		e := newEnv(t)
		r := e.request(t, nil)
		e.create(t, who("staff", staff), ken(docA, at(3, 10, 0), 30)) // takes the slot
		var taken *domain.SlotTakenError
		if _, err := e.svc.ApproveRequest(t.Context(), who("staff", staff), r.ID, service.ApproveInput{}); !errors.As(err, &taken) {
			t.Fatalf("slot: %v", err)
		}
		e.sched.AddLeave(facA, docA2, "2026-12-03", "2026-12-04", "leave")
		var leave *domain.DoctorOnLeaveError
		if _, err := e.svc.ApproveRequest(t.Context(), who("staff", staff), r.ID, service.ApproveInput{DoctorID: docA2}); !errors.As(err, &leave) {
			t.Fatalf("leave: %v", err)
		}
		past := clock.Add(-time.Hour)
		if _, err := e.svc.ApproveRequest(t.Context(), who("staff", staff), r.ID, service.ApproveInput{StartsAt: &past}); fields(t, err)["starts_at"] == "" {
			t.Fatalf("past: %v", err)
		}
		if _, err := e.svc.ApproveRequest(t.Context(), who("staff", staff), r.ID, service.ApproveInput{Minutes: 5}); fields(t, err)["minutes"] == "" {
			t.Fatalf("minutes: %v", err)
		}
		if _, err := e.svc.ApproveRequest(t.Context(), who("staff", staff), r.ID, service.ApproveInput{PatientID: patBob}); !errors.Is(err, domain.ErrPatientNotFound) {
			t.Fatalf("patient of another facility: %v", err)
		}
		got, err := e.store.GetRequest(t.Context(), facA, r.ID)
		if err != nil || got.Status != domain.RequestPending || got.AppointmentID != "" {
			t.Fatalf("request after failures: %+v %v", got, err)
		}
		if slices.Contains(e.audit.Actions(), "appointment_request.approve") {
			t.Fatalf("a failed approval was audited: %v", e.audit.Actions())
		}
	})
	t.Run("resolved requests are conflicts", func(t *testing.T) {
		e := newEnv(t)
		r := e.request(t, nil)
		if _, err := e.svc.ApproveRequest(t.Context(), who("staff", staff), r.ID, service.ApproveInput{}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.ApproveRequest(t.Context(), who("admin", admin), r.ID, service.ApproveInput{}); !errors.Is(err, domain.ErrRequestResolved) {
			t.Fatalf("approve twice: %v", err)
		}
		if _, err := e.svc.DeclineRequest(t.Context(), who("admin", admin), r.ID, ""); !errors.Is(err, domain.ErrRequestResolved) {
			t.Fatalf("decline approved: %v", err)
		}
		if _, err := e.svc.ApproveRequest(t.Context(), who("admin", admin), "00000000-0000-4000-9000-000000000999", service.ApproveInput{}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("unknown: %v", err)
		}
	})
	t.Run("two staff approving at once: exactly one wins", func(t *testing.T) {
		e := newEnv(t)
		r := e.request(t, nil)
		const n = 8
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = e.svc.ApproveRequest(context.Background(), who("staff", staff), r.ID, service.ApproveInput{})
			}()
		}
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
			t.Fatalf("%d approvals succeeded, want 1", ok)
		}
	})
}

type captureNotifier struct {
	mu  sync.Mutex
	got []domain.Request
}

func (c *captureNotifier) RequestResolved(_ context.Context, r domain.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, r)
}

func TestDeclineRequest(t *testing.T) {
	e := newEnv(t)
	n := &captureNotifier{}
	e.svc = service.New(e.store, e.audit, service.WithSchedule(e.sched), service.WithClock(func() time.Time { return clock }),
		service.WithRequestNotifier(n))
	r := e.request(t, nil)

	if _, err := e.svc.DeclineRequest(t.Context(), who("staff", staff), r.ID, strings.Repeat("a", 301)); fields(t, err)["reason"] == "" {
		t.Fatalf("long reason accepted: %v", err)
	}
	done, err := e.svc.DeclineRequest(t.Context(), who("staff", staff), r.ID, "  Doctor is not available that day.  ")
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != domain.RequestDeclined || done.DeclineReason != "Doctor is not available that day." || done.ResolvedAt == nil || done.ResolvedBy != staff {
		t.Fatalf("declined: %+v", done)
	}
	if len(n.got) != 1 || n.got[0].DeclineReason == "" {
		t.Fatalf("parent not told with the reason: %+v", n.got)
	}
	if blob := auditBlob(e.audit); strings.Contains(blob, "available") {
		t.Fatalf("audit holds the decline reason: %s", blob)
	}
	if !slices.Contains(e.audit.Actions(), "appointment_request.decline") {
		t.Fatalf("audit: %v", e.audit.Actions())
	}
	if _, err := e.svc.DeclineRequest(t.Context(), who("staff", staff), r.ID, ""); !errors.Is(err, domain.ErrRequestResolved) {
		t.Fatalf("decline twice: %v", err)
	}
	if _, err := e.svc.ApproveRequest(t.Context(), who("staff", staff), r.ID, service.ApproveInput{}); !errors.Is(err, domain.ErrRequestResolved) {
		t.Fatalf("approve declined: %v", err)
	}
	// An empty reason is fine.
	r2 := e.request(t, nil)
	if d, err := e.svc.DeclineRequest(t.Context(), who("admin", admin), r2.ID, ""); err != nil || d.DeclineReason != "" {
		t.Fatalf("no reason: %+v %v", d, err)
	}
}

func TestExpireRequests(t *testing.T) {
	e := newEnv(t)
	n := &captureNotifier{}
	now := clock
	e.svc = service.New(e.store, e.audit, service.WithSchedule(e.sched), service.WithClock(func() time.Time { return now }),
		service.WithRequestNotifier(n))
	soon := e.request(t, func(in *service.CreateRequestInput) { in.PreferredStartsAt = clock.Add(2 * time.Hour) })
	later := e.request(t, func(in *service.CreateRequestInput) { in.PreferredStartsAt = clock.Add(30 * 24 * time.Hour) })
	approved := e.request(t, func(in *service.CreateRequestInput) { in.PreferredStartsAt = clock.Add(2 * time.Hour) })
	if _, err := e.svc.ApproveRequest(t.Context(), who("staff", staff), approved.ID, service.ApproveInput{}); err != nil {
		t.Fatal(err)
	}

	if cnt, err := e.svc.ExpireRequests(t.Context()); err != nil || cnt != 0 {
		t.Fatalf("nothing is due yet: %d %v", cnt, err)
	}
	now = clock.Add(3 * time.Hour) // the preferred time of `soon` has passed
	if cnt, err := e.svc.ExpireRequests(t.Context()); err != nil || cnt != 1 {
		t.Fatalf("preferred time passed: %d %v", cnt, err)
	}
	if got, _ := e.store.GetRequest(t.Context(), facA, soon.ID); got.Status != domain.RequestExpired || got.ResolvedAt == nil {
		t.Fatalf("soon: %+v", got)
	}
	if got, _ := e.store.GetRequest(t.Context(), facA, approved.ID); got.Status != domain.RequestApproved {
		t.Fatalf("an approved request must not expire: %+v", got)
	}
	if _, err := e.svc.DeclineRequest(t.Context(), who("staff", staff), soon.ID, ""); !errors.Is(err, domain.ErrRequestResolved) {
		t.Fatalf("expired is resolved: %v", err)
	}
	now = clock.Add(domain.RequestMaxAge + time.Hour) // older than seven days
	if cnt, err := e.svc.ExpireRequests(t.Context()); err != nil || cnt != 1 {
		t.Fatalf("too old: %d %v", cnt, err)
	}
	if got, _ := e.store.GetRequest(t.Context(), facA, later.ID); got.Status != domain.RequestExpired {
		t.Fatalf("later: %+v", got)
	}
	if len(n.got) != 3 { // approve + two expiries
		t.Fatalf("notifications: %d", len(n.got))
	}
	if cnt, _ := e.svc.ExpireRequests(t.Context()); cnt != 0 {
		t.Fatalf("expiry must be idempotent, got %d", cnt)
	}
	if got := countAction(e.audit, "appointment_request.expire"); got != 2 {
		t.Fatalf("expire audit rows: %d", got)
	}
}

func countAction(a *audit.Memory, action string) int {
	n := 0
	for _, x := range a.Actions() {
		if x == action {
			n++
		}
	}
	return n
}
