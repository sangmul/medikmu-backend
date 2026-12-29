package service_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/appointmentstest"
	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/appointments/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	facA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"

	docA   = "d0000000-0000-4000-8000-00000000000a" // Anindya, facility A
	docA2  = "d0000000-0000-4000-8000-0000000000a2" // Tiara, facility A
	docB   = "d0000000-0000-4000-8000-00000000000b" // facility B
	nurse  = "e0000000-0000-4000-8000-000000000001"
	staff  = "e0000000-0000-4000-8000-000000000002"
	admin  = "e0000000-0000-4000-8000-000000000003"
	patKen = "c0000000-0000-4000-8000-00000000000c" // patient of A
	patBob = "c0000000-0000-4000-8000-0000000000bb" // patient of B
)

// 2026-12-01 10:00 WIB (Tuesday).
var clock = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

// at returns the instant of local (WIB) 2026-12-<day> hh:mm.
func at(day, hh, mm int) time.Time {
	return time.Date(2026, 12, day, hh, mm, 0, 0, time.FixedZone("WIB", 7*3600)).UTC()
}

type env struct {
	svc   *service.Service
	store *appointmentstest.MemStore
	sched *appointmentstest.Schedule
	audit *audit.Memory
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st, sc, au := appointmentstest.NewMemStore(), appointmentstest.NewSchedule(), &audit.Memory{}
	st.AddFacility(facA, "Asia/Jakarta")
	st.AddFacility(facB, "Asia/Jakarta")
	st.AddDoctor(facA, docA, "dr. Anindya")
	st.AddDoctor(facA, docA2, "dr. Tiara")
	st.AddDoctor(facB, docB, "dr. Budi")
	st.AddPatient(facA, domain.PatientRef{ID: patKen, FullName: "Kenzo Pratama", MRN: "RM-000014", BirthDate: time.Date(2021, 3, 9, 0, 0, 0, 0, time.UTC), Sex: "M"})
	st.AddPatient(facB, domain.PatientRef{ID: patBob, FullName: "Bob", MRN: "RM-000001", BirthDate: time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC), Sex: "M"})
	st.AddUser(staff, "Rina (front desk)")
	svc := service.New(st, au, service.WithSchedule(sc), service.WithClock(func() time.Time { return clock }))
	return &env{svc: svc, store: st, sched: sc, audit: au}
}

func who(role, id string) authctx.Principal {
	return authctx.Principal{UserID: id, FacilityID: facA, Role: role}
}

func (e *env) create(t *testing.T, w authctx.Principal, in service.CreateInput) service.Result {
	t.Helper()
	r, err := e.svc.Create(t.Context(), w, in)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return r
}

func ken(doctor string, start time.Time, minutes int) service.CreateInput {
	return service.CreateInput{DoctorID: doctor, PatientID: patKen, StartsAt: start, Minutes: minutes, Reason: "Check-up"}
}

func fields(t *testing.T, err error) map[string]string {
	t.Helper()
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want ValidationError, got %v", err)
	}
	return ve.Fields
}

func TestCreateHappyPath(t *testing.T) {
	e := newEnv(t)
	r := e.create(t, who("staff", staff), ken(docA, at(2, 10, 0), 30))
	a := r.Appointment
	if a.Status != domain.StatusBooked || a.Source != domain.SourceStaff || a.Kind != domain.KindInPerson || a.VisitType != domain.VisitInPerson {
		t.Fatalf("defaults: %+v", a)
	}
	if a.Date != "2026-12-02" || a.Time != "10:00" || a.Room != "R1" || a.Doctor.FullName != "dr. Anindya" || a.Patient == nil || a.Patient.MRN != "RM-000014" {
		t.Fatalf("fields: %+v", a)
	}
	if len(a.BookingCode) != 7 || a.BookingCode[:3] != "AP-" {
		t.Fatalf("booking code %q", a.BookingCode)
	}
	if len(r.Warnings) != 0 || r.Warnings == nil {
		t.Fatalf("warnings: %#v", r.Warnings)
	}
	if got := e.audit.Actions(); !slices.Equal(got, []string{"appointment.create"}) {
		t.Fatalf("audit: %v", got)
	}
	if en := e.audit.Entries[0]; en.PatientID != patKen || en.Metadata["patient_id"] != patKen {
		t.Fatalf("audit entry: %+v", en)
	}
	d, err := e.svc.Get(t.Context(), who("staff", staff), a.ID)
	if err != nil || len(d.Events) != 1 || d.Events[0].Status != "booked" || d.Events[0].Actor == nil || d.Events[0].Actor.FullName != "Rina (front desk)" {
		t.Fatalf("detail: %+v %v", d, err)
	}
}

func TestCreateValidation(t *testing.T) {
	e := newEnv(t)
	tests := []struct {
		name  string
		in    service.CreateInput
		field string
		want  string
	}{
		{"no patient", service.CreateInput{DoctorID: docA, StartsAt: at(2, 10, 0), Minutes: 30}, "patient_id", "required"},
		{"no doctor for staff", service.CreateInput{PatientID: patKen, StartsAt: at(2, 10, 0), Minutes: 30}, "doctor_id", "required"},
		{"past", ken(docA, at(1, 9, 0), 30), "starts_at", "must not be in the past"},
		{"no start", service.CreateInput{DoctorID: docA, PatientID: patKen, Minutes: 30}, "starts_at", "required"},
		{"too short", ken(docA, at(2, 10, 0), 5), "minutes", "must be between 10 and 240"},
		{"too long", ken(docA, at(2, 10, 0), 241), "minutes", "must be between 10 and 240"},
		{"bad kind", service.CreateInput{DoctorID: docA, PatientID: patKen, StartsAt: at(2, 10, 0), Minutes: 30, Kind: "walkin"}, "kind", "must be one of inperson, new, open"},
		{"bad visit type", service.CreateInput{DoctorID: docA, PatientID: patKen, StartsAt: at(2, 10, 0), Minutes: 30, VisitType: "phone"}, "visit_type", "must be one of inperson, video"},
		{"open with patient", service.CreateInput{DoctorID: docA, PatientID: patKen, StartsAt: at(2, 10, 0), Minutes: 30, Kind: "open"}, "patient_id", "must be empty for an open block"},
		{"long reason", service.CreateInput{DoctorID: docA, PatientID: patKen, StartsAt: at(2, 10, 0), Minutes: 30, Reason: string(make([]rune, 201))}, "reason", "must be at most 200 characters"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := e.svc.Create(t.Context(), who("staff", staff), tt.in)
			if got := fields(t, err)[tt.field]; got == "" || (tt.want != "" && got != tt.want && tt.name != "long reason") {
				t.Fatalf("%s = %q", tt.field, got)
			}
		})
	}
	// "Now" itself (same minute) is allowed.
	if _, err := e.svc.Create(t.Context(), who("staff", staff), ken(docA, clock, 30)); err != nil {
		t.Fatalf("now: %v", err)
	}
}

func TestRolesOnCreate(t *testing.T) {
	e := newEnv(t)
	slot := 8
	for _, role := range []string{"admin", "nurse", "staff"} {
		if _, err := e.svc.Create(t.Context(), who(role, "u-"+role), ken(docA, at(3, slot, 0), 30)); err != nil {
			t.Errorf("%s: %v", role, err)
		}
		slot++
	}
	for _, role := range []string{"pharmacist", "finance", ""} {
		if _, err := e.svc.Create(t.Context(), who(role, "u"), ken(docA, at(4, 8, 0), 30)); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", role, err)
		}
	}
	if _, err := e.svc.Create(t.Context(), authctx.Principal{UserID: "x"}, ken(docA, at(4, 8, 0), 30)); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("no facility: %v", err)
	}
	// A doctor defaults to themself, and cannot book for a colleague.
	in := ken("", at(4, 9, 0), 30)
	if r, err := e.svc.Create(t.Context(), who("doctor", docA), in); err != nil || r.Appointment.Doctor.ID != docA {
		t.Fatalf("doctor default: %+v %v", r, err)
	}
	if _, err := e.svc.Create(t.Context(), who("doctor", docA), ken(docA2, at(4, 10, 0), 30)); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("doctor for colleague: %v", err)
	}
}

func TestFacilityIsolationOnCreate(t *testing.T) {
	e := newEnv(t)
	// A patient and a doctor of facility B are not found from facility A.
	_, err := e.svc.Create(t.Context(), who("staff", staff), service.CreateInput{DoctorID: docA, PatientID: patBob, StartsAt: at(2, 10, 0), Minutes: 30})
	if !errors.Is(err, domain.ErrPatientNotFound) {
		t.Fatalf("patient of B: %v", err)
	}
	_, err = e.svc.Create(t.Context(), who("staff", staff), ken(docB, at(2, 10, 0), 30))
	if !errors.Is(err, domain.ErrDoctorNotFound) {
		t.Fatalf("doctor of B: %v", err)
	}
	// Facility B's staff cannot see, move or cancel A's appointment, and counts/list do not leak.
	a := e.create(t, who("staff", staff), ken(docA, at(2, 10, 0), 30)).Appointment
	whoB := authctx.Principal{UserID: "u-b", FacilityID: facB, Role: "admin"}
	if _, err := e.svc.Get(t.Context(), whoB, a.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("get: %v", err)
	}
	if _, err := e.svc.Update(t.Context(), whoB, a.ID, service.UpdateInput{Note: ptr("x")}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("update: %v", err)
	}
	if err := e.svc.Cancel(t.Context(), whoB, a.ID, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("cancel: %v", err)
	}
	p, err := e.svc.List(t.Context(), whoB, service.ListQuery{From: "2026-12-01", To: "2026-12-31"})
	if err != nil || len(p.Appointments) != 0 {
		t.Errorf("list B: %v %v", p, err)
	}
	c, err := e.svc.Counts(t.Context(), whoB, "2026-12-01", "2026-12-31", "")
	if err != nil || len(c) != 0 {
		t.Errorf("counts B: %v %v", c, err)
	}
	if v, _ := e.svc.PatientVisits(t.Context(), facB, []string{patKen}); len(v) != 0 {
		t.Errorf("patient visits B: %v", v)
	}
}

func ptr[T any](v T) *T { return &v }

func TestOverlapRules(t *testing.T) {
	e := newEnv(t)
	first := e.create(t, who("staff", staff), ken(docA, at(2, 10, 0), 30)).Appointment // 10:00-10:30
	tests := []struct {
		name    string
		doctor  string
		start   time.Time
		minutes int
		taken   bool
	}{
		{"same time", docA, at(2, 10, 0), 30, true},
		{"starts inside", docA, at(2, 10, 15), 30, true},
		{"ends inside", docA, at(2, 9, 45), 30, true},
		{"contains", docA, at(2, 9, 0), 120, true},
		{"back to back after", docA, at(2, 10, 30), 30, false},
		{"back to back before", docA, at(2, 9, 30), 30, false},
		{"other doctor same time", docA2, at(2, 10, 0), 30, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := e.svc.Create(t.Context(), who("staff", staff), ken(tt.doctor, tt.start, tt.minutes))
			var st *domain.SlotTakenError
			if tt.taken {
				if !errors.As(err, &st) || st.ConflictID != first.ID || st.ConflictTime != "10:00" {
					t.Fatalf("want slot_taken(%s, 10:00), got %v", first.ID, err)
				}
			} else if err != nil {
				t.Fatalf("want ok, got %v", err)
			}
		})
	}
	// Cancelled and no-show visits free the slot; open blocks never block.
	if err := e.svc.Cancel(t.Context(), who("staff", staff), first.ID, "patient asked"); err != nil {
		t.Fatal(err)
	}
	e.create(t, who("staff", staff), ken(docA, at(2, 10, 0), 30))
	open := e.create(t, who("staff", staff), service.CreateInput{DoctorID: docA2, StartsAt: at(5, 9, 0), Minutes: 60, Kind: "open"}).Appointment
	if open.BookingCode != "" || open.Patient != nil {
		t.Fatalf("open block: %+v", open)
	}
	e.create(t, who("staff", staff), ken(docA2, at(5, 9, 0), 30))
}

func TestLeaveBlocksAndHoursWarn(t *testing.T) {
	e := newEnv(t)
	e.sched.AddLeave(facA, docA, "2026-12-07", "2026-12-26", "annual")
	_, err := e.svc.Create(t.Context(), who("staff", staff), ken(docA, at(7, 10, 0), 30))
	var l *domain.DoctorOnLeaveError
	if !errors.As(err, &l) || l.Until != "2026-12-26" || l.Type != "annual" {
		t.Fatalf("leave: %v", err)
	}
	// A visit that runs past midnight into a leave day is blocked too.
	_, err = e.svc.Create(t.Context(), who("staff", staff), ken(docA, at(6, 23, 50), 30))
	if !errors.As(err, &l) {
		t.Fatalf("leave on end day: %v", err)
	}
	// Another doctor is unaffected.
	e.create(t, who("staff", staff), ken(docA2, at(7, 10, 0), 30))
	// Outside working hours: created with a warning and no room.
	e.sched.Within = func(start time.Time, _ int) bool { return start.UTC().Hour() < 10 } // before 17:00 WIB
	r := e.create(t, who("staff", staff), ken(docA, at(2, 19, 0), 30))
	if !slices.Equal(r.Warnings, []string{"outside_working_hours"}) || r.Appointment.Room != "" {
		t.Fatalf("outside hours: %+v", r)
	}
	r = e.create(t, who("staff", staff), ken(docA, at(2, 9, 0), 30))
	if len(r.Warnings) != 0 || r.Appointment.Room != "R1" {
		t.Fatalf("inside hours: %+v", r)
	}
}

func TestMoveRules(t *testing.T) { // ports the cases of the web app's moveProblem
	e := newEnv(t)
	st := who("staff", staff)
	a := e.create(t, st, ken(docA, at(2, 10, 0), 30)).Appointment
	other := e.create(t, st, ken(docA2, at(3, 10, 0), 30)).Appointment
	e.create(t, st, service.CreateInput{DoctorID: docA, PatientID: patKen, StartsAt: at(4, 10, 0), Minutes: 30})
	e.sched.AddLeave(facA, docA2, "2026-12-08", "2026-12-09", "sick")

	t.Run("moves to a free time of the same doctor", func(t *testing.T) {
		r, err := e.svc.Update(t.Context(), st, a.ID, service.UpdateInput{StartsAt: ptr(at(2, 11, 0))})
		if err != nil || r.Appointment.Time != "11:00" || len(r.Warnings) != 0 {
			t.Fatalf("%+v %v", r, err)
		}
	})
	t.Run("overlapping itself is fine (shorter, shifted)", func(t *testing.T) {
		if _, err := e.svc.Update(t.Context(), st, a.ID, service.UpdateInput{StartsAt: ptr(at(2, 11, 10)), Minutes: ptr(10)}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("overlap with another visit blocks", func(t *testing.T) {
		_, err := e.svc.Update(t.Context(), st, a.ID, service.UpdateInput{StartsAt: ptr(at(4, 10, 10))})
		var s *domain.SlotTakenError
		if !errors.As(err, &s) || s.ConflictTime != "10:00" {
			t.Fatalf("%v", err)
		}
	})
	t.Run("other doctor, busy at that time", func(t *testing.T) {
		_, err := e.svc.Update(t.Context(), st, a.ID, service.UpdateInput{DoctorID: ptr(docA2), StartsAt: ptr(at(3, 10, 0))})
		if !errors.As(err, new(*domain.SlotTakenError)) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("other doctor, on leave", func(t *testing.T) {
		_, err := e.svc.Update(t.Context(), st, a.ID, service.UpdateInput{DoctorID: ptr(docA2), StartsAt: ptr(at(8, 10, 0))})
		var l *domain.DoctorOnLeaveError
		if !errors.As(err, &l) || l.Until != "2026-12-09" || l.Type != "sick" {
			t.Fatalf("%v", err)
		}
	})
	t.Run("target in the past", func(t *testing.T) {
		_, err := e.svc.Update(t.Context(), st, a.ID, service.UpdateInput{StartsAt: ptr(at(1, 9, 0))})
		if fields(t, err)["starts_at"] != "must not be in the past" {
			t.Fatalf("%v", err)
		}
	})
	t.Run("outside hours only warns", func(t *testing.T) {
		e.sched.Within = func(start time.Time, _ int) bool { return start.UTC().Hour() < 10 }
		defer func() { e.sched.Within = nil }()
		r, err := e.svc.Update(t.Context(), st, a.ID, service.UpdateInput{StartsAt: ptr(at(2, 20, 0))})
		if err != nil || !slices.Equal(r.Warnings, []string{"outside_working_hours"}) {
			t.Fatalf("%+v %v", r, err)
		}
	})
	t.Run("another doctor of the facility", func(t *testing.T) {
		r, err := e.svc.Update(t.Context(), st, a.ID, service.UpdateInput{DoctorID: ptr(docA2), StartsAt: ptr(at(2, 14, 0))})
		if err != nil || r.Appointment.Doctor.ID != docA2 || r.Appointment.Doctor.FullName != "dr. Tiara" {
			t.Fatalf("%+v %v", r, err)
		}
	})
	t.Run("doctor of another facility", func(t *testing.T) {
		_, err := e.svc.Update(t.Context(), st, a.ID, service.UpdateInput{DoctorID: ptr(docB)})
		if !errors.Is(err, domain.ErrDoctorNotFound) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("only booked can move", func(t *testing.T) {
		for _, status := range []string{"waiting", "in_room", "at_lab", "back_from_lab", "done", "no_show"} {
			e.store.SetStatus(other.ID, status, nil)
			_, err := e.svc.Update(t.Context(), st, other.ID, service.UpdateInput{StartsAt: ptr(at(6, 10, 0))})
			if !errors.Is(err, domain.ErrNotMovable) {
				t.Errorf("%s: %v", status, err)
			}
			// reason and note stay editable
			if _, err := e.svc.Update(t.Context(), st, other.ID, service.UpdateInput{Note: ptr("late note")}); err != nil {
				t.Errorf("%s note: %v", status, err)
			}
		}
	})
	t.Run("same values are not a move", func(t *testing.T) {
		e.store.SetStatus(other.ID, "in_room", nil)
		if _, err := e.svc.Update(t.Context(), st, other.ID, service.UpdateInput{StartsAt: &other.StartsAt, DoctorID: ptr(docA2)}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("audit", func(t *testing.T) {
		moves := 0
		for _, en := range e.audit.Entries {
			if en.Action == "appointment.move" {
				moves++
				for _, k := range []string{"from_doctor_id", "to_doctor_id", "from_starts_at", "to_starts_at"} {
					if _, ok := en.Metadata[k]; !ok {
						t.Errorf("move metadata lacks %s", k)
					}
				}
			}
		}
		if moves < 4 {
			t.Fatalf("move audit rows: %d (%v)", moves, e.audit.Actions())
		}
	})
}

func TestDoctorOwnVisitsOnly(t *testing.T) {
	e := newEnv(t)
	st := who("staff", staff)
	mine := e.create(t, st, ken(docA, at(2, 10, 0), 30)).Appointment
	theirs := e.create(t, st, ken(docA2, at(2, 10, 0), 30)).Appointment
	d := who("doctor", docA)

	p, err := e.svc.List(t.Context(), d, service.ListQuery{From: "2026-12-01", To: "2026-12-31"})
	if err != nil || len(p.Appointments) != 1 || p.Appointments[0].ID != mine.ID {
		t.Fatalf("doctor list: %+v %v", p, err)
	}
	// Asking for a colleague returns an empty page, not 403.
	p, err = e.svc.List(t.Context(), d, service.ListQuery{From: "2026-12-01", To: "2026-12-31", DoctorID: docA2})
	if err != nil || len(p.Appointments) != 0 {
		t.Fatalf("doctor list of colleague: %+v %v", p, err)
	}
	for _, role := range []string{"nurse", "staff", "admin"} {
		p, err := e.svc.List(t.Context(), who(role, "u-"+role), service.ListQuery{From: "2026-12-01", To: "2026-12-31"})
		if err != nil || len(p.Appointments) != 2 {
			t.Fatalf("%s list: %+v %v", role, p, err)
		}
	}
	c, err := e.svc.Counts(t.Context(), d, "2026-12-01", "2026-12-31", "")
	if err != nil || len(c) != 1 || c[0].Count != 1 {
		t.Fatalf("doctor counts: %v %v", c, err)
	}
	if c, _ = e.svc.Counts(t.Context(), d, "2026-12-01", "2026-12-31", docA2); len(c) != 0 {
		t.Fatalf("doctor counts of colleague: %v", c)
	}
	// Get, move, cancel of a colleague's visit: not found.
	if _, err := e.svc.Get(t.Context(), d, theirs.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("get: %v", err)
	}
	if _, err := e.svc.Update(t.Context(), d, theirs.ID, service.UpdateInput{Note: ptr("x")}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("update: %v", err)
	}
	if err := e.svc.Cancel(t.Context(), d, theirs.ID, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("cancel: %v", err)
	}
	// Own visit: fine, but a doctor cannot hand it to a colleague.
	if _, err := e.svc.Get(t.Context(), d, mine.ID); err != nil {
		t.Errorf("get own: %v", err)
	}
	if _, err := e.svc.Update(t.Context(), d, mine.ID, service.UpdateInput{DoctorID: ptr(docA2), StartsAt: ptr(at(2, 12, 0))}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("hand over: %v", err)
	}
	if _, err := e.svc.Update(t.Context(), d, mine.ID, service.UpdateInput{StartsAt: ptr(at(2, 12, 0))}); err != nil {
		t.Errorf("move own: %v", err)
	}
	if err := e.svc.Cancel(t.Context(), d, mine.ID, ""); err != nil {
		t.Errorf("cancel own: %v", err)
	}
}

func TestListFiltersRangeAndAudit(t *testing.T) {
	e := newEnv(t)
	st := who("staff", staff)
	for i := 0; i < 5; i++ {
		e.create(t, st, ken(docA, at(2, 8+i, 0), 30))
	}
	cancelled := e.create(t, st, ken(docA2, at(2, 8, 0), 30)).Appointment
	if err := e.svc.Cancel(t.Context(), st, cancelled.ID, ""); err != nil {
		t.Fatal(err)
	}
	e.create(t, st, service.CreateInput{DoctorID: docA2, StartsAt: at(2, 12, 0), Minutes: 30, Kind: "open"})

	tests := []struct {
		name string
		q    service.ListQuery
		want int
	}{
		{"all", service.ListQuery{From: "2026-12-02", To: "2026-12-02"}, 7},
		{"day before is empty", service.ListQuery{From: "2026-12-01", To: "2026-12-01"}, 0},
		{"doctor", service.ListQuery{From: "2026-12-02", To: "2026-12-02", DoctorID: docA}, 5},
		{"status", service.ListQuery{From: "2026-12-02", To: "2026-12-02", Statuses: []string{"cancelled"}}, 1},
		{"kind", service.ListQuery{From: "2026-12-02", To: "2026-12-02", Kinds: []string{"open"}}, 1},
		{"patient", service.ListQuery{From: "2026-12-02", To: "2026-12-02", PatientID: patKen}, 6},
		{"42 days inclusive range ok", service.ListQuery{From: "2026-12-01", To: "2027-01-12"}, 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := e.svc.List(t.Context(), st, tt.q)
			if err != nil || len(p.Appointments) != tt.want {
				t.Fatalf("got %d, %v", len(p.Appointments), err)
			}
		})
	}
	bad := []struct {
		name  string
		q     service.ListQuery
		field string
		want  string
	}{
		{"range too long", service.ListQuery{From: "2026-12-01", To: "2027-01-13"}, "to", "range must be 42 days or less"},
		{"to before from", service.ListQuery{From: "2026-12-05", To: "2026-12-01"}, "to", "must not be before from"},
		{"no dates", service.ListQuery{}, "from", ""},
		{"status", service.ListQuery{From: "2026-12-01", To: "2026-12-02", Statuses: []string{"in-room"}}, "status", ""},
		{"limit", service.ListQuery{From: "2026-12-01", To: "2026-12-02", Limit: 501}, "limit", ""},
	}
	for _, tt := range bad {
		t.Run(tt.name, func(t *testing.T) {
			_, err := e.svc.List(t.Context(), st, tt.q)
			got := fields(t, err)[tt.field]
			if got == "" || (tt.want != "" && got != tt.want) {
				t.Fatalf("%s = %q", tt.field, got)
			}
		})
	}
	// Pagination: ordered by start, cursor continues without gaps or repeats.
	var seen []string
	var cur *domain.Cursor
	for {
		p, err := e.svc.List(t.Context(), st, service.ListQuery{From: "2026-12-02", To: "2026-12-02", Limit: 3, Cursor: cur})
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range p.Appointments {
			seen = append(seen, a.ID)
		}
		if p.Next == nil {
			break
		}
		cur = p.Next
	}
	if len(seen) != 7 || len(slices.Compact(slices.Sorted(slices.Values(seen)))) != 7 {
		t.Fatalf("paged %d ids: %v", len(seen), seen)
	}
	// Audit: one row per list, filters only, no names.
	last := e.audit.Entries[len(e.audit.Entries)-1]
	if last.Action != "appointment.list" || last.Resource != "appointment" || last.PatientID != "" {
		t.Fatalf("list audit: %+v", last)
	}
	for _, v := range last.Metadata {
		if s, ok := v.(string); ok && (s == "Kenzo Pratama" || s == "dr. Anindya") {
			t.Fatalf("names in audit: %+v", last.Metadata)
		}
	}
}

func TestCounts(t *testing.T) {
	e := newEnv(t)
	st := who("staff", staff)
	e.create(t, st, ken(docA, at(2, 8, 0), 30))
	e.create(t, st, ken(docA, at(2, 9, 0), 30))
	e.create(t, st, ken(docA2, at(2, 9, 0), 30))
	e.create(t, st, ken(docA, at(3, 8, 0), 30))
	gone := e.create(t, st, ken(docA, at(3, 9, 0), 30)).Appointment
	e.create(t, st, service.CreateInput{DoctorID: docA, StartsAt: at(3, 10, 0), Minutes: 30, Kind: "open"})
	if err := e.svc.Cancel(t.Context(), st, gone.ID, ""); err != nil {
		t.Fatal(err)
	}
	// 23:30 WIB on the 3rd is a different UTC day: counts use the facility's local day.
	e.create(t, st, ken(docA, at(3, 23, 30), 30))
	got, err := e.svc.Counts(t.Context(), st, "2026-12-01", "2026-12-31", "")
	want := []domain.DayCount{{Date: "2026-12-02", Count: 3}, {Date: "2026-12-03", Count: 2}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("counts %v %v", got, err)
	}
	if got, _ = e.svc.Counts(t.Context(), st, "2026-12-01", "2026-12-31", docA2); !slices.Equal(got, []domain.DayCount{{Date: "2026-12-02", Count: 1}}) {
		t.Fatalf("doctor counts %v", got)
	}
	if _, err := e.svc.Counts(t.Context(), st, "2026-12-01", "2027-03-05", ""); fields(t, err)["to"] != "range must be 93 days or less" {
		t.Fatalf("range: %v", err)
	}
	if _, err := e.svc.Counts(t.Context(), st, "2026-12-01", "2027-03-04", ""); err != nil {
		t.Fatalf("93 days: %v", err)
	}
}

func TestCancel(t *testing.T) {
	e := newEnv(t)
	st := who("staff", staff)
	a := e.create(t, st, ken(docA, at(2, 10, 0), 30)).Appointment
	if err := e.svc.Cancel(t.Context(), st, a.ID, "patient is sick"); err != nil {
		t.Fatal(err)
	}
	d, _ := e.svc.Get(t.Context(), st, a.ID)
	if d.Appointment.Status != "cancelled" || len(d.Events) != 2 || d.Events[1].Status != "cancelled" {
		t.Fatalf("after cancel: %+v", d)
	}
	n := len(e.audit.Entries)
	if err := e.svc.Cancel(t.Context(), st, a.ID, ""); err != nil { // idempotent
		t.Fatalf("again: %v", err)
	}
	if len(e.audit.Entries) != n {
		t.Fatal("a no-op cancel must not write another audit row")
	}
	for _, status := range []string{"in_room", "at_lab", "back_from_lab", "done", "no_show"} {
		x := e.create(t, st, ken(docA2, at(6, 8, 0), 30)).Appointment
		e.store.SetStatus(x.ID, status, nil)
		if err := e.svc.Cancel(t.Context(), st, x.ID, ""); !errors.Is(err, domain.ErrNotCancellable) {
			t.Errorf("%s: %v", status, err)
		}
		e.store.SetStatus(x.ID, "cancelled", nil) // free the slot for the next round
	}
	w := e.create(t, st, ken(docA2, at(7, 8, 0), 30)).Appointment
	e.store.SetStatus(w.ID, "waiting", nil)
	if err := e.svc.Cancel(t.Context(), st, w.ID, ""); err != nil {
		t.Errorf("waiting is cancellable: %v", err)
	}
	if err := e.svc.Cancel(t.Context(), st, a.ID, string(make([]rune, 201))); fields(t, err)["reason"] == "" {
		t.Errorf("long reason: %v", err)
	}
	if got := e.audit.Actions(); !slices.Contains(got, "appointment.cancel") {
		t.Fatalf("audit: %v", got)
	}
	// The freed slot can be booked again.
	e.create(t, st, ken(docA, at(2, 10, 0), 30))
}

func TestAuditFailureFailsClosed(t *testing.T) {
	e := newEnv(t)
	e.audit.Err = errors.New("audit down")
	if _, err := e.svc.Create(t.Context(), who("staff", staff), ken(docA, at(2, 10, 0), 30)); err == nil {
		t.Fatal("create must fail when audit fails")
	}
	if _, err := e.svc.List(t.Context(), who("staff", staff), service.ListQuery{From: "2026-12-01", To: "2026-12-02"}); err == nil {
		t.Fatal("list must fail when audit fails")
	}
}

// Book is the entry point the patient app reuses: explicit facility and actor, a requested-patient snapshot, no role check.
func TestBookForPatientApp(t *testing.T) {
	e := newEnv(t)
	app := "f0000000-0000-4000-8000-0000000000f1"
	in := service.BookInput{
		FacilityID: facA, ActorID: app, ActorRole: "", DoctorID: docA, StartsAt: at(2, 10, 0), Minutes: 30, Source: domain.SourceBooking,
		Requested: &domain.RequestedPatient{FullName: "Salsabila Nur", BirthDate: "2024-07-14", Sex: "F", Phone: "+628123456789"},
	}
	r, err := e.svc.Book(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	a := r.Appointment
	if a.Patient != nil || a.RequestedPatient == nil || a.RequestedPatient.FullName != "Salsabila Nur" || a.BookedByUserID != app || a.Source != "booking" || a.BookingCode == "" {
		t.Fatalf("%+v", a)
	}
	// It takes the doctor's time like any other booking.
	if _, err := e.svc.Book(t.Context(), service.BookInput{FacilityID: facA, ActorID: app, DoctorID: docA, StartsAt: at(2, 10, 0), Minutes: 30,
		Source: domain.SourceBooking, Requested: in.Requested}); !errors.As(err, new(*domain.SlotTakenError)) {
		t.Fatalf("want slot taken: %v", err)
	}
	// Validation of the snapshot, and the facility must exist.
	bad := in
	bad.StartsAt = at(3, 10, 0)
	bad.Requested = &domain.RequestedPatient{FullName: "", BirthDate: "x", Sex: "?"}
	_, err = e.svc.Book(t.Context(), bad)
	f := fields(t, err)
	if f["requested_patient.full_name"] == "" || f["requested_patient.sex"] == "" || f["requested_patient.birth_date"] == "" {
		t.Fatalf("snapshot validation: %v", f)
	}
	if _, err := e.svc.Book(t.Context(), service.BookInput{}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("no facility: %v", err)
	}
	// Staff may not send a snapshot; both patient forms together are rejected.
	both := in
	both.PatientID = patKen
	if _, err := e.svc.Book(t.Context(), both); fields(t, err)["patient_id"] == "" {
		t.Fatalf("both: %v", err)
	}
	// The booker cancels their own booking, nobody else's.
	if err := e.svc.CancelAppointment(t.Context(), service.CancelInput{FacilityID: facA, ActorID: "someone-else", ID: a.ID, BookedBy: "someone-else"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other user: %v", err)
	}
	if err := e.svc.CancelAppointment(t.Context(), service.CancelInput{FacilityID: facA, ActorID: app, ID: a.ID, BookedBy: app}); err != nil {
		t.Fatalf("own booking: %v", err)
	}
}

func TestBookingCodesAreUniquePerFacility(t *testing.T) {
	e := newEnv(t)
	st := who("staff", staff)
	seen := map[string]bool{}
	for i := 0; i < 60; i++ {
		start := at(2, 8, 0).Add(time.Duration(i) * 10 * time.Minute)
		a := e.create(t, st, service.CreateInput{DoctorID: docA, PatientID: patKen, StartsAt: start, Minutes: 10}).Appointment
		if seen[a.BookingCode] {
			t.Fatalf("duplicate code %s", a.BookingCode)
		}
		seen[a.BookingCode] = true
	}
}

func TestPatientVisits(t *testing.T) {
	e := newEnv(t)
	st := who("staff", staff)
	future := e.create(t, st, ken(docA, at(9, 10, 0), 30)).Appointment
	e.create(t, st, ken(docA, at(20, 10, 0), 30))
	gone := e.create(t, st, ken(docA2, at(3, 10, 0), 30)).Appointment // earlier than the others, but cancelled
	if err := e.svc.Cancel(t.Context(), st, gone.ID, ""); err != nil {
		t.Fatal(err)
	}
	doneAt := time.Date(2026, 11, 10, 20, 30, 0, 0, time.UTC) // 03:30 WIB on 11 Nov: the local date is the 11th
	past := e.create(t, st, ken(docA2, at(2, 8, 0), 30)).Appointment
	e.store.SetStatus(past.ID, "done", &doneAt)

	got, err := e.svc.PatientVisits(t.Context(), facA, []string{patKen})
	if err != nil {
		t.Fatal(err)
	}
	v := got[patKen]
	if v.NextAppointmentAt == nil || !v.NextAppointmentAt.Equal(future.StartsAt) { // not the cancelled or the done one
		t.Fatalf("next: %+v", v)
	}
	if v.LastVisitDate != "2026-11-11" {
		t.Fatalf("last visit date %q", v.LastVisitDate)
	}
	if g, _ := e.svc.PatientVisits(t.Context(), facA, nil); len(g) != 0 {
		t.Fatalf("empty ids: %v", g)
	}
}
