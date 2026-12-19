package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/roster/domain"
	"github.com/sangmul/medikmu-backend/internal/roster/service"
)

const (
	docA = "0192f000-0000-7000-8000-000000000020"
	docB = "0192f000-0000-7000-8000-000000000050"
	nurs = "0192f000-0000-7000-8000-000000000021"
)

type fakeStore struct {
	domain.Store
	shifts   []domain.Shift
	swaps    map[string]domain.Swap
	added    []domain.NewShift
	onShift  bool
	agreedBy string
}

func (f *fakeStore) AddShift(_ context.Context, _ string, n domain.NewShift) (domain.Shift, error) {
	f.added = append(f.added, n)
	return domain.Shift{ID: "s1", Date: n.Date, Shift: n.Shift, DoctorID: n.DoctorID, Doctor: n.Doctor, Role: n.Role}, nil
}
func (f *fakeStore) Range(context.Context, string, string, string) ([]domain.Shift, []domain.Swap, error) {
	return f.shifts, nil, nil
}
func (f *fakeStore) DoctorsOn(_ context.Context, _, date, shift string) ([]string, error) {
	var out []string
	for _, s := range f.shifts {
		if s.Date == date && s.Shift == shift && s.Role == domain.DoctorOnDuty {
			out = append(out, s.Doctor)
		}
	}
	return out, nil
}
func (f *fakeStore) OnShift(context.Context, string, string, string, string) (bool, error) {
	return f.onShift, nil
}
func (f *fakeStore) CreateSwap(_ context.Context, _ string, n domain.NewSwap) (domain.Swap, error) {
	return domain.Swap{ID: "w1", Kind: n.Kind, Status: n.Status, CoverID: n.CoverID, Shift: n.Shift, Date: n.Date}, nil
}
func (f *fakeStore) Agree(_ context.Context, _, _, by string) (domain.Swap, error) {
	f.agreedBy = by
	return domain.Swap{ID: "w1", Status: domain.Waiting}, nil
}

type fakeStaff map[string]domain.Member

func (f fakeStaff) Member(_ context.Context, _, id string) (domain.Member, bool, error) {
	m, ok := f[id]
	return m, ok, nil
}

type fakeAudit struct{ actions []string }

func (f *fakeAudit) Record(_ context.Context, e audit.Entry) error {
	f.actions = append(f.actions, e.Action)
	return nil
}

func who(role, id string) authctx.Principal {
	return authctx.Principal{UserID: id, FacilityID: "f1", Role: role}
}

func newSvc(st *fakeStore, now time.Time) (*service.Service, *fakeAudit) {
	au := &fakeAudit{}
	staff := fakeStaff{docA: {ID: docA, Name: "dr. Rina", Role: "doctor"}, docB: {ID: docB, Name: "dr. Hasan", Role: "doctor"}, nurs: {ID: nurs, Name: "Ns. Wulan", Role: "nurse"}, "adm": {ID: "adm", Name: "Admin", Role: "admin"}}
	return service.New(st, staff, au, service.WithClock(func() time.Time { return now })), au
}

func TestOnlyAdminEditsTheRoster(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 21, 1, 0, 0, 0, time.UTC)
	in := service.ShiftInput{Date: "2026-10-23", Shift: "night", DoctorID: docA, Role: domain.DoctorOnDuty}
	for _, role := range []string{"doctor", "nurse", "staff", "finance"} {
		s, _ := newSvc(&fakeStore{}, now)
		if _, err := s.AddShift(ctx, who(role, docA), in); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s adding: %v", role, err)
		}
		if err := s.DeleteShift(ctx, who(role, docA), docA); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s deleting: %v", role, err)
		}
		if _, err := s.Decide(ctx, who(role, docA), docA, true, ""); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s deciding: %v", role, err)
		}
	}
	st := &fakeStore{}
	s, au := newSvc(st, now)
	sh, err := s.AddShift(ctx, who("admin", "adm"), in)
	if err != nil || sh.Doctor != "dr. Rina" || len(au.actions) != 1 || au.actions[0] != "roster.shift_add" {
		t.Fatalf("admin add = %+v err=%v audit=%v", sh, err, au.actions)
	}
	var ve *domain.ValidationError
	for name, bad := range map[string]service.ShiftInput{
		"date":           {Date: "23-10-2026", Shift: "night", DoctorID: docA, Role: domain.DoctorOnDuty},
		"shift":          {Date: "2026-10-23", Shift: "dawn", DoctorID: docA, Role: domain.DoctorOnDuty},
		"role":           {Date: "2026-10-23", Shift: "night", DoctorID: docA, Role: "boss"},
		"doctor_user_id": {Date: "2026-10-23", Shift: "night", DoctorID: nurs, Role: domain.DoctorOnDuty},
	} {
		if _, err := s.AddShift(ctx, who("admin", "adm"), bad); !errors.As(err, &ve) || ve.Fields[name] == "" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRosterViewOpenShiftsAndNow(t *testing.T) {
	ctx := context.Background()
	loc, _ := time.LoadLocation("Asia/Jakarta")
	// Wednesday 2026-10-21 02:00 WIB is still Tuesday's night shift.
	now := time.Date(2026, 10, 21, 2, 0, 0, 0, loc)
	st := &fakeStore{shifts: []domain.Shift{
		{ID: "1", Date: "2026-10-20", Shift: domain.Night, Doctor: "dr. Rina", Role: domain.DoctorOnDuty},
		{ID: "2", Date: "2026-10-21", Shift: domain.Morning, Doctor: "dr. Hasan", Role: domain.SurgeonOnCall},
	}}
	s, _ := newSvc(st, now)
	r, err := s.Get(ctx, who("staff", "x"), "2026-10-20", "2026-10-21")
	if err != nil || r.Now.Date != "2026-10-20" || r.Now.Shift != domain.Night || len(r.Now.Doctors) != 1 || r.Now.Doctors[0] != "dr. Rina" {
		t.Fatalf("now = %+v err=%v", r.Now, err)
	}
	// Six slots in two days; only the Tuesday night has a doctor on duty (a surgeon on call does not close a shift).
	if len(r.Open) != 5 {
		t.Fatalf("open = %+v", r.Open)
	}
	// The default range is the Monday of this week.
	if _, err := s.Get(ctx, who("doctor", "x"), "", ""); err != nil {
		t.Fatal(err)
	}
	var ve *domain.ValidationError
	if _, err := s.Get(ctx, who("doctor", "x"), "2026-10-21", "2026-10-01"); !errors.As(err, &ve) {
		t.Fatalf("reversed range: %v", err)
	}
	if _, err := s.Get(ctx, who("finance", "x"), "", ""); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("finance: %v", err)
	}
	if ok, _ := s.OnDutyDoctor(ctx, "f1", now); !ok {
		t.Fatal("a doctor is on duty at 02:00 by Tuesday's night shift")
	}
	if ok, _ := s.OnDutyDoctor(ctx, "f1", now.Add(6*time.Hour)); ok {
		t.Fatal("nobody on duty on Wednesday morning: the surgeon on call does not count")
	}
}

func TestRequestSwapRules(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		role   string
		on     bool
		in     service.SwapInput
		err    error
		status string
	}{
		{"swap with a colleague waits for them", "doctor", true, service.SwapInput{Kind: "swap", Date: "2026-10-22", Shift: "night", CoverID: docB, Reason: "Family event"}, nil, domain.WaitingColleague},
		{"day off without cover waits for the admin", "doctor", false, service.SwapInput{Kind: "off", Date: "2026-10-22", Reason: "Sick"}, nil, domain.Waiting},
		{"day off with cover waits for the colleague", "doctor", false, service.SwapInput{Kind: "off", Date: "2026-10-22", CoverID: docB, Reason: "Sick"}, nil, domain.WaitingColleague},
		{"swap needs a cover", "doctor", true, service.SwapInput{Kind: "swap", Date: "2026-10-22", Shift: "night", Reason: "Family event"}, domain.ErrCoverRequired, ""},
		{"not on that shift", "doctor", false, service.SwapInput{Kind: "swap", Date: "2026-10-22", Shift: "night", CoverID: docB, Reason: "Family event"}, domain.ErrNotOnThatShift, ""},
		{"nurse cannot ask", "nurse", true, service.SwapInput{Kind: "off", Date: "2026-10-22", Reason: "Sick"}, domain.ErrForbidden, ""},
		{"short reason", "doctor", true, service.SwapInput{Kind: "off", Date: "2026-10-22", Reason: "x"}, &domain.ValidationError{}, ""},
		{"cover must be a doctor", "doctor", true, service.SwapInput{Kind: "off", Date: "2026-10-22", CoverID: nurs, Reason: "Sick"}, &domain.ValidationError{}, ""},
		{"cover cannot be oneself", "doctor", true, service.SwapInput{Kind: "off", Date: "2026-10-22", CoverID: docA, Reason: "Sick"}, &domain.ValidationError{}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, au := newSvc(&fakeStore{onShift: tc.on}, now)
			sw, err := s.RequestSwap(ctx, who(tc.role, docA), tc.in)
			var ve *domain.ValidationError
			switch {
			case tc.err == nil && err != nil:
				t.Fatal(err)
			case tc.err != nil && errors.As(tc.err, &ve):
				if !errors.As(err, &ve) {
					t.Fatalf("err = %v", err)
				}
			case tc.err != nil && !errors.Is(err, tc.err):
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if err == nil && (sw.Status != tc.status || len(au.actions) != 1) {
				t.Fatalf("status = %s audit=%v", sw.Status, au.actions)
			}
		})
	}
}

func TestAgreeIsForDoctors(t *testing.T) {
	st := &fakeStore{}
	s, _ := newSvc(st, time.Now())
	if _, err := s.Agree(context.Background(), who("admin", "adm"), docA); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("admin agreeing: %v", err)
	}
	if _, err := s.Agree(context.Background(), who("doctor", docB), "0192f910-0000-7000-8000-000000000001"); err != nil || st.agreedBy != docB {
		t.Fatalf("the caller is who agrees: %v by=%q", err, st.agreedBy)
	}
}
