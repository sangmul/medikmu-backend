package service_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/directory/domain"
	"github.com/sangmul/medikmu-backend/internal/directory/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	idA = "00000000-0000-0000-0000-00000000000a"
	idB = "00000000-0000-0000-0000-00000000000b"
	idC = "00000000-0000-0000-0000-00000000000c"
)

type fakeStore struct {
	docs    []domain.Doctor
	reviews []domain.Review
}

func (f *fakeStore) Candidates(_ context.Context, fl domain.Filter) ([]domain.Doctor, error) {
	var out []domain.Doctor
	for _, d := range f.docs {
		if fl.Specialty != "" && d.Specialty != fl.Specialty || fl.VideoOnly && !d.SupportsVideo() {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}
func (f *fakeStore) Doctor(_ context.Context, id string) (domain.Doctor, error) {
	for _, d := range f.docs {
		if d.ID == id {
			return d, nil
		}
	}
	return domain.Doctor{}, domain.ErrNotFound
}
func (f *fakeStore) DoctorByUser(_ context.Context, facilityID, userID string) (domain.Doctor, error) {
	for _, d := range f.docs {
		if d.Facility.ID == facilityID && d.UserID == userID {
			return d, nil
		}
	}
	return domain.Doctor{}, domain.ErrNotFound
}
func (f *fakeStore) Specialties(context.Context) ([]string, error) {
	return []string{"pediatrics"}, nil
}
func (f *fakeStore) Reviews(_ context.Context, _ string, cur *domain.ReviewCursor, limit int) ([]domain.Review, error) {
	var out []domain.Review
	for _, r := range f.reviews {
		if cur != nil && !r.CreatedAt.Before(cur.CreatedAt) {
			continue
		}
		out = append(out, r)
	}
	if len(out) > limit+1 {
		out = out[:limit+1]
	}
	return out, nil
}

// fakeSlots gives each doctor one free slot per listed UTC instant; booked is a set of instants that are taken.
type fakeSlots struct {
	free   map[string][]time.Time
	booked map[time.Time]bool
	calls  int
	err    error
	loc    map[string]*time.Location
}

func (f *fakeSlots) Range(_ context.Context, facilityID, userID, from, to string) (string, []domain.SlotDay, error) {
	f.calls++
	if f.err != nil {
		return "", nil, f.err
	}
	loc := f.loc[facilityID]
	byDay := map[string][]domain.Slot{}
	for _, t := range f.free[userID] {
		d := t.In(loc).Format(time.DateOnly)
		if d < from || d > to {
			continue
		}
		byDay[d] = append(byDay[d], domain.Slot{StartsAt: t, EndsAt: t.Add(30 * time.Minute), Available: !f.booked[t]})
	}
	var days []domain.SlotDay
	for d, _ := time.Parse(time.DateOnly, from); !d.After(mustDate(to)); d = d.AddDate(0, 0, 1) {
		days = append(days, domain.SlotDay{Date: d.Format(time.DateOnly), Slots: byDay[d.Format(time.DateOnly)]})
	}
	return loc.String(), days, nil
}

func mustDate(s string) time.Time { t, _ := time.Parse(time.DateOnly, s); return t }

var (
	wib  = time.FixedZone("Asia/Jakarta", 7*3600)
	wita = time.FixedZone("Asia/Makassar", 8*3600)
	now  = time.Date(2026, 11, 29, 16, 30, 0, 0, time.UTC) // 23:30 WIB, 00:30 WITA of the next day
	me   = authctx.Principal{UserID: "patient-1"}
)

func rating(v float64) *float64 { return &v }

func setup(t *testing.T) (*service.Service, *fakeStore, *fakeSlots) {
	t.Helper()
	// tz names must be loadable: use real IANA names (the fake maps facility id to a fixed zone for its own math).
	st := &fakeStore{docs: []domain.Doctor{
		{ID: idA, UserID: "ua", Name: "dr. Anindya, Sp.A", Specialty: "pediatrics", Facility: domain.FacilityRef{ID: "fa", Name: "Klinik A", Timezone: "Asia/Jakarta"}, FeeInPerson: 150000, FeeVideo: 120000, Rating: rating(4.9), ReviewCount: 212, SlotMinutes: 30},
		{ID: idB, UserID: "ub", Name: "dr. Budi", Specialty: "general_practice", Facility: domain.FacilityRef{ID: "fb", Name: "Klinik B", Timezone: "Asia/Makassar"}, FeeInPerson: 80000, Rating: rating(4.2), ReviewCount: 10, SlotMinutes: 30},
		{ID: idC, UserID: "uc", Name: "dr. Citra", Specialty: "pediatrics", Facility: domain.FacilityRef{ID: "fa", Name: "Klinik A", Timezone: "Asia/Jakarta"}, FeeInPerson: 100000, SlotMinutes: 30},
	}}
	// The clock is 23:30 WIB on the 29th and already 00:30 WITA on the 30th: "today" differs per facility.
	sl := &fakeSlots{loc: map[string]*time.Location{"fa": wib, "fb": wita}, booked: map[time.Time]bool{}, free: map[string][]time.Time{
		"ua": {time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC), time.Date(2026, 11, 30, 2, 30, 0, 0, time.UTC), time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 2, 0, 0, 0, time.UTC)},
		"ub": {time.Date(2026, 11, 29, 17, 0, 0, 0, time.UTC)}, // 01:00 WITA on the 30th, which is "today" there
	}}
	return service.New(st, sl, service.WithClock(func() time.Time { return now })), st, sl
}

func ids(p service.Page) string {
	var s []string
	for _, d := range p.Doctors {
		s = append(s, d.ID[len(d.ID)-1:])
	}
	return strings.Join(s, "")
}

func TestListSortsAndNextSlots(t *testing.T) {
	svc, _, _ := setup(t)
	ctx := context.Background()
	p, err := svc.List(ctx, me, service.ListInput{})
	if err != nil {
		t.Fatal(err)
	}
	// soonest: b (17:00Z on the 29th) then a (02:00Z on the 30th), then c with no slots.
	if ids(p) != "bac" {
		t.Errorf("soonest: %s", ids(p))
	}
	if got := p.Doctors[1].NextSlots; len(got) != 4 || !got[0].Equal(time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)) {
		t.Errorf("next slots are capped at four, soonest first: %v", got)
	}
	for _, c := range []struct{ sort, want string }{{"rating", "abc"}, {"fee", "bca"}} {
		p, err := svc.List(ctx, me, service.ListInput{Sort: c.sort})
		if err != nil || ids(p) != c.want {
			t.Errorf("sort %s: %s %v", c.sort, ids(p), err)
		}
	}
	if p, _ := svc.List(ctx, me, service.ListInput{Specialty: "pediatrics"}); ids(p) != "ac" {
		t.Errorf("specialty: %s", ids(p))
	}
	if p, _ := svc.List(ctx, me, service.ListInput{VideoOnly: true}); ids(p) != "a" {
		t.Errorf("video only: %s", ids(p))
	}
}

func TestAvailableTodayHonoursEachFacilityTimeZone(t *testing.T) {
	svc, _, _ := setup(t)
	// At 16:30Z it is the 29th in WIB and the 30th in WITA. Doctor a's first slot (02:00Z on the 30th) is 09:00 WIB on
	// the 30th: not today in WIB. Doctor b's slot at 17:00Z is 01:00 WITA on the 30th: today there.
	p, err := svc.List(context.Background(), me, service.ListInput{AvailableToday: true})
	if err != nil || ids(p) != "b" {
		t.Errorf("available today: %s %v", ids(p), err)
	}
}

func TestPagingAndValidation(t *testing.T) {
	svc, _, _ := setup(t)
	ctx := context.Background()
	p1, err := svc.List(ctx, me, service.ListInput{Limit: 2})
	if err != nil || len(p1.Doctors) != 2 || p1.Next == "" {
		t.Fatalf("page 1: %v %v", p1, err)
	}
	p2, err := svc.List(ctx, me, service.ListInput{Limit: 2, Cursor: p1.Next})
	if err != nil || ids(p1)+ids(p2) != "bac" || p2.Next != "" {
		t.Errorf("page 2: %s %q %v", ids(p2), p2.Next, err)
	}
	bad := []service.ListInput{{Limit: 51}, {Limit: -1}, {Sort: "price"}, {Specialty: "wizard"}, {FacilityID: "x"}, {Cursor: "!!"}, {Query: strings.Repeat("a", 81)}}
	for _, in := range bad {
		var ve *domain.ValidationError
		if _, err := svc.List(ctx, me, in); !errors.As(err, &ve) {
			t.Errorf("%+v: %v", in, err)
		}
	}
	if _, err := svc.List(ctx, authctx.Principal{}, service.ListInput{}); err == nil {
		t.Error("anonymous")
	}
	staff := authctx.Principal{UserID: "u", FacilityID: "f", Role: "doctor"}
	if _, err := svc.List(ctx, staff, service.ListInput{}); err != nil {
		t.Errorf("staff may read the directory too: %v", err)
	}
}

func TestSlotsMatchNextSlotsAndHideReasons(t *testing.T) {
	svc, _, sl := setup(t)
	ctx := context.Background()
	taken := time.Date(2026, 11, 30, 2, 30, 0, 0, time.UTC)
	sl.booked[taken] = true
	d, err := svc.Get(ctx, me, idA)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.NextSlots) != 4 || d.NextSlots[1].Equal(taken) {
		t.Errorf("a booked slot is not offered as next: %v", d.NextSlots)
	}
	res, err := svc.Slots(ctx, me, idA, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.VisitType != "in_person" || res.Timezone != "Asia/Jakarta" || len(res.Days) != 14 || res.Days[0].Date != "2026-11-29" || len(res.Days[0].Slots) != 0 {
		t.Fatalf("grid: %+v", res)
	}
	day := res.Days[1]
	if day.Date != "2026-11-30" || len(day.Slots) != 3 || !day.Slots[0].Available || day.Slots[1].Available {
		t.Errorf("taken slots are listed as unavailable: %+v", day)
	}
	var free []time.Time
	for _, dd := range res.Days {
		for _, s := range dd.Slots {
			if s.Available {
				free = append(free, s.StartsAt)
			}
		}
	}
	for i, n := range d.NextSlots {
		if !free[i].Equal(n) {
			t.Errorf("next_slots[%d] %v differs from /slots %v", i, n, free[i])
		}
	}
}

func TestSlotsValidation(t *testing.T) {
	svc, _, _ := setup(t)
	ctx := context.Background()
	cases := []struct {
		name                string
		id, from, to, visit string
		code, field         string
	}{
		{"from after to", idA, "2026-12-05", "2026-12-01", "", "validation_failed", "from"},
		{"over 31 days", idA, "2026-12-01", "2027-01-15", "", "validation_failed", "to"},
		{"bad date", idA, "12/01", "", "", "validation_failed", "from"},
		{"bad visit type", idA, "", "", "phone", "validation_failed", "visit_type"},
		{"no video", idB, "", "", "video", "visit_type_unsupported", "visit_type"},
	}
	for _, c := range cases {
		_, err := svc.Slots(ctx, me, c.id, c.from, c.to, c.visit)
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || ve.Fields[c.field] == "" || (ve.Code != "" && ve.Code != c.code) || (ve.Code == "" && c.code != "validation_failed") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if res, err := svc.Slots(ctx, me, idA, "", "", "video"); err != nil || res.VisitType != "video" {
		t.Errorf("video: %v %v", res, err)
	}
	if res, err := svc.Slots(ctx, me, idA, "2026-11-30", "2026-11-30", ""); err != nil || len(res.Days) != 1 {
		t.Errorf("one day: %+v %v", res, err)
	}
	// "today" in WITA already is the 30th at this instant.
	if res, _ := svc.Slots(ctx, me, idB, "", "", ""); res.Days[0].Date != "2026-11-30" {
		t.Errorf("default from is today in the facility's zone: %s", res.Days[0].Date)
	}
	for _, id := range []string{"nope", "00000000-0000-0000-0000-0000000000ff"} {
		if _, err := svc.Slots(ctx, me, id, "", "", ""); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s: %v", id, err)
		}
	}
}

func TestReviewsPaging(t *testing.T) {
	svc, st, _ := setup(t)
	for i := 0; i < 7; i++ {
		st.reviews = append(st.reviews, domain.Review{ID: fmt.Sprintf("00000000-0000-0000-0000-00000000010%d", i), Author: "Ibu Rina", Rating: 5, CreatedAt: now.Add(-time.Duration(i) * time.Hour)})
	}
	d, err := svc.Get(context.Background(), me, idA)
	if err != nil || len(d.Reviews) != 5 {
		t.Fatalf("detail reviews: %d %v", len(d.Reviews), err)
	}
	p, err := svc.Reviews(context.Background(), me, idA, 3, "")
	if err != nil || len(p.Reviews) != 3 || p.Next == "" {
		t.Fatalf("page: %v %v", p, err)
	}
	p2, err := svc.Reviews(context.Background(), me, idA, 3, p.Next)
	if err != nil || len(p2.Reviews) != 3 || p2.Reviews[0].ID == p.Reviews[0].ID {
		t.Errorf("page 2: %v %v", p2, err)
	}
	var ve *domain.ValidationError
	if _, err := svc.Reviews(context.Background(), me, idA, 3, "garbage"); !errors.As(err, &ve) {
		t.Errorf("cursor: %v", err)
	}
	if _, err := svc.Reviews(context.Background(), me, idA, 99, ""); !errors.As(err, &ve) {
		t.Errorf("limit: %v", err)
	}
}

func TestScheduleFailureFailsTheCall(t *testing.T) {
	svc, _, sl := setup(t)
	sl.err = errors.New("schedule down")
	if _, err := svc.List(context.Background(), me, service.ListInput{}); err == nil {
		t.Error("a failing schedule must not silently show doctors without slots")
	}
}

func TestSpecialtiesAreLabelled(t *testing.T) {
	svc, _, _ := setup(t)
	got, err := svc.Specialties(context.Background(), me)
	if err != nil || len(got) != 1 || got[0].Label != "Dokter Anak" {
		t.Errorf("%v %v", got, err)
	}
}
