package service_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/appointmentstest"
	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/appointments/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const patSal = "c0000000-0000-4000-8000-0000000000ab" // Salsabila Nur: registered at the front desk during check-in

// today books a visit for Kenzo on 2026-12-01 (the test clock's day) and returns its id.
func (e *env) today(t *testing.T, doctor string, hour int) string {
	t.Helper()
	e.store.AddUser(admin, "Admin")
	return e.create(t, who("staff", staff), ken(doctor, at(1, hour, 30), 30)).Appointment.ID
}

// waiting books a visit and checks it in.
func (e *env) waiting(t *testing.T, doctor string, hour int) string {
	t.Helper()
	id := e.today(t, doctor, hour)
	if _, err := e.svc.CheckIn(t.Context(), who("staff", staff), id, ""); err != nil {
		t.Fatalf("check-in: %v", err)
	}
	return id
}

func invalid(t *testing.T, err error, from, to string) {
	t.Helper()
	var inv *domain.InvalidTransitionError
	if !errors.As(err, &inv) || inv.From != from || inv.To != to {
		t.Fatalf("want invalid transition %s -> %s, got %v", from, to, err)
	}
}

func TestCheckIn(t *testing.T) {
	e := newEnv(t)
	id := e.today(t, docA, 11)
	a, err := e.svc.CheckIn(t.Context(), who("staff", staff), id, "")
	if err != nil || a.Status != domain.StatusWaiting || a.CheckedInAt == nil || !a.CheckedInAt.Equal(clock) || a.Date != "2026-12-01" {
		t.Fatalf("check-in: %+v %v", a, err)
	}
	last := e.audit.Entries[len(e.audit.Entries)-1]
	if last.Action != "visit.check_in" || last.ResourceID != id || last.PatientID != patKen || last.ActorID != staff || last.Metadata["patient_linked"] != false {
		t.Fatalf("audit: %+v", last)
	}
	// A second check-in is an invalid transition naming the current status.
	_, err = e.svc.CheckIn(t.Context(), who("nurse", nurse), id, "")
	invalid(t, err, "waiting", "waiting")
	// Done visits cannot be checked in either.
	e.store.SetStatus(id, domain.StatusDone, nil)
	_, err = e.svc.CheckIn(t.Context(), who("staff", staff), id, "")
	invalid(t, err, "done", "waiting")
}

func TestCheckInRolesAndOwnership(t *testing.T) {
	e := newEnv(t)
	own, other := e.today(t, docA, 11), e.today(t, docA2, 12)
	for _, role := range []string{"pharmacist", "finance", ""} {
		if _, err := e.svc.CheckIn(t.Context(), who(role, "u"), own, ""); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("role %q: %v", role, err)
		}
	}
	if _, err := e.svc.CheckIn(t.Context(), authctx.Principal{UserID: "x"}, own, ""); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("no facility: %v", err)
	}
	// A doctor checks in their own patient, but another doctor's visit is not found.
	if _, err := e.svc.CheckIn(t.Context(), who("doctor", docA), other, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("colleague visit: %v", err)
	}
	if _, err := e.svc.CheckIn(t.Context(), who("doctor", docA), own, ""); err != nil {
		t.Errorf("own visit: %v", err)
	}
	for _, role := range []string{"admin", "nurse", "staff"} {
		id := e.today(t, docA2, 13+slices.Index([]string{"admin", "nurse", "staff"}, role)) // distinct hours
		if _, err := e.svc.CheckIn(t.Context(), who(role, "u-"+role), id, ""); err != nil {
			t.Errorf("%s: %v", role, err)
		}
	}
}

func TestCheckInLinksPatientOfPatientAppBooking(t *testing.T) {
	e := newEnv(t)
	e.store.AddPatient(facA, domain.PatientRef{ID: patSal, FullName: "Salsabila Nur", MRN: "RM-000009",
		BirthDate: time.Date(2024, 7, 14, 0, 0, 0, 0, time.UTC), Sex: "F", Allergies: []string{"Penicillin"}})
	book := func(hour int) string {
		r, err := e.svc.Book(t.Context(), service.BookInput{FacilityID: facA, ActorID: "app-user", DoctorID: docA, StartsAt: at(1, hour, 0), Minutes: 30,
			Requested: &domain.RequestedPatient{FullName: "Salsabila Nur", BirthDate: "2024-07-14", Sex: "F"}, Source: domain.SourceBooking})
		if err != nil {
			t.Fatal(err)
		}
		return r.Appointment.ID
	}
	id := book(11)
	if _, err := e.svc.CheckIn(t.Context(), who("staff", staff), id, ""); !errors.Is(err, domain.ErrPatientRequired) {
		t.Fatalf("no patient: %v", err)
	}
	if _, err := e.svc.CheckIn(t.Context(), who("staff", staff), id, patBob); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Fatalf("patient of another facility: %v", err)
	}
	if v, _ := e.svc.ListVisits(t.Context(), who("staff", staff), service.VisitQuery{}); len(v) != 1 || v[0].Appointment.Status != domain.StatusBooked || v[0].Appointment.Patient != nil {
		t.Fatalf("failed attempts must change nothing: %+v", v)
	}
	a, err := e.svc.CheckIn(t.Context(), who("staff", staff), id, patSal)
	if err != nil || a.Status != domain.StatusWaiting || a.Patient == nil || a.Patient.ID != patSal {
		t.Fatalf("link: %+v %v", a, err)
	}
	if last := e.audit.Entries[len(e.audit.Entries)-1]; last.PatientID != patSal || last.Metadata["patient_linked"] != true {
		t.Fatalf("audit: %+v", last)
	}
	// A visit that already has a patient refuses a different one; the same one is fine.
	k := e.today(t, docA2, 14)
	if _, err := e.svc.CheckIn(t.Context(), who("staff", staff), k, patSal); fields(t, err)["patient_id"] == "" {
		t.Fatalf("other patient on a visit that has one: %v", err)
	}
	if _, err := e.svc.CheckIn(t.Context(), who("staff", staff), k, patKen); err != nil {
		t.Fatalf("same patient: %v", err)
	}
}

func TestCheckInDateWindow(t *testing.T) {
	e := newEnv(t)
	tests := []struct {
		name string
		day  int
		ok   bool
	}{
		{"today", 1, true}, {"tomorrow (one day early)", 2, true}, {"three days ahead", 4, false}, {"two days ahead", 3, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := e.create(t, who("staff", staff), ken(docA, at(tt.day, 17, 0), 30)).Appointment.ID
			_, err := e.svc.CheckIn(t.Context(), who("staff", staff), id, "")
			if tt.ok != (err == nil) {
				t.Fatalf("err = %v", err)
			}
			if !tt.ok && fields(t, err)["date"] != "appointment is not today" {
				t.Fatalf("fields: %v", err)
			}
		})
	}
	// One day after the appointment is still accepted (a late arrival after midnight); two days is not.
	id := e.create(t, who("staff", staff), ken(docA, at(1, 15, 0), 30)).Appointment.ID
	later := service.New(e.store, e.audit, service.WithClock(func() time.Time { return at(2, 9, 0) }))
	if _, err := later.CheckIn(t.Context(), who("staff", staff), id, ""); err != nil {
		t.Fatalf("a day late: %v", err)
	}
	id = e.create(t, who("staff", staff), ken(docA2, at(1, 15, 0), 30)).Appointment.ID
	muchLater := service.New(e.store, e.audit, service.WithClock(func() time.Time { return at(3, 9, 0) }))
	if _, err := muchLater.CheckIn(t.Context(), who("staff", staff), id, ""); fields(t, err)["date"] == "" {
		t.Fatalf("two days late: %v", err)
	}
	// An open block is not a visit.
	open := e.create(t, who("staff", staff), service.CreateInput{DoctorID: docA2, StartsAt: at(1, 17, 0), Minutes: 30, Kind: "open"}).Appointment.ID
	if _, err := e.svc.CheckIn(t.Context(), who("staff", staff), open, ""); fields(t, err)["kind"] == "" {
		t.Fatalf("open block: %v", err)
	}
}

func TestCallRolesAndOwnership(t *testing.T) {
	e := newEnv(t)
	own, other := e.waiting(t, docA, 11), e.waiting(t, docA2, 12)

	// Front desk cannot call; neither can anyone without a clinic role.
	for _, role := range []string{"staff", "pharmacist", ""} {
		if _, err := e.svc.Call(t.Context(), who(role, "u"), own); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("role %q: %v", role, err)
		}
	}
	// A doctor calling a colleague's patient gets 403 (not 404), and nothing changes.
	if _, err := e.svc.Call(t.Context(), who("doctor", docA), other); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("colleague visit: %v", err)
	}
	if v, _ := e.svc.ListVisits(t.Context(), who("admin", admin), service.VisitQuery{DoctorID: docA2}); v[0].Appointment.Status != domain.StatusWaiting {
		t.Fatalf("status changed: %+v", v[0].Appointment)
	}
	for _, c := range []struct {
		role, id string
		who      authctx.Principal
	}{{"doctor", own, who("doctor", docA)}, {"nurse", other, who("nurse", nurse)}} {
		if r, err := e.svc.Call(t.Context(), c.who, c.id); err != nil || r.Appointment.Status != domain.StatusInRoom {
			t.Errorf("%s: %+v %v", c.role, r, err)
		}
	}
	third := e.waiting(t, docA, 14)
	if _, err := e.svc.Call(t.Context(), who("admin", admin), third); err != nil {
		t.Errorf("admin: %v", err)
	}
}

func TestCallAnnouncementAndCallAgain(t *testing.T) {
	e := newEnv(t)
	e.store.AddPatient(facA, domain.PatientRef{ID: patSal, FullName: "Salsabila Nur", MRN: "RM-000009", Sex: "F"})
	e.store.AddDoctor(facA, docA, "dr. Anindya Prameswari, Sp.A")
	id := e.create(t, who("staff", staff), service.CreateInput{DoctorID: docA, PatientID: patSal, StartsAt: at(1, 11, 0), Minutes: 30}).Appointment.ID
	if _, err := e.svc.CheckIn(t.Context(), who("staff", staff), id, ""); err != nil {
		t.Fatal(err)
	}
	r, err := e.svc.Call(t.Context(), who("doctor", docA), id)
	if err != nil {
		t.Fatal(err)
	}
	a := r.Appointment
	if a.Status != domain.StatusInRoom || a.CallCount != 1 || a.CallSeq != 1 || a.CalledAt == nil || !a.CalledAt.Equal(clock) || a.InRoomAt == nil {
		t.Fatalf("called: %+v", a)
	}
	want := service.Announcement{
		Speech:    "Pasien atas nama Salsabila Nur, silakan masuk ke ruang praktik, dr. Anindya.",
		Screen:    "Silakan masuk ke ruang praktik, dr. Anindya",
		ShortName: "Salsabila N.", Repeat: 2,
	}
	if r.Announcement != want {
		t.Fatalf("announcement: %+v", r.Announcement)
	}
	// Call again: still in the room, only the counters move.
	again, err := e.svc.Call(t.Context(), who("nurse", nurse), id)
	if err != nil || again.Appointment.Status != domain.StatusInRoom || again.Appointment.CallCount != 2 || again.Appointment.CallSeq != 2 {
		t.Fatalf("call again: %+v %v", again, err)
	}
	// The admin's template and room are used on the next call.
	if _, err := e.svc.PutCallSettings(t.Context(), who("admin", admin), domain.CallSettings{
		SpeechTemplate: "{nama}, ke {ruang} bersama {dokter}", ScreenTemplate: "{ruang}: {nama}", Room: "ruang 2", Repeat: 3}); err != nil {
		t.Fatal(err)
	}
	custom, _ := e.svc.Call(t.Context(), who("admin", admin), id)
	if custom.Announcement.Speech != "Salsabila Nur, ke ruang 2 bersama dr. Anindya" || custom.Announcement.Screen != "ruang 2: Salsabila Nur" || custom.Announcement.Repeat != 3 {
		t.Fatalf("custom: %+v", custom.Announcement)
	}
	if got := e.audit.Actions(); !slices.Contains(got, "visit.call") || !slices.Contains(got, "queue.call_settings_update") {
		t.Fatalf("audit: %v", got)
	}
}

func TestCallFromEveryStatus(t *testing.T) {
	ok := map[string]bool{"waiting": true, "back_from_lab": true, "at_lab": true, "in_room": true}
	for _, status := range domain.Statuses {
		t.Run(status, func(t *testing.T) {
			e := newEnv(t)
			id := e.today(t, docA, 11)
			e.store.SetStatus(id, status, nil)
			r, err := e.svc.Call(t.Context(), who("doctor", docA), id)
			if ok[status] {
				if err != nil || r.Appointment.Status != domain.StatusInRoom {
					t.Fatalf("%s: %+v %v", status, r, err)
				}
				return
			}
			invalid(t, err, status, "in_room")
		})
	}
}

func TestCompleteRolesAndStatuses(t *testing.T) {
	e := newEnv(t)
	own, other := e.waiting(t, docA, 11), e.waiting(t, docA2, 12)
	for _, role := range []string{"nurse", "staff", "pharmacist"} {
		if _, err := e.svc.Complete(t.Context(), who(role, "u"), own); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("role %s: %v", role, err)
		}
	}
	if _, err := e.svc.Complete(t.Context(), who("doctor", docA), other); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("colleague visit: %v", err)
	}
	a, err := e.svc.Complete(t.Context(), who("doctor", docA), own)
	if err != nil || a.Status != domain.StatusDone || a.CompletedAt == nil || !a.CompletedAt.Equal(clock) {
		t.Fatalf("complete: %+v %v", a, err)
	}
	if a, err := e.svc.Complete(t.Context(), who("admin", admin), other); err != nil || a.Status != domain.StatusDone {
		t.Fatalf("admin: %+v %v", a, err)
	}
	_, err = e.svc.Complete(t.Context(), who("doctor", docA), own)
	invalid(t, err, "done", "done")

	okFrom := map[string]bool{"in_room": true, "waiting": true, "at_lab": true, "back_from_lab": true}
	for _, status := range domain.Statuses {
		e := newEnv(t)
		id := e.today(t, docA, 11)
		e.store.SetStatus(id, status, nil)
		_, err := e.svc.Complete(t.Context(), who("doctor", docA), id)
		if okFrom[status] != (err == nil) {
			t.Errorf("complete from %s: %v", status, err)
		}
		if !okFrom[status] {
			invalid(t, err, status, "done")
		}
	}
}

func TestBackFromLab(t *testing.T) {
	for _, status := range domain.Statuses {
		e := newEnv(t)
		id := e.today(t, docA, 11)
		e.store.SetStatus(id, status, nil)
		a, err := e.svc.BackFromLab(t.Context(), who("staff", staff), id)
		if status == domain.StatusAtLab {
			if err != nil || a.Status != domain.StatusBackFromLab {
				t.Errorf("at_lab: %+v %v", a, err)
			}
			continue
		}
		invalid(t, err, status, "back_from_lab")
	}
	e := newEnv(t)
	id := e.today(t, docA, 11)
	e.store.SetStatus(id, domain.StatusAtLab, nil)
	if _, err := e.svc.BackFromLab(t.Context(), who("pharmacist", "u"), id); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("pharmacist: %v", err)
	}
	if _, err := e.svc.BackFromLab(t.Context(), who("doctor", docA2), id); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other doctor: %v", err)
	}
	if _, err := e.svc.BackFromLab(t.Context(), who("nurse", nurse), id); err != nil {
		t.Errorf("nurse: %v", err)
	}
}

// TestSetStatusEveryPair walks all 64 pairs through the service and compares with the state machine.
func TestSetStatusEveryPair(t *testing.T) {
	for _, from := range domain.Statuses {
		for _, to := range domain.Statuses {
			t.Run(from+"_to_"+to, func(t *testing.T) {
				e := newEnv(t)
				id := e.today(t, docA, 11)
				e.store.SetStatus(id, from, nil)
				a, err := e.svc.SetStatus(t.Context(), who("admin", admin), id, to, "because")
				if domain.CanTransition(from, to) {
					if err != nil || a.Status != to {
						t.Fatalf("want ok: %+v %v", a, err)
					}
					return
				}
				invalid(t, err, from, to)
			})
		}
	}
}

func TestSetStatusRulesAndEffects(t *testing.T) {
	e := newEnv(t)
	id := e.today(t, docA, 11)
	for _, role := range []string{"nurse", "pharmacist", ""} {
		if _, err := e.svc.SetStatus(t.Context(), who(role, "u"), id, "no_show", ""); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("role %q: %v", role, err)
		}
	}
	if _, err := e.svc.SetStatus(t.Context(), who("doctor", docA2), id, "no_show", ""); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("colleague: %v", err)
	}
	if _, err := e.svc.SetStatus(t.Context(), who("staff", staff), id, "gone", ""); fields(t, err)["status"] == "" {
		t.Errorf("unknown status: %v", err)
	}
	if _, err := e.svc.SetStatus(t.Context(), who("staff", staff), id, "no_show", strings.Repeat("x", 201)); fields(t, err)["reason"] == "" {
		t.Errorf("long reason: %v", err)
	}
	// Undo a wrong check-in: waiting -> booked clears checked_in_at.
	if _, err := e.svc.CheckIn(t.Context(), who("staff", staff), id, ""); err != nil {
		t.Fatal(err)
	}
	a, err := e.svc.SetStatus(t.Context(), who("staff", staff), id, "booked", "wrong patient")
	if err != nil || a.Status != domain.StatusBooked || a.CheckedInAt != nil {
		t.Fatalf("undo: %+v %v", a, err)
	}
	a, err = e.svc.SetStatus(t.Context(), who("doctor", docA), id, "no_show", "Did not arrive by 11:00")
	if err != nil || a.Status != domain.StatusNoShow {
		t.Fatalf("no show: %+v %v", a, err)
	}
	last := e.audit.Entries[len(e.audit.Entries)-1]
	if last.Action != "visit.status" || last.Metadata["from_status"] != "booked" || last.Metadata["to_status"] != "no_show" {
		t.Fatalf("audit: %+v", last)
	}
	for k, v := range last.Metadata { // no free text in the audit row
		if s, ok := v.(string); ok && strings.Contains(s, "arrive") {
			t.Errorf("reason leaked into audit metadata %s=%q", k, s)
		}
	}
	// booked -> waiting through the generic endpoint needs a patient, like check-in.
	r, err := e.svc.Book(t.Context(), service.BookInput{FacilityID: facA, ActorID: "app", DoctorID: docA2, StartsAt: at(1, 13, 0), Minutes: 30, Source: domain.SourceBooking,
		Requested: &domain.RequestedPatient{FullName: "Salsabila Nur", BirthDate: "2024-07-14", Sex: "F"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SetStatus(t.Context(), who("staff", staff), r.Appointment.ID, "waiting", ""); !errors.Is(err, domain.ErrPatientRequired) {
		t.Fatalf("waiting without patient: %v", err)
	}
}

func TestListVisits(t *testing.T) {
	e := newEnv(t)
	w := e.waiting(t, docA, 12)    // waiting, 12:30
	lab := e.waiting(t, docA2, 13) // will be back from lab, later start but first in the list
	cancelled := e.today(t, docA, 14)
	_ = e.svc.Cancel(t.Context(), who("staff", staff), cancelled, "")
	booked := e.today(t, docA, 10) // booked, 10:30, earliest
	tomorrow := e.create(t, who("staff", staff), ken(docA, at(2, 9, 0), 30)).Appointment.ID
	open := e.create(t, who("staff", staff), service.CreateInput{DoctorID: docA, StartsAt: at(1, 16, 0), Minutes: 30, Kind: "open"}).Appointment.ID
	e.store.SetStatus(lab, domain.StatusBackFromLab, nil)

	e.store.AddPatient(facA, domain.PatientRef{ID: patKen, FullName: "Kenzo Pratama", MRN: "RM-000014", Sex: "M", Allergies: []string{"Penicillin", "Egg"}})
	ids := func(v []service.VisitView) []string {
		var out []string
		for _, x := range v {
			out = append(out, x.Appointment.ID)
		}
		return out
	}
	got, err := e.svc.ListVisits(t.Context(), who("nurse", nurse), service.VisitQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{lab, booked, w}; !slices.Equal(ids(got), want) {
		t.Fatalf("order (back_from_lab first, then by time; no cancelled, open or other days): %v want %v", ids(got), want)
	}
	if slices.Contains(ids(got), tomorrow) || slices.Contains(ids(got), open) {
		t.Fatal("tomorrow or open block listed")
	}
	if p := got[0].Appointment.Patient; p == nil || !slices.Equal(p.Allergies, []string{"Penicillin", "Egg"}) {
		t.Fatalf("allergies: %+v", p)
	}
	// wait_minutes: now minus check-in, nil before check-in.
	if got[1].WaitMinutes != nil {
		t.Errorf("booked visit wait: %v", *got[1].WaitMinutes)
	}
	if got[2].WaitMinutes == nil || *got[2].WaitMinutes != 0 {
		t.Errorf("waiting visit wait: %v", got[2].WaitMinutes)
	}
	// Another day, a status filter (cancelled is never returned), and the doctor scope.
	if v, _ := e.svc.ListVisits(t.Context(), who("nurse", nurse), service.VisitQuery{Date: "2026-12-02"}); !slices.Equal(ids(v), []string{tomorrow}) {
		t.Errorf("tomorrow: %v", ids(v))
	}
	if v, _ := e.svc.ListVisits(t.Context(), who("nurse", nurse), service.VisitQuery{Statuses: []string{"waiting"}}); !slices.Equal(ids(v), []string{w}) {
		t.Errorf("status filter: %v", ids(v))
	}
	if v, err := e.svc.ListVisits(t.Context(), who("nurse", nurse), service.VisitQuery{Statuses: []string{"cancelled"}}); err != nil || len(v) != 0 {
		t.Errorf("cancelled: %v %v", ids(v), err)
	}
	if v, _ := e.svc.ListVisits(t.Context(), who("doctor", docA2), service.VisitQuery{}); !slices.Equal(ids(v), []string{lab}) {
		t.Errorf("doctor sees own only: %v", ids(v))
	}
	if v, _ := e.svc.ListVisits(t.Context(), who("doctor", docA2), service.VisitQuery{DoctorID: docA}); len(v) != 0 {
		t.Errorf("doctor asking for a colleague: %v", ids(v))
	}
	if v, _ := e.svc.ListVisits(t.Context(), who("admin", admin), service.VisitQuery{DoctorID: docA2}); !slices.Equal(ids(v), []string{lab}) {
		t.Errorf("doctor filter: %v", ids(v))
	}
	for _, q := range []service.VisitQuery{{Date: "tomorrow"}, {Statuses: []string{"gone"}}, {Limit: 501}} {
		if _, err := e.svc.ListVisits(t.Context(), who("nurse", nurse), q); err == nil {
			t.Errorf("query %+v must be rejected", q)
		} else if f := fields(t, err); len(f) == 0 {
			t.Errorf("no fields for %+v", q)
		}
	}
	if _, err := e.svc.ListVisits(t.Context(), who("pharmacist", "u"), service.VisitQuery{}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("pharmacist: %v", err)
	}
	if !slices.Contains(e.audit.Actions(), "visit.list") {
		t.Errorf("audit: %v", e.audit.Actions())
	}
}

func TestListVisitsWaitMinutesAndExtras(t *testing.T) {
	e := newEnv(t)
	id := e.waiting(t, docA, 11) // checked in at the test clock
	kg := 11.8
	measured := clock.Add(-5 * time.Minute)
	svc := service.New(e.store, e.audit, service.WithClock(func() time.Time { return clock.Add(12 * time.Minute) }),
		service.WithVisitExtras(appointmentstest.Extras{ByID: map[string]domain.VisitExtra{
			id: {Vitals: domain.VisitVitals{Recorded: true, WeightKg: &kg, MeasuredAt: &measured, MeasuredBy: "Nurse Dewi"}, Labs: domain.VisitLabs{Pending: 1, Total: 2}},
		}}))
	v, err := svc.ListVisits(t.Context(), who("nurse", nurse), service.VisitQuery{})
	if err != nil || len(v) != 1 {
		t.Fatalf("%v %v", v, err)
	}
	if v[0].WaitMinutes == nil || *v[0].WaitMinutes != 12 || !v[0].Vitals.Recorded || *v[0].Vitals.WeightKg != 11.8 || v[0].Labs != (domain.VisitLabs{Pending: 1, Total: 2}) {
		t.Fatalf("view: %+v", v[0])
	}
	// After a call the wait stops at the call.
	if _, err := e.svc.Call(t.Context(), who("doctor", docA), id); err != nil {
		t.Fatal(err)
	}
	if v, _ = svc.ListVisits(t.Context(), who("nurse", nurse), service.VisitQuery{}); *v[0].WaitMinutes != 0 {
		t.Fatalf("wait after call: %d", *v[0].WaitMinutes)
	}
}

func TestBoard(t *testing.T) {
	e := newEnv(t)
	e.store.AddPatient(facA, domain.PatientRef{ID: patSal, FullName: "Salsabila Nur Aini", MRN: "RM-000009", Sex: "F"})
	e.store.AddDoctor(facA, docA, "dr. Anindya Prameswari, Sp.A")
	a := e.create(t, who("staff", staff), service.CreateInput{DoctorID: docA, PatientID: patSal, StartsAt: at(1, 11, 0), Minutes: 30, Reason: "Vaccination"}).Appointment.ID
	k := e.waiting(t, docA2, 12)
	lab := e.waiting(t, docA2, 14)
	e.store.SetStatus(lab, domain.StatusBackFromLab, nil)
	_ = e.today(t, docA, 16) // booked: not on the board
	if _, err := e.svc.CheckIn(t.Context(), who("staff", staff), a, ""); err != nil {
		t.Fatal(err)
	}
	b, err := e.svc.Board(t.Context(), who("staff", staff), "")
	if err != nil || b.Date != "2026-12-01" || b.NowCalling != nil || len(b.InRoom) != 0 {
		t.Fatalf("before any call: %+v %v", b, err)
	}
	if len(b.Waiting) != 3 || b.Waiting[0].ID != lab || b.Waiting[1].ID != a || b.Waiting[2].ID != k {
		t.Fatalf("waiting order: %+v", b.Waiting)
	}
	if b.Waiting[1].ShortName != "Salsabila N." || b.Waiting[1].DoctorName != "dr. Anindya" || b.Waiting[1].Time != "11:00" {
		t.Fatalf("entry: %+v", b.Waiting[1])
	}
	if _, err := e.svc.Call(t.Context(), who("doctor", docA2), k); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Call(t.Context(), who("doctor", docA), a); err != nil {
		t.Fatal(err)
	}
	b, _ = e.svc.Board(t.Context(), who("nurse", nurse), "")
	if b.NowCalling == nil || b.NowCalling.ID != a || b.NowCalling.CallSeq != 2 || b.NowCalling.Repeat != 2 || b.NowCalling.ShortName != "Salsabila N." ||
		b.NowCalling.Speech != "Pasien atas nama Salsabila N., silakan masuk ke ruang praktik, dr. Anindya." {
		t.Fatalf("now calling: %+v", b.NowCalling)
	}
	if len(b.InRoom) != 2 || len(b.Waiting) != 1 {
		t.Fatalf("lists: %+v", b)
	}
	// Call again moves the sequence even though nothing else changed.
	_, _ = e.svc.Call(t.Context(), who("doctor", docA2), k)
	if b, _ = e.svc.Board(t.Context(), who("nurse", nurse), ""); b.NowCalling.ID != k || b.NowCalling.CallSeq != 3 {
		t.Fatalf("call again: %+v", b.NowCalling)
	}
	// doctor_id filters; roles; other facility sees nothing.
	if b, _ = e.svc.Board(t.Context(), who("nurse", nurse), docA); len(b.InRoom) != 1 || b.InRoom[0].ID != a {
		t.Fatalf("doctor filter: %+v", b)
	}
	if _, err := e.svc.Board(t.Context(), who("pharmacist", "u"), ""); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("pharmacist: %v", err)
	}
	whoB := authctx.Principal{UserID: "u-b", FacilityID: facB, Role: "admin"}
	if b, err = e.svc.Board(t.Context(), whoB, ""); err != nil || b.NowCalling != nil || len(b.Waiting)+len(b.InRoom) != 0 {
		t.Fatalf("facility B: %+v %v", b, err)
	}
}

func TestCallSettingsValidationAndRoles(t *testing.T) {
	e := newEnv(t)
	got, err := e.svc.GetCallSettings(t.Context(), who("staff", staff))
	if err != nil || got != domain.DefaultCallSettings() {
		t.Fatalf("defaults: %+v %v", got, err)
	}
	ok := domain.CallSettings{SpeechTemplate: "Pasien {nama}, ke {ruang}, {dokter}", ScreenTemplate: "Ke {ruang}", Room: "ruang 1", Repeat: 1}
	for _, role := range []string{"doctor", "nurse", "staff", "pharmacist", ""} {
		if _, err := e.svc.PutCallSettings(t.Context(), who(role, "u"), ok); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("role %q may not change settings: %v", role, err)
		}
	}
	if _, err := e.svc.GetCallSettings(t.Context(), who("pharmacist", "u")); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("get as pharmacist: %v", err)
	}
	tests := []struct {
		name  string
		mod   func(*domain.CallSettings)
		field string
		want  string
	}{
		{"unknown variable", func(c *domain.CallSettings) { c.SpeechTemplate = "Pasien {pasien}" }, "speech_template", "unknown variable {pasien}; allowed: {nama}, {dokter}, {ruang}"},
		{"unknown in screen", func(c *domain.CallSettings) { c.ScreenTemplate = "{x}" }, "screen_template", "unknown variable {x}; allowed: {nama}, {dokter}, {ruang}"},
		{"empty speech", func(c *domain.CallSettings) { c.SpeechTemplate = " " }, "speech_template", ""},
		{"too long", func(c *domain.CallSettings) { c.ScreenTemplate = strings.Repeat("a", 301) }, "screen_template", ""},
		{"repeat 0", func(c *domain.CallSettings) { c.Repeat = 0 }, "repeat", "must be 1 to 5"},
		{"repeat 6", func(c *domain.CallSettings) { c.Repeat = 6 }, "repeat", "must be 1 to 5"},
		{"no room", func(c *domain.CallSettings) { c.Room = "" }, "room", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := ok
			tt.mod(&c)
			_, err := e.svc.PutCallSettings(t.Context(), who("admin", admin), c)
			f := fields(t, err)
			if f[tt.field] == "" || (tt.want != "" && f[tt.field] != tt.want) {
				t.Fatalf("fields: %v", f)
			}
		})
	}
	if _, err := e.svc.PutCallSettings(t.Context(), who("admin", admin), ok); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.svc.GetCallSettings(t.Context(), who("nurse", nurse)); got != ok {
		t.Fatalf("saved: %+v", got)
	}
	// Per facility: B still has the defaults.
	whoB := authctx.Principal{UserID: "u-b", FacilityID: facB, Role: "admin"}
	if got, _ := e.svc.GetCallSettings(t.Context(), whoB); got != domain.DefaultCallSettings() {
		t.Fatalf("facility B: %+v", got)
	}
}

func TestFacilityIsolationOnEveryVisitEndpoint(t *testing.T) {
	e := newEnv(t)
	id := e.waiting(t, docA, 11)
	whoB := func(role string) authctx.Principal {
		return authctx.Principal{UserID: "u-b", FacilityID: facB, Role: role}
	}
	calls := map[string]func() error{
		"check-in":      func() error { _, err := e.svc.CheckIn(t.Context(), whoB("admin"), id, patBob); return err },
		"call":          func() error { _, err := e.svc.Call(t.Context(), whoB("admin"), id); return err },
		"back-from-lab": func() error { _, err := e.svc.BackFromLab(t.Context(), whoB("admin"), id); return err },
		"complete":      func() error { _, err := e.svc.Complete(t.Context(), whoB("admin"), id); return err },
		"status":        func() error { _, err := e.svc.SetStatus(t.Context(), whoB("admin"), id, "cancelled", ""); return err },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s from facility B: %v", name, err)
		}
	}
	if v, err := e.svc.ListVisits(t.Context(), whoB("admin"), service.VisitQuery{}); err != nil || len(v) != 0 {
		t.Errorf("list from B: %v %v", v, err)
	}
	if v, _ := e.svc.ListVisits(t.Context(), who("admin", admin), service.VisitQuery{}); len(v) != 1 || v[0].Appointment.Status != domain.StatusWaiting {
		t.Errorf("A's visit must be untouched: %+v", v)
	}
}

func TestAuditOfEveryTransition(t *testing.T) {
	e := newEnv(t)
	id := e.today(t, docA, 11)
	steps := []struct {
		action string
		do     func() error
	}{
		{"visit.check_in", func() error { _, err := e.svc.CheckIn(t.Context(), who("staff", staff), id, ""); return err }},
		{"visit.call", func() error { _, err := e.svc.Call(t.Context(), who("doctor", docA), id); return err }},
		{"visit.status", func() error {
			_, err := e.svc.SetStatus(t.Context(), who("admin", admin), id, "at_lab", "")
			return err
		}},
		{"visit.back_from_lab", func() error { _, err := e.svc.BackFromLab(t.Context(), who("nurse", nurse), id); return err }},
		{"visit.complete", func() error { _, err := e.svc.Complete(t.Context(), who("doctor", docA), id); return err }},
	}
	for _, s := range steps {
		before := len(e.audit.Entries)
		if err := s.do(); err != nil {
			t.Fatalf("%s: %v", s.action, err)
		}
		if len(e.audit.Entries) != before+1 {
			t.Fatalf("%s wrote %d audit rows", s.action, len(e.audit.Entries)-before)
		}
		en := e.audit.Entries[before]
		if en.Action != s.action || en.ResourceID != id || en.PatientID != patKen || en.FacilityID != facA {
			t.Errorf("%s: %+v", s.action, en)
		}
	}
	// Audit is fail-closed: a recorder error fails the request (the change itself is already stored).
	e2 := newEnv(t)
	id2 := e2.today(t, docA, 11)
	e2.audit.Err = errors.New("audit down")
	if _, err := e2.svc.CheckIn(t.Context(), who("staff", staff), id2, ""); err == nil {
		t.Fatal("audit failure must surface")
	}
}

func TestConcurrentCheckInAndCall(t *testing.T) {
	e := newEnv(t)
	id := e.today(t, docA, 11)
	const n = 10
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.svc.CheckIn(t.Context(), who("staff", staff), id, "")
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		var inv *domain.InvalidTransitionError
		switch {
		case err == nil:
			won++
		case errors.As(err, &inv):
		default:
			t.Errorf("unexpected: %v", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d check-ins won", won)
	}
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.svc.Call(t.Context(), who("doctor", docA), id)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Errorf("call: %v", err)
		}
	}
	d, _ := e.svc.Get(t.Context(), who("admin", admin), id)
	if d.Appointment.Status != domain.StatusInRoom || d.Appointment.CallCount != n || d.Appointment.CallSeq != n {
		t.Fatalf("after %d calls: %s", n, fmt.Sprintf("%+v", d.Appointment))
	}
}
