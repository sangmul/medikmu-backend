package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/schedule/domain"
	"github.com/sangmul/medikmu-backend/internal/schedule/scheduletest"
	"github.com/sangmul/medikmu-backend/internal/schedule/service"
)

const (
	facA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"

	adminID = "10000000-0000-4000-8000-000000000001"
	drAnin  = "20000000-0000-4000-8000-000000000001"
	drTiara = "20000000-0000-4000-8000-000000000002"
	nurseID = "30000000-0000-4000-8000-000000000001"
	staffID = "30000000-0000-4000-8000-000000000004"
	pharmID = "30000000-0000-4000-8000-000000000002"
	drOther = "20000000-0000-4000-8000-0000000000bb" // doctor of facility B only
)

// 2026-12-01 10:00 WIB (a Tuesday).
var clock = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

type env struct {
	svc   *service.Service
	store *scheduletest.MemStore
	appts *scheduletest.Appointments
	audit *audit.Memory
}

func newEnv() *env {
	st := scheduletest.NewMemStore()
	st.AddDoctor(facA, drAnin, "Asia/Jakarta", 30, false)
	st.AddDoctor(facA, drTiara, "Asia/Jakarta", 30, false)
	st.AddDoctor(facB, drOther, "Asia/Makassar", 30, false)
	ap, au := scheduletest.NewAppointments(), &audit.Memory{}
	return &env{svc: service.New(st, au, service.WithAppointments(ap), service.WithClock(func() time.Time { return clock })), store: st, appts: ap, audit: au}
}

func who(user, facility, role string) authctx.Principal {
	return authctx.Principal{UserID: user, FacilityID: facility, Role: role}
}

func week() []service.HourInput {
	return []service.HourInput{
		{Weekday: 1, Start: "08:00", End: "12:00", Room: "Ruang 1"},
		{Weekday: 1, Start: "13:00", End: "15:00"},
		{Weekday: 3, Start: "08:00", End: "10:00"},
	}
}

func fieldsOf(t *testing.T, err error) map[string]string {
	t.Helper()
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want validation error, got %v", err)
	}
	return ve.Fields
}

func TestHoursAuthorization(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		caller  authctx.Principal
		target  string
		wantErr error
	}{
		{"admin edits any doctor", who(adminID, facA, "admin"), drAnin, nil},
		{"doctor edits self", who(drAnin, facA, "doctor"), drAnin, nil},
		{"doctor cannot edit a colleague", who(drAnin, facA, "doctor"), drTiara, domain.ErrForbidden},
		{"nurse cannot edit", who(nurseID, facA, "nurse"), drAnin, domain.ErrForbidden},
		{"staff cannot edit", who(staffID, facA, "staff"), drAnin, domain.ErrForbidden},
		{"no facility", who(adminID, "", ""), drAnin, domain.ErrForbidden},
		{"admin of another facility sees 404", who(adminID, facB, "admin"), drAnin, domain.ErrNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv()
			_, err := e.svc.SetHours(ctx, tc.caller, tc.target, week())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestHoursReadRoles(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	if _, err := e.svc.SetHours(ctx, who(adminID, facA, "admin"), drAnin, week()); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"admin", "doctor", "nurse", "staff"} {
		v, err := e.svc.GetHours(ctx, who(nurseID, facA, role), drAnin)
		if err != nil || len(v.Hours) != 3 || v.Timezone != "Asia/Jakarta" {
			t.Errorf("%s: %+v %v", role, v, err)
		}
	}
	if _, err := e.svc.GetHours(ctx, who(pharmID, facA, "pharmacist"), drAnin); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("pharmacist: %v", err)
	}
	// Facility isolation: B cannot read A's doctor; A cannot read B's doctor.
	if _, err := e.svc.GetHours(ctx, who(adminID, facB, "admin"), drAnin); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("B reads A: %v", err)
	}
	if _, err := e.svc.GetHours(ctx, who(adminID, facA, "admin"), drOther); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("A reads B: %v", err)
	}
	// Facility B has its own time zone.
	if v, _ := e.svc.GetHours(ctx, who(adminID, facB, "admin"), drOther); v.Timezone != "Asia/Makassar" || len(v.Hours) != 0 {
		t.Errorf("B own: %+v", v)
	}
}

func TestSetHoursValidation(t *testing.T) {
	ctx := context.Background()
	admin := who(adminID, facA, "admin")
	tests := []struct {
		name string
		in   []service.HourInput
		want map[string]string // field -> any non-empty reason expected
	}{
		{"overlap on same weekday", []service.HourInput{{Weekday: 1, Start: "08:00", End: "12:00"}, {Weekday: 1, Start: "11:00", End: "13:00"}},
			map[string]string{"hours[1]": ""}},
		{"touching ranges are fine and different weekdays never overlap", []service.HourInput{
			{Weekday: 1, Start: "08:00", End: "12:00"}, {Weekday: 1, Start: "12:00", End: "13:00"}, {Weekday: 2, Start: "08:00", End: "12:00"}}, nil},
		{"end not after start", []service.HourInput{{Weekday: 1, Start: "08:00", End: "08:00"}}, map[string]string{"hours[0].end_time": ""}},
		{"bad format", []service.HourInput{{Weekday: 1, Start: "8:00", End: "25:00"}}, map[string]string{"hours[0].start_time": "", "hours[0].end_time": ""}},
		{"bad weekday", []service.HourInput{{Weekday: 7, Start: "08:00", End: "09:00"}}, map[string]string{"hours[0].weekday": ""}},
		{"long room", []service.HourInput{{Weekday: 1, Start: "08:00", End: "09:00", Room: string(make([]byte, 101))}}, map[string]string{"hours[0].room": ""}},
		{"empty week clears hours", nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv()
			_, err := e.svc.SetHours(ctx, admin, drAnin, tc.in)
			if tc.want == nil {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			got := fieldsOf(t, err)
			if len(got) != len(tc.want) {
				t.Fatalf("fields = %v, want keys %v", got, tc.want)
			}
			for k := range tc.want {
				if got[k] == "" {
					t.Errorf("missing %s in %v", k, got)
				}
			}
			if len(e.audit.Entries) != 0 {
				t.Error("a rejected write must not be audited")
			}
		})
	}
}

func TestSetHoursReplacesWeekAndAudits(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	admin := who(adminID, facA, "admin")
	if _, err := e.svc.SetHours(ctx, admin, drAnin, week()); err != nil {
		t.Fatal(err)
	}
	v, err := e.svc.SetHours(ctx, admin, drAnin, []service.HourInput{{Weekday: 5, Start: "09:00", End: "11:00"}})
	if err != nil || len(v.Hours) != 1 || v.Hours[0].Weekday != 5 || v.Hours[0].StartMin != 540 {
		t.Fatalf("replace: %+v %v", v, err)
	}
	got, _ := e.svc.GetHours(ctx, admin, drAnin)
	if len(got.Hours) != 1 {
		t.Fatalf("stored: %+v", got.Hours)
	}
	if acts := e.audit.Actions(); len(acts) != 2 || acts[1] != "doctor.hours.update" {
		t.Fatalf("audit: %v", acts)
	}
	if en := e.audit.Entries[1]; en.FacilityID != facA || en.ActorID != adminID || en.ResourceID != drAnin {
		t.Fatalf("audit entry: %+v", en)
	}
}

func TestBookableDoctorKeepsHours(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	e.store.SetBookable(facA, drAnin, true)
	_, err := e.svc.SetHours(ctx, who(adminID, facA, "admin"), drAnin, nil)
	if f := fieldsOf(t, err); f["hours"] == "" {
		t.Fatalf("fields: %v", f)
	}
}

func TestHasHours(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	if ok, err := e.svc.HasHours(ctx, facA, drAnin); err != nil || ok {
		t.Fatalf("before: %v %v", ok, err)
	}
	_, _ = e.svc.SetHours(ctx, who(adminID, facA, "admin"), drAnin, week())
	if ok, _ := e.svc.HasHours(ctx, facA, drAnin); !ok {
		t.Fatal("after")
	}
	if ok, _ := e.svc.HasHours(ctx, facB, drAnin); ok {
		t.Fatal("other facility must not see the hours")
	}
}

func visit(id string, startsAt time.Time, minutes int, status string) domain.Visit {
	return domain.Visit{ID: id, StartsAt: startsAt, Minutes: minutes, PatientName: "Kenzo", Reason: "Vaksin", Status: status}
}

func TestSetHoursCountsAffectedVisits(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	wib := time.FixedZone("WIB", 7*3600)
	// Wednesday 2026-12-02: 09:00 inside 08:00-10:00, 11:00 outside; Thursday 09:00 outside; a cancelled one is ignored.
	e.appts.Add(facA, drAnin, visit("a", time.Date(2026, 12, 2, 9, 0, 0, 0, wib), 30, "booked"))
	e.appts.Add(facA, drAnin, visit("b", time.Date(2026, 12, 2, 11, 0, 0, 0, wib), 30, "booked"))
	e.appts.Add(facA, drAnin, visit("c", time.Date(2026, 12, 3, 9, 0, 0, 0, wib), 30, "booked"))
	e.appts.Add(facA, drAnin, visit("d", time.Date(2026, 12, 3, 9, 0, 0, 0, wib), 30, "cancelled"))
	v, err := e.svc.SetHours(ctx, who(adminID, facA, "admin"), drAnin, []service.HourInput{{Weekday: 3, Start: "08:00", End: "10:00"}})
	if err != nil || v.AffectedAppointments != 2 {
		t.Fatalf("affected = %d, err %v", v.AffectedAppointments, err)
	}
}

func TestLeaveLifecycle(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	self := who(drAnin, facA, "doctor")
	res, err := e.svc.CreateLeave(ctx, self, drAnin, service.LeaveInput{From: "2026-12-24", To: "2026-12-26", Type: "annual", Note: "Family trip"})
	if err != nil || res.Leave.ID == "" || res.Leave.CreatedBy != drAnin || len(res.Affected) != 0 {
		t.Fatalf("create: %+v %v", res, err)
	}
	// Overlap reports the clashing leave; edges are inclusive.
	for _, in := range []service.LeaveInput{
		{From: "2026-12-20", To: "2026-12-24", Type: "sick"},
		{From: "2026-12-26", To: "2026-12-30", Type: "sick"},
		{From: "2026-12-25", To: "2026-12-25", Type: "sick"},
	} {
		_, err := e.svc.CreateLeave(ctx, self, drAnin, in)
		var oe *domain.LeaveOverlapError
		if !errors.As(err, &oe) || oe.From != "2026-12-24" || oe.To != "2026-12-26" {
			t.Fatalf("overlap %+v: %v", in, err)
		}
	}
	// Adjacent leave is fine, and so is the same period for another doctor.
	if _, err := e.svc.CreateLeave(ctx, self, drAnin, service.LeaveInput{From: "2026-12-27", To: "2026-12-27", Type: "other"}); err != nil {
		t.Fatalf("adjacent: %v", err)
	}
	if _, err := e.svc.CreateLeave(ctx, who(adminID, facA, "admin"), drTiara, service.LeaveInput{From: "2026-12-24", To: "2026-12-26", Type: "annual"}); err != nil {
		t.Fatalf("other doctor: %v", err)
	}

	ls, err := e.svc.ListLeaves(ctx, who(nurseID, facA, "nurse"), drAnin, service.LeaveQuery{})
	if err != nil || len(ls) != 2 || ls[0].From != "2026-12-24" {
		t.Fatalf("list: %+v %v", ls, err)
	}
	// from/to filters (overlap semantics).
	ls, _ = e.svc.ListLeaves(ctx, who(nurseID, facA, "nurse"), drAnin, service.LeaveQuery{From: "2026-12-27"})
	if len(ls) != 1 || ls[0].From != "2026-12-27" {
		t.Fatalf("from filter: %+v", ls)
	}
	ls, _ = e.svc.ListLeaves(ctx, who(nurseID, facA, "nurse"), drAnin, service.LeaveQuery{From: "2026-12-01", To: "2026-12-24"})
	if len(ls) != 1 {
		t.Fatalf("to filter: %+v", ls)
	}

	// Delete: nurse and colleague are forbidden, owner and admin may.
	id := res.Leave.ID
	if err := e.svc.DeleteLeave(ctx, who(nurseID, facA, "nurse"), id); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("nurse delete: %v", err)
	}
	if err := e.svc.DeleteLeave(ctx, who(drTiara, facA, "doctor"), id); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("colleague delete: %v", err)
	}
	if err := e.svc.DeleteLeave(ctx, who(adminID, facB, "admin"), id); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other facility delete: %v", err)
	}
	if err := e.svc.DeleteLeave(ctx, self, id); err != nil {
		t.Fatalf("owner delete: %v", err)
	}
	if err := e.svc.DeleteLeave(ctx, self, id); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}
	acts := e.audit.Actions()
	want := []string{"doctor.leave.create", "doctor.leave.create", "doctor.leave.create", "doctor.leave.delete"}
	if len(acts) != len(want) {
		t.Fatalf("audit: %v", acts)
	}
	for i := range want {
		if acts[i] != want[i] {
			t.Fatalf("audit: %v", acts)
		}
	}
}

func TestListLeavesDefaultsToToday(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	admin := who(adminID, facA, "admin")
	// Today is 2026-12-01; an ended leave is hidden unless include_past.
	if _, err := e.svc.CreateLeave(ctx, admin, drAnin, service.LeaveInput{From: "2026-12-01", To: "2026-12-01", Type: "sick"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateLeave(ctx, domain.Leave{FacilityID: facA, DoctorID: drAnin, From: "2026-11-01", To: "2026-11-05", Type: "annual"}); err != nil {
		t.Fatal(err)
	}
	ls, _ := e.svc.ListLeaves(ctx, admin, drAnin, service.LeaveQuery{})
	if len(ls) != 1 {
		t.Fatalf("default: %+v", ls)
	}
	ls, _ = e.svc.ListLeaves(ctx, admin, drAnin, service.LeaveQuery{IncludePast: true})
	if len(ls) != 2 {
		t.Fatalf("include_past: %+v", ls)
	}
	if _, err := e.svc.ListLeaves(ctx, admin, drAnin, service.LeaveQuery{From: "bad"}); fieldsOf(t, err)["from"] == "" {
		t.Fatal("bad from")
	}
}

func TestCreateLeaveValidationAndAuth(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	admin := who(adminID, facA, "admin")
	tests := []struct {
		name  string
		in    service.LeaveInput
		field string
	}{
		{"to before from", service.LeaveInput{From: "2026-12-10", To: "2026-12-09", Type: "annual"}, "to_date"},
		{"period already over", service.LeaveInput{From: "2026-11-20", To: "2026-11-30", Type: "annual"}, "to_date"},
		{"more than 366 days", service.LeaveInput{From: "2026-12-01", To: "2027-12-02", Type: "annual"}, "to_date"},
		{"bad date", service.LeaveInput{From: "10-12-2026", To: "2026-12-12", Type: "annual"}, "from_date"},
		{"unknown type", service.LeaveInput{From: "2026-12-10", To: "2026-12-12", Type: "vacation"}, "type"},
		{"long note", service.LeaveInput{From: "2026-12-10", To: "2026-12-12", Type: "sick", Note: string(make([]byte, 501))}, "note"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.svc.CreateLeave(ctx, admin, drAnin, tc.in)
			if fieldsOf(t, err)[tc.field] == "" {
				t.Fatalf("want error on %s, got %v", tc.field, err)
			}
		})
	}
	// Leave that started in the past but is still running is allowed; exactly 366 days too.
	if _, err := e.svc.CreateLeave(ctx, admin, drAnin, service.LeaveInput{From: "2026-11-20", To: "2026-12-01", Type: "sick"}); err != nil {
		t.Errorf("ongoing leave: %v", err)
	}
	if _, err := e.svc.CreateLeave(ctx, admin, drTiara, service.LeaveInput{From: "2026-12-01", To: "2027-12-01", Type: "annual"}); err != nil {
		t.Errorf("366 days: %v", err)
	}
	for _, c := range []authctx.Principal{who(nurseID, facA, "nurse"), who(staffID, facA, "staff"), who(drTiara, facA, "doctor")} {
		if _, err := e.svc.CreateLeave(ctx, c, drAnin, service.LeaveInput{From: "2027-02-01", To: "2027-02-02", Type: "sick"}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", c.Role, err)
		}
	}
	if _, err := e.svc.CreateLeave(ctx, who(adminID, facB, "admin"), drAnin, service.LeaveInput{From: "2027-02-01", To: "2027-02-02", Type: "sick"}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other facility: %v", err)
	}
}

func TestCreateLeaveReturnsAffectedVisits(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	wib := time.FixedZone("WIB", 7*3600)
	e.appts.Add(facA, drAnin, visit("late", time.Date(2026, 12, 26, 23, 30, 0, 0, wib), 30, "booked"))
	e.appts.Add(facA, drAnin, visit("early", time.Date(2026, 12, 24, 9, 30, 0, 0, wib), 30, "booked"))
	e.appts.Add(facA, drAnin, visit("after", time.Date(2026, 12, 27, 0, 0, 0, 0, wib), 30, "booked"))
	e.appts.Add(facA, drAnin, visit("cancelled", time.Date(2026, 12, 25, 9, 0, 0, 0, wib), 30, "cancelled"))
	e.appts.Add(facA, drTiara, visit("other doctor", time.Date(2026, 12, 25, 9, 0, 0, 0, wib), 30, "booked"))
	res, err := e.svc.CreateLeave(ctx, who(adminID, facA, "admin"), drAnin, service.LeaveInput{From: "2026-12-24", To: "2026-12-26", Type: "annual"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Affected) != 2 || res.Affected[0].ID != "early" || res.Affected[0].Date != "2026-12-24" || res.Affected[0].Time != "09:30" ||
		res.Affected[1].ID != "late" || res.Affected[1].Time != "23:30" {
		t.Fatalf("affected: %+v", res.Affected)
	}
}

func TestAvailabilityAndSlots(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	admin := who(adminID, facA, "admin")
	wib := time.FixedZone("WIB", 7*3600)
	// Wednesday 08:00-10:00 (4 half-hour slots); 08:30 booked on 2026-12-02; leave on 2026-12-09.
	if _, err := e.svc.SetHours(ctx, admin, drAnin, []service.HourInput{{Weekday: 3, Start: "08:00", End: "10:00", Room: "R2"}}); err != nil {
		t.Fatal(err)
	}
	e.appts.Add(facA, drAnin, visit("v", time.Date(2026, 12, 2, 8, 30, 0, 0, wib), 30, "booked"))
	e.appts.Add(facA, drAnin, visit("o", time.Date(2026, 12, 2, 9, 0, 0, 0, wib), 30, "open"))
	e.appts.Add(facA, drTiara, visit("other", time.Date(2026, 12, 2, 8, 0, 0, 0, wib), 30, "booked"))
	if _, err := e.svc.CreateLeave(ctx, admin, drAnin, service.LeaveInput{From: "2026-12-09", To: "2026-12-10", Type: "annual"}); err != nil {
		t.Fatal(err)
	}

	r, err := e.svc.Slots(ctx, who(staffID, facA, "staff"), drAnin, "2026-12-02", 0)
	if err != nil || !r.Day.Working || r.Minutes != 30 || r.SlotMinutes != 30 || len(r.Day.Slots) != 4 {
		t.Fatalf("slots: %+v %v", r, err)
	}
	if s := r.Day.Slots[1]; s.Available || s.Reason != "booked" || s.Time != "08:30" {
		t.Fatalf("08:30: %+v", s)
	}
	if s := r.Day.Slots[0]; !s.Available || s.StartsAt.UTC().Format(time.RFC3339) != "2026-12-02T01:00:00Z" {
		t.Fatalf("08:00: %+v", s)
	}
	if !r.Day.Slots[2].Available { // an open (unconfirmed) request does not block
		t.Fatalf("09:00 should be free: %+v", r.Day.Slots[2])
	}
	// 60 minutes, step 30: 08:00 and 08:30 overlap the booked 08:30 visit; 09:00 fits; 09:30 would run past 10:00.
	r, _ = e.svc.Slots(ctx, admin, drAnin, "2026-12-02", 60)
	if len(r.Day.Slots) != 3 || r.Day.Slots[0].Available || r.Day.Slots[1].Available || r.Day.Slots[2].Time != "09:00" || !r.Day.Slots[2].Available {
		t.Fatalf("60 min: %+v", r.Day.Slots)
	}
	// The other doctor is not blocked by this doctor's visit (and vice versa).
	if _, err := e.svc.SetHours(ctx, admin, drTiara, []service.HourInput{{Weekday: 3, Start: "08:00", End: "09:00"}}); err != nil {
		t.Fatal(err)
	}
	r, _ = e.svc.Slots(ctx, admin, drTiara, "2026-12-02", 0)
	if len(r.Day.Slots) != 2 || r.Day.Slots[0].Available || !r.Day.Slots[1].Available {
		t.Fatalf("tiara: %+v", r.Day.Slots)
	}
	// Leave day.
	r, _ = e.svc.Slots(ctx, admin, drAnin, "2026-12-09", 0)
	if r.Day.Working || r.Day.Leave == nil || r.Day.Leave.To != "2026-12-10" || len(r.Day.Slots) != 0 {
		t.Fatalf("leave: %+v", r.Day)
	}

	a, err := e.svc.Availability(ctx, who(nurseID, facA, "nurse"), drAnin, "2026-11-30", "2026-12-10")
	if err != nil || len(a.Days) != 11 || a.Timezone != "Asia/Jakarta" {
		t.Fatalf("availability: %+v %v", a, err)
	}
	byDate := map[string]service.AvailabilityDay{}
	for _, d := range a.Days {
		byDate[d.Date] = d
	}
	if d := byDate["2026-11-30"]; d.Working { // past day
		t.Errorf("past: %+v", d)
	}
	if d := byDate["2026-12-02"]; !d.Working || d.FreeSlots != 3 || d.BookedSlots != 1 || len(d.Hours) != 1 {
		t.Errorf("12-02: %+v", d)
	}
	if d := byDate["2026-12-03"]; d.Working || d.FreeSlots != 0 {
		t.Errorf("12-03 (Thursday): %+v", d)
	}
	if d := byDate["2026-12-09"]; d.Working || d.Leave == nil || d.Leave.ID == "" {
		t.Errorf("12-09 leave: %+v", d)
	}
	if d := byDate["2026-12-10"]; d.Leave == nil { // last day of leave, inclusive
		t.Errorf("12-10: %+v", d)
	}
}

func TestSlotsAndAvailabilityValidationAndIsolation(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	admin := who(adminID, facA, "admin")
	for _, tc := range []struct {
		name, date string
		minutes    int
		field      string
	}{
		{"missing date", "", 0, "date"},
		{"bad date", "2026-13-40", 0, "date"},
		{"too short", "2026-12-02", 1, "minutes"},
		{"too long", "2026-12-02", 241, "minutes"},
	} {
		if _, err := e.svc.Slots(ctx, admin, drAnin, tc.date, tc.minutes); fieldsOf(t, err)[tc.field] == "" {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	for _, tc := range []struct{ name, from, to, field string }{
		{"missing from", "", "2026-12-10", "from"},
		{"missing to", "2026-12-01", "", "to"},
		{"to before from", "2026-12-10", "2026-12-01", "to"},
		{"63 days", "2026-12-01", "2027-02-01", "to"},
	} {
		if _, err := e.svc.Availability(ctx, admin, drAnin, tc.from, tc.to); fieldsOf(t, err)[tc.field] == "" {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if _, err := e.svc.Availability(ctx, admin, drAnin, "2026-12-01", "2027-01-31"); err != nil { // exactly 62 days
		t.Errorf("62 days: %v", err)
	}
	// Isolation and roles.
	if _, err := e.svc.Slots(ctx, who(adminID, facB, "admin"), drAnin, "2026-12-02", 0); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("B slots of A: %v", err)
	}
	if _, err := e.svc.Availability(ctx, who(adminID, facB, "admin"), drAnin, "2026-12-01", "2026-12-02"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("B availability of A: %v", err)
	}
	if _, err := e.svc.ListLeaves(ctx, who(adminID, facB, "admin"), drAnin, service.LeaveQuery{}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("B leaves of A: %v", err)
	}
	if _, err := e.svc.Slots(ctx, who(pharmID, facA, "pharmacist"), drAnin, "2026-12-02", 0); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("pharmacist: %v", err)
	}
}

func TestNoAppointmentSourceMeansNoVisits(t *testing.T) {
	ctx := context.Background()
	st := scheduletest.NewMemStore()
	st.AddDoctor(facA, drAnin, "Asia/Jakarta", 30, false)
	svc := service.New(st, &audit.Memory{}, service.WithClock(func() time.Time { return clock }))
	admin := who(adminID, facA, "admin")
	if _, err := svc.SetHours(ctx, admin, drAnin, week()); err != nil {
		t.Fatal(err)
	}
	res, err := svc.CreateLeave(ctx, admin, drAnin, service.LeaveInput{From: "2026-12-24", To: "2026-12-26", Type: "annual"})
	if err != nil || res.Affected == nil || len(res.Affected) != 0 {
		t.Fatalf("affected must be an empty list: %+v %v", res.Affected, err)
	}
	r, err := svc.Slots(ctx, admin, drAnin, "2026-12-02", 0)
	if err != nil || len(r.Day.Slots) != 4 {
		t.Fatalf("slots: %+v %v", r.Day.Slots, err)
	}
}
