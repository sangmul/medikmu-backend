package service_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/appointmentstest"
	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/appointments/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	profA   = "11111111-1111-4111-8111-111111111111" // the public id of doctor Anindya
	profNoV = "22222222-2222-4222-8222-222222222222" // a doctor without video
	userP   = "f0000000-0000-4000-8000-0000000000f1" // patient app account
	userQ   = "f0000000-0000-4000-8000-0000000000f2" // another account
	memSal  = "aa000000-0000-4000-8000-000000000001" // Salsabila, child of userP
	memIbu  = "aa000000-0000-4000-8000-000000000002" // Ibu Retno, of userP
	memBob  = "aa000000-0000-4000-8000-000000000003" // of userQ
)

type fakeDir struct {
	e      *bookEnv
	closed map[string]bool // civil dates without slots
}

func (d *fakeDir) doc(profile string) (domain.BookableDoctor, error) {
	switch profile {
	case profA:
		return d.docFor(docA, "dr. Anindya Prameswari, Sp.A", profA, 150000, 120000), nil
	case profNoV:
		return d.docFor(docA2, "dr. Tiara", profNoV, 100000, 0), nil
	}
	return domain.BookableDoctor{}, domain.ErrDoctorNotFound
}

func (d *fakeDir) docFor(user, name, profile string, fee, video int64) domain.BookableDoctor {
	return domain.BookableDoctor{ProfileID: profile, UserID: user, FacilityID: facA, Name: name, Specialty: "pediatrics", SpecialtyLabel: "Dokter Anak", SlotMinutes: 30,
		FeeInPerson: fee, FeeVideo: video, Facility: domain.FacilityInfo{ID: facA, Name: "Klinik Sehat Bersama", Address: "Kemang", Phone: "+62217123456", Timezone: "Asia/Jakarta"},
		Reasons: []domain.Reason{{Code: "vaccination", Label: "Imunisasi"}, {Code: "checkup", Label: "Pemeriksaan rutin"}, {Code: "sick", Label: "Sakit"}}}
}

func (d *fakeDir) ByProfile(_ context.Context, id string) (domain.BookableDoctor, error) {
	return d.doc(id)
}
func (d *fakeDir) ByUser(_ context.Context, _, user string) (domain.BookableDoctor, error) {
	switch user {
	case docA:
		return d.doc(profA)
	case docA2:
		return d.doc(profNoV)
	}
	return domain.BookableDoctor{}, domain.ErrDoctorNotFound
}

// Slots: 09:00 to 11:30 WIB every 30 minutes on days that are not closed; past ones are omitted; a slot the store has
// already taken is unavailable.
func (d *fakeDir) Slots(ctx context.Context, facilityID, user, from, to string) ([]domain.OpenSlot, error) {
	wib := time.FixedZone("WIB", 7*3600)
	start, _ := time.ParseInLocation(time.DateOnly, from, wib)
	end, _ := time.ParseInLocation(time.DateOnly, to, wib)
	var out []domain.OpenSlot
	for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
		if d.closed[day.Format(time.DateOnly)] {
			continue
		}
		for m := 9 * 60; m < 12*60; m += 30 {
			t := day.Add(time.Duration(m) * time.Minute).UTC()
			if t.Before(d.e.now()) {
				continue
			}
			busy, _ := d.e.svc.Busy(ctx, facilityID, user, t, t.Add(30*time.Minute))
			out = append(out, domain.OpenSlot{StartsAt: t, Available: len(busy) == 0})
		}
	}
	return out, nil
}

type fakeFamily struct{}

func (fakeFamily) Member(_ context.Context, userID, id string) (domain.FamilyMember, error) {
	members := map[string]struct {
		owner string
		m     domain.FamilyMember
	}{
		memSal: {userP, domain.FamilyMember{ID: memSal, FullName: "Salsabila Nur", BirthDate: "2024-07-14", Sex: "F"}},
		memIbu: {userP, domain.FamilyMember{ID: memIbu, FullName: "Retno Wulandari", BirthDate: "1990-02-01", Sex: "F"}},
		memBob: {userQ, domain.FamilyMember{ID: memBob, FullName: "Bob", BirthDate: "1990-01-01", Sex: "M"}},
	}
	if x, ok := members[id]; ok && x.owner == userID {
		return x.m, nil
	}
	return domain.FamilyMember{}, domain.ErrFamilyMemberNotFound
}

type bookEnv struct {
	svc   *service.Service
	store *appointmentstest.MemStore
	audit *audit.Memory
	dir   *fakeDir
	mu    sync.Mutex
	clk   time.Time
}

func (e *bookEnv) now() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.clk
}

func (e *bookEnv) setNow(t time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.clk = t
}

func newBookEnv(t *testing.T) *bookEnv {
	t.Helper()
	st, au := appointmentstest.NewMemStore(), &audit.Memory{}
	st.AddFacility(facA, "Asia/Jakarta")
	st.AddDoctor(facA, docA, "dr. Anindya Prameswari, Sp.A")
	st.AddDoctor(facA, docA2, "dr. Tiara")
	e := &bookEnv{store: st, audit: au, clk: clock}
	e.dir = &fakeDir{e: e, closed: map[string]bool{}}
	e.svc = service.New(st, au, service.WithClock(e.now), service.WithDirectory(e.dir), service.WithFamily(fakeFamily{}))
	return e
}

func patient(id string) authctx.Principal { return authctx.Principal{UserID: id} }

func req(day, hh, mm int) service.BookingInput {
	return service.BookingInput{DoctorID: profA, FamilyMemberID: memSal, VisitType: "in_person", StartsAt: at(day, hh, mm).Format(time.RFC3339), ReasonCode: "vaccination", ReasonNote: "MR dose 2"}
}

func (e *bookEnv) book(t *testing.T, who authctx.Principal, in service.BookingInput) service.BookingView {
	t.Helper()
	v, err := e.svc.CreateBooking(t.Context(), who, in)
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	return v
}

func TestCreateBookingHappyPath(t *testing.T) {
	e := newBookEnv(t)
	v := e.book(t, patient(userP), req(2, 9, 0))
	a := v.Appointment
	if v.Status != "confirmed" || !strings.HasPrefix(a.BookingCode, "AP-") || a.Source != "booking" || a.BookedByUserID != userP || a.Minutes != 30 ||
		a.VisitType != domain.VisitInPerson || a.ReasonCode != "vaccination" || a.Reason != "Imunisasi" || a.ReasonNote != "MR dose 2" || a.FeeAmount == nil || *a.FeeAmount != 150000 {
		t.Fatalf("booking: %+v", a)
	}
	if a.Patient != nil || a.RequestedPatient == nil || a.RequestedPatient.FullName != "Salsabila Nur" || a.FamilyMemberID != memSal {
		t.Errorf("a booking has no patients row yet, only the snapshot: %+v", a)
	}
	if v.Doctor.ProfileID != profA || v.Doctor.Facility.Phone != "+62217123456" || v.Doctor.Facility.Timezone != "Asia/Jakarta" {
		t.Errorf("doctor: %+v", v.Doctor)
	}
	// Check-in opens at the start of the visit's local day (00:00 WIB on the 2nd = 17:00 UTC on the 1st).
	if want := time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC); !v.OpensAt.Equal(want) || v.CheckInOpen {
		t.Errorf("check-in: opens %v open=%v", v.OpensAt, v.CheckInOpen)
	}
	if !v.CanCancel || v.QRPayload != "medikmu:checkin:"+a.BookingCode+":"+a.ID[:8] {
		t.Errorf("cancel/qr: %v %q", v.CanCancel, v.QRPayload)
	}
	rows := e.audit.Entries
	if len(rows) != 1 || rows[0].Action != "appointment.create" || rows[0].ActorID != userP || rows[0].FacilityID != facA {
		t.Fatalf("audit: %+v", rows)
	}
	if raw := fmt.Sprint(rows[0].Metadata); strings.Contains(raw, "MR dose") || strings.Contains(raw, "Salsabila") || strings.Contains(raw, "Imunisasi") {
		t.Errorf("audit holds content: %s", raw)
	}
	// A video booking carries the video fee.
	vv := e.book(t, patient(userP), service.BookingInput{DoctorID: profA, FamilyMemberID: memIbu, VisitType: "video", StartsAt: at(2, 10, 0).Format(time.RFC3339), ReasonCode: "other"})
	if *vv.Appointment.FeeAmount != 120000 || vv.Appointment.VisitType != domain.VisitVideo || vv.Appointment.Reason != "Lainnya" {
		t.Errorf("video: %+v", vv.Appointment)
	}
}

func TestCreateBookingValidationAndRules(t *testing.T) {
	e := newBookEnv(t)
	me := patient(userP)
	fieldsOf := func(in service.BookingInput) map[string]string {
		_, err := e.svc.CreateBooking(t.Context(), me, in)
		var ve *domain.ValidationError
		if !errors.As(err, &ve) {
			t.Fatalf("want validation error: %v", err)
		}
		return ve.Fields
	}
	bad := service.BookingInput{DoctorID: "x", FamilyMemberID: "y", VisitType: "phone", StartsAt: "tomorrow", ReasonNote: strings.Repeat("a", 301)}
	f := fieldsOf(bad)
	for _, k := range []string{"doctor_id", "family_member_id", "visit_type", "starts_at", "reason_note", "reason_code"} {
		if f[k] == "" {
			t.Errorf("missing %s: %v", k, f)
		}
	}
	in := req(2, 9, 0)
	in.ReasonCode = "teleportation"
	if f := fieldsOf(in); f["reason_code"] == "" {
		t.Errorf("unknown reason: %v", f)
	}
	in = req(2, 9, 0)
	in.ReasonNote = "line\x00break"
	if f := fieldsOf(in); f["reason_note"] == "" {
		t.Errorf("control characters: %v", f)
	}

	cases := []struct {
		name string
		mod  func(*service.BookingInput)
		want error
	}{
		{"unknown doctor", func(i *service.BookingInput) { i.DoctorID = "33333333-3333-4333-8333-333333333333" }, domain.ErrDoctorNotFound},
		{"someone else's family member", func(i *service.BookingInput) { i.FamilyMemberID = memBob }, domain.ErrFamilyMemberNotFound},
		{"video without a fee", func(i *service.BookingInput) { i.DoctorID, i.VisitType = profNoV, "video" }, domain.ErrVisitTypeUnsupported},
		{"in the past", func(i *service.BookingInput) { i.StartsAt = clock.Add(-time.Hour).Format(time.RFC3339) }, domain.ErrBookingInPast},
		{"too far", func(i *service.BookingInput) { i.StartsAt = clock.AddDate(0, 0, 61).Format(time.RFC3339) }, domain.ErrBookingTooFar},
		{"not on the grid", func(i *service.BookingInput) { i.StartsAt = at(2, 9, 15).Format(time.RFC3339) }, domain.ErrSlotUnavailable},
		{"outside hours", func(i *service.BookingInput) { i.StartsAt = at(2, 7, 0).Format(time.RFC3339) }, domain.ErrSlotUnavailable},
	}
	for _, c := range cases {
		in := req(2, 9, 0)
		c.mod(&in)
		if _, err := e.svc.CreateBooking(t.Context(), me, in); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	e.dir.closed["2026-12-03"] = true
	if _, err := e.svc.CreateBooking(t.Context(), me, req(3, 9, 0)); !errors.Is(err, domain.ErrSlotUnavailable) {
		t.Errorf("day on leave: %v", err)
	}
	if n := len(e.audit.Entries); n != 0 {
		t.Errorf("a refused booking writes no audit row: %d", n)
	}
	// Roles: staff with an active facility and anonymous callers are not patients.
	if _, err := e.svc.CreateBooking(t.Context(), authctx.Principal{UserID: userP, FacilityID: facA, Role: "doctor"}, req(2, 9, 0)); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff context: %v", err)
	}
	if _, err := e.svc.CreateBooking(t.Context(), authctx.Principal{}, req(2, 9, 0)); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("anonymous: %v", err)
	}
}

func TestSlotTakenAndDuplicate(t *testing.T) {
	e := newBookEnv(t)
	e.book(t, patient(userP), req(2, 9, 0))
	// Another account wants the same slot: the grid already shows it as taken.
	other := req(2, 9, 0)
	other.FamilyMemberID = memBob
	if _, err := e.svc.CreateBooking(t.Context(), patient(userQ), other); !errors.As(err, new(*domain.SlotTakenError)) {
		t.Errorf("slot taken: %v", err)
	}
	// The same member and doctor within two hours is a duplicate; later that day, or another member, is fine.
	if _, err := e.svc.CreateBooking(t.Context(), patient(userP), req(2, 10, 30)); !errors.Is(err, domain.ErrDuplicateBooking) {
		t.Errorf("duplicate: %v", err)
	}
	if _, err := e.svc.CreateBooking(t.Context(), patient(userP), req(2, 11, 30)); err != nil {
		t.Errorf("two hours apart: %v", err)
	}
	second := req(2, 10, 0)
	second.FamilyMemberID = memIbu
	if _, err := e.svc.CreateBooking(t.Context(), patient(userP), second); err != nil {
		t.Errorf("another member: %v", err)
	}
}

func TestFiftyParallelBookingsOfOneSlotCreateOne(t *testing.T) {
	e := newBookEnv(t)
	var ok, taken, other atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.svc.CreateBooking(context.Background(), patient(userP), req(2, 9, 0))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.As(err, new(*domain.SlotTakenError)), errors.Is(err, domain.ErrDuplicateBooking):
				taken.Add(1)
			default:
				other.Add(1)
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || taken.Load() != 49 {
		t.Errorf("created %d, refused %d", ok.Load(), taken.Load())
	}
}

func TestDailyLimit(t *testing.T) {
	e := newBookEnv(t)
	for day := 2; day < 2+domain.MaxBookingsPerDay; day++ {
		d := time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC)
		in := service.BookingInput{DoctorID: profA, FamilyMemberID: memSal, VisitType: "in_person", StartsAt: at(1, 9, 0).AddDate(0, 0, day-1).Format(time.RFC3339), ReasonCode: "sick"}
		if _, err := e.svc.CreateBooking(t.Context(), patient(userP), in); err != nil {
			t.Fatalf("booking %d (%s): %v", day, d.Format(time.DateOnly), err)
		}
	}
	extra := service.BookingInput{DoctorID: profA, FamilyMemberID: memIbu, VisitType: "in_person", StartsAt: at(1, 10, 0).AddDate(0, 0, 1).Format(time.RFC3339), ReasonCode: "sick"}
	if _, err := e.svc.CreateBooking(t.Context(), patient(userP), extra); !errors.Is(err, domain.ErrRateLimited) {
		t.Errorf("31st booking: %v", err)
	}
	if _, err := e.svc.CreateBooking(t.Context(), patient(userQ), func() service.BookingInput { x := extra; x.FamilyMemberID = memBob; return x }()); err != nil {
		t.Errorf("the limit is per account: %v", err)
	}
	e.setNow(clock.Add(25 * time.Hour))
	extra.StartsAt = at(3, 10, 0).Format(time.RFC3339)
	if _, err := e.svc.CreateBooking(t.Context(), patient(userP), extra); errors.Is(err, domain.ErrRateLimited) {
		t.Errorf("the limit covers a rolling day: %v", err)
	}
}

func TestOwnershipOfEveryEndpoint(t *testing.T) {
	e := newBookEnv(t)
	v := e.book(t, patient(userP), req(2, 9, 0))
	id := v.Appointment.ID
	stranger := patient(userQ)
	if _, err := e.svc.GetBooking(t.Context(), stranger, id); !errors.Is(err, domain.ErrBookingNotFound) {
		t.Errorf("read: %v", err)
	}
	if _, err := e.svc.CancelBooking(t.Context(), stranger, id, ""); !errors.Is(err, domain.ErrBookingNotFound) {
		t.Errorf("cancel: %v", err)
	}
	if _, err := e.svc.CheckInBooking(t.Context(), stranger, id, "app"); !errors.Is(err, domain.ErrBookingNotFound) {
		t.Errorf("check in: %v", err)
	}
	if _, err := e.svc.BookingQueue(t.Context(), stranger, id); !errors.Is(err, domain.ErrBookingNotFound) {
		t.Errorf("queue: %v", err)
	}
	if _, err := e.svc.GetBooking(t.Context(), patient(userP), "not-a-uuid"); !errors.Is(err, domain.ErrBookingNotFound) {
		t.Errorf("bad id: %v", err)
	}
	if p, err := e.svc.ListBookings(t.Context(), stranger, service.BookingQuery{}); err != nil || len(p.Bookings) != 0 {
		t.Errorf("list: %v %v", p, err)
	}
	if got, err := e.svc.GetBooking(t.Context(), patient(userP), id); err != nil || got.Appointment.ID != id {
		t.Errorf("owner: %v", err)
	}
	if e.store != nil && len(e.audit.Entries) != 1 {
		t.Errorf("reads by the owner are not audited, and failed attempts write nothing: %d", len(e.audit.Entries))
	}
}

func TestCancelBooking(t *testing.T) {
	e := newBookEnv(t)
	me := patient(userP)
	v := e.book(t, me, req(2, 9, 0))
	if _, err := e.svc.CancelBooking(t.Context(), me, v.Appointment.ID, strings.Repeat("x", 201)); err == nil {
		t.Error("reason over 200")
	}
	c, err := e.svc.CancelBooking(t.Context(), me, v.Appointment.ID, "Anak sudah sembuh")
	if err != nil || c.Status != "cancelled" || c.CanCancel || c.Appointment.CancelReason != "Anak sudah sembuh" {
		t.Fatalf("cancel: %+v %v", c, err)
	}
	if again, err := e.svc.CancelBooking(t.Context(), me, v.Appointment.ID, ""); err != nil || again.Status != "cancelled" {
		t.Errorf("idempotent: %v", err)
	}
	// The slot is free again.
	if _, err := e.svc.CreateBooking(t.Context(), me, req(2, 9, 0)); err != nil {
		t.Errorf("rebook: %v", err)
	}
	if n := countActions(e.audit, "appointment.cancel"); n != 1 {
		t.Errorf("one cancel row, no matter how many retries: %d", n)
	}
	for _, r := range e.audit.Entries {
		if strings.Contains(fmt.Sprint(r.Metadata), "sembuh") {
			t.Error("cancel reason in the audit log")
		}
	}
	// Until the visit starts: not once it began.
	v2 := e.book(t, me, req(3, 9, 0))
	e.setNow(at(3, 9, 5))
	if _, err := e.svc.CancelBooking(t.Context(), me, v2.Appointment.ID, ""); !errors.Is(err, domain.ErrNotCancellable) {
		t.Errorf("after the start: %v", err)
	}
}

func countActions(a *audit.Memory, action string) int {
	n := 0
	for _, r := range a.Entries {
		if r.Action == action {
			n++
		}
	}
	return n
}

func TestCheckInWindowAndQueue(t *testing.T) {
	e := newBookEnv(t)
	me := patient(userP)
	v := e.book(t, me, req(3, 10, 0))
	id := v.Appointment.ID
	if _, err := e.svc.CheckInBooking(t.Context(), me, id, "app"); !errors.Is(err, domain.ErrCheckInNotOpen) {
		t.Errorf("the day before: %v", err)
	}
	if _, err := e.svc.BookingQueue(t.Context(), me, id); !errors.Is(err, domain.ErrNotCheckedIn) {
		t.Errorf("queue before check-in: %v", err)
	}
	if _, err := e.svc.CheckInBooking(t.Context(), me, id, "carrier-pigeon"); err == nil {
		t.Error("method")
	}
	e.setNow(at(3, 0, 30))
	got, err := e.svc.GetBooking(t.Context(), me, id)
	if err != nil || !got.CheckInOpen || got.Queue != nil {
		t.Fatalf("window open: %+v %v", got, err)
	}
	// Two earlier visits of the same doctor are already waiting; this one is third.
	early := e.book(t, patient(userQ), service.BookingInput{DoctorID: profA, FamilyMemberID: memBob, VisitType: "in_person", StartsAt: at(3, 9, 0).Format(time.RFC3339), ReasonCode: "sick"})
	early2 := e.book(t, me, service.BookingInput{DoctorID: profA, FamilyMemberID: memIbu, VisitType: "in_person", StartsAt: at(3, 9, 30).Format(time.RFC3339), ReasonCode: "sick"})
	for _, b := range []service.BookingView{early, early2} {
		who := patient(b.Appointment.BookedByUserID)
		if _, err := e.svc.CheckInBooking(t.Context(), who, b.Appointment.ID, "app"); err != nil {
			t.Fatal(err)
		}
	}
	in, err := e.svc.CheckInBooking(t.Context(), me, id, "app")
	if err != nil || in.Status != "checked_in" || in.Queue == nil || in.Queue.State != "waiting" || in.Queue.Position != 3 || in.Queue.Ahead != 2 || in.Queue.WaitMinute != 20 {
		t.Fatalf("check in: %+v %v", in, err)
	}
	if in.Appointment.Patient != nil {
		t.Error("the patient app does not link a patients row")
	}
	if _, err := e.svc.CheckInBooking(t.Context(), me, id, "app"); !errors.Is(err, domain.ErrAlreadyCheckedIn) {
		t.Errorf("again: %v", err)
	}
	q, err := e.svc.BookingQueue(t.Context(), me, id)
	if err != nil || q.Position != 3 || q.State != "waiting" {
		t.Errorf("queue: %+v %v", q, err)
	}
	if _, err := e.svc.CancelBooking(t.Context(), me, id, ""); !errors.Is(err, domain.ErrNotCancellable) {
		t.Errorf("a checked-in booking cannot be cancelled: %v", err)
	}
	if n := countActions(e.audit, "visit.check_in"); n != 3 {
		t.Errorf("check-in rows: %d", n)
	}
	// After the visit ended the booking is no longer active.
	v2 := e.book(t, me, req(4, 10, 0))
	e.setNow(at(4, 10, 31))
	if _, err := e.svc.CheckInBooking(t.Context(), me, v2.Appointment.ID, "app"); !errors.Is(err, domain.ErrBookingNotActive) {
		t.Errorf("after the end: %v", err)
	}
	cancelled := e.book(t, me, req(5, 10, 0))
	if _, err := e.svc.CancelBooking(t.Context(), me, cancelled.Appointment.ID, ""); err != nil {
		t.Fatal(err)
	}
	e.setNow(at(5, 9, 0))
	if _, err := e.svc.CheckInBooking(t.Context(), me, cancelled.Appointment.ID, "app"); !errors.Is(err, domain.ErrBookingNotActive) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestListScopeOrderAndPaging(t *testing.T) {
	e := newBookEnv(t)
	me := patient(userP)
	for _, d := range []int{4, 2, 3} {
		e.book(t, me, req(d, 9, 0))
	}
	c := e.book(t, me, req(6, 9, 0))
	if _, err := e.svc.CancelBooking(t.Context(), me, c.Appointment.ID, ""); err != nil {
		t.Fatal(err)
	}
	p, err := e.svc.ListBookings(t.Context(), me, service.BookingQuery{})
	if err != nil || len(p.Bookings) != 4 {
		t.Fatalf("all: %v %v", p, err)
	}
	var got []string
	for _, b := range p.Bookings {
		got = append(got, b.Appointment.StartsAt.In(time.FixedZone("WIB", 7*3600)).Format("02"))
	}
	if strings.Join(got, ",") != "02,03,04,06" { // upcoming ascending first, then the cancelled one (past)
		t.Errorf("order: %v", got)
	}
	up, _ := e.svc.ListBookings(t.Context(), me, service.BookingQuery{Scope: "upcoming"})
	past, _ := e.svc.ListBookings(t.Context(), me, service.BookingQuery{Scope: "past"})
	if len(up.Bookings) != 3 || len(past.Bookings) != 1 || past.Bookings[0].Status != "cancelled" {
		t.Errorf("scopes: %d %d", len(up.Bookings), len(past.Bookings))
	}
	if p, _ := e.svc.ListBookings(t.Context(), me, service.BookingQuery{FamilyMemberID: memIbu}); len(p.Bookings) != 0 {
		t.Errorf("member filter: %d", len(p.Bookings))
	}
	p1, _ := e.svc.ListBookings(t.Context(), me, service.BookingQuery{Limit: 3})
	p2, err := e.svc.ListBookings(t.Context(), me, service.BookingQuery{Limit: 3, Cursor: p1.Next})
	if len(p1.Bookings) != 3 || p1.Next == "" || len(p2.Bookings) != 1 || p2.Next != "" || err != nil {
		t.Errorf("paging: %d %q %d %v", len(p1.Bookings), p1.Next, len(p2.Bookings), err)
	}
	for _, q := range []service.BookingQuery{{Scope: "x"}, {Limit: 51}, {Limit: -1}, {Cursor: "!!"}, {FamilyMemberID: "no"}} {
		var ve *domain.ValidationError
		if _, err := e.svc.ListBookings(t.Context(), me, q); !errors.As(err, &ve) {
			t.Errorf("%+v: %v", q, err)
		}
	}
}

func TestStatusMapping(t *testing.T) {
	for staff, want := range map[string]string{
		domain.StatusBooked: "confirmed", domain.StatusWaiting: "checked_in", domain.StatusInRoom: "in_progress", domain.StatusAtLab: "in_progress",
		domain.StatusBackFromLab: "in_progress", domain.StatusDone: "completed", domain.StatusCancelled: "cancelled", domain.StatusNoShow: "no_show",
	} {
		if got := domain.BookingStatus(staff); got != want {
			t.Errorf("%s -> %s, want %s", staff, got, want)
		}
	}
}

func TestBookingsDownWithoutPorts(t *testing.T) {
	svc := service.New(appointmentstest.NewMemStore(), &audit.Memory{})
	if _, err := svc.CreateBooking(t.Context(), patient(userP), req(2, 9, 0)); !errors.Is(err, service.ErrBookingsDown) {
		t.Errorf("%v", err)
	}
}
