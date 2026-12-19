package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const bedID = "0192b100-0000-7000-8000-000000000001"

type fakeStore struct {
	beds   []domain.Bed
	saved  *domain.SettingsInput
	oosArg bool
}

func (f *fakeStore) Settings(_ context.Context, fid string) (domain.Settings, error) {
	return domain.Settings{FacilityID: fid}, nil
}
func (f *fakeStore) Save(_ context.Context, fid, _ string, in domain.SettingsInput) (domain.Settings, error) {
	f.saved = &in
	return domain.Settings{FacilityID: fid, Enabled: in.Enabled, BedCount: in.BedCount}, nil
}
func (f *fakeStore) Beds(context.Context, string, domain.BedFilter) ([]domain.Bed, error) {
	return append([]domain.Bed(nil), f.beds...), nil
}
func (f *fakeStore) MarkCleaned(context.Context, string, string) (domain.Bed, error) {
	return domain.Bed{ID: bedID, Status: domain.StatusAvailable}, nil
}
func (f *fakeStore) SetOutOfService(_ context.Context, _, _ string, out bool, _ string) (domain.Bed, error) {
	f.oosArg = out
	return domain.Bed{ID: bedID, Status: domain.StatusOutOfService}, nil
}

type fakeFacilities struct{ kind string }

func (f fakeFacilities) Kind(context.Context, string) (string, error) { return f.kind, nil }
func (f fakeFacilities) Profile(context.Context, string) (domain.Profile, error) {
	return domain.Profile{Name: "Klinik Utama Sehat"}, nil
}

type fakeAudit struct {
	actions []string
	fail    bool
}

func (a *fakeAudit) Record(_ context.Context, e audit.Entry) error {
	if a.fail {
		return errors.New("down")
	}
	a.actions = append(a.actions, e.Action)
	return nil
}

type fakeOccupants struct {
	stays map[string]domain.Stay
	today int
}

func (f fakeOccupants) Stays(context.Context, string) (map[string]domain.Stay, error) {
	return f.stays, nil
}
func (f fakeOccupants) AdmittedSince(context.Context, string, time.Time) (int, error) {
	return f.today, nil
}

func who(role string) authctx.Principal {
	return authctx.Principal{UserID: "u1", FacilityID: "f1", Role: role}
}

func newSvc(st *fakeStore, kind string, au *fakeAudit, opts ...service.Option) *service.Service {
	return service.New(st, fakeFacilities{kind}, au, opts...)
}

func TestRoles(t *testing.T) {
	tests := []struct {
		name string
		role string
		call func(*service.Service, authctx.Principal) error
		ok   bool
	}{
		{"nurse reads settings", "nurse", func(s *service.Service, a authctx.Principal) error {
			_, err := s.Settings(context.Background(), a)
			return err
		}, true},
		{"pharmacist cannot read settings", "pharmacist", func(s *service.Service, a authctx.Principal) error {
			_, err := s.Settings(context.Background(), a)
			return err
		}, false},
		{"doctor cannot update settings", "doctor", func(s *service.Service, a authctx.Principal) error {
			_, err := s.UpdateSettings(context.Background(), a, domain.SettingsInput{BedCount: 3})
			return err
		}, false},
		{"admin updates settings", "admin", func(s *service.Service, a authctx.Principal) error {
			_, err := s.UpdateSettings(context.Background(), a, domain.SettingsInput{BedCount: 3})
			return err
		}, true},
		{"doctor cannot mark cleaned", "doctor", func(s *service.Service, a authctx.Principal) error {
			_, err := s.MarkCleaned(context.Background(), a, bedID)
			return err
		}, false},
		{"staff marks cleaned", "staff", func(s *service.Service, a authctx.Principal) error {
			_, err := s.MarkCleaned(context.Background(), a, bedID)
			return err
		}, true},
		{"nurse cannot set out of service", "nurse", func(s *service.Service, a authctx.Principal) error {
			_, err := s.SetOutOfService(context.Background(), a, bedID, true, "AC")
			return err
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call(newSvc(&fakeStore{}, "clinic", &fakeAudit{}), who(tc.role))
			if tc.ok && err != nil {
				t.Fatalf("unexpected %v", err)
			}
			if !tc.ok && !errors.Is(err, domain.ErrForbidden) {
				t.Fatalf("err = %v, want forbidden", err)
			}
		})
	}
	if _, err := newSvc(&fakeStore{}, "clinic", &fakeAudit{}).Settings(context.Background(), authctx.Principal{UserID: "p"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("patient token: %v", err)
	}
}

func TestNotAvailableForSoloDoctorAndPharmacy(t *testing.T) {
	for _, kind := range []string{"solo_doctor", "pharmacy"} {
		if _, err := newSvc(&fakeStore{}, kind, &fakeAudit{}).Settings(context.Background(), who("admin")); !errors.Is(err, domain.ErrNotAvailable) {
			t.Errorf("%s: err = %v", kind, err)
		}
	}
	if _, err := newSvc(&fakeStore{}, "hospital", &fakeAudit{}).Settings(context.Background(), who("admin")); err != nil {
		t.Errorf("hospital: %v", err)
	}
}

func TestUpdateSettingsValidationAndAudit(t *testing.T) {
	for _, n := range []int{-1, 31} {
		st := &fakeStore{}
		_, err := newSvc(st, "clinic", &fakeAudit{}).UpdateSettings(context.Background(), who("admin"), domain.SettingsInput{BedCount: n})
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || ve.Fields["bed_count"] == "" || st.saved != nil {
			t.Fatalf("bed_count %d: err=%v saved=%v", n, err, st.saved)
		}
	}
	au := &fakeAudit{}
	if _, err := newSvc(&fakeStore{}, "clinic", au).UpdateSettings(context.Background(), who("admin"), domain.SettingsInput{Enabled: true, BedCount: 30}); err != nil {
		t.Fatal(err)
	}
	if len(au.actions) != 1 || au.actions[0] != "inpatient.settings_update" {
		t.Fatalf("audit = %v", au.actions)
	}
}

func TestBedsAuditedAndFailClosed(t *testing.T) {
	st := &fakeStore{beds: []domain.Bed{{ID: bedID, Name: "A-01", Status: domain.StatusOccupied}}}
	occ := fakeOccupants{stays: map[string]domain.Stay{bedID: {PatientName: "X", AdmittedAt: time.Now()}}}
	au := &fakeAudit{}
	got, err := newSvc(st, "clinic", au, service.WithOccupants(occ)).Beds(context.Background(), who("nurse"), domain.BedFilter{})
	if err != nil || len(got) != 1 || got[0].Stay == nil || got[0].StayDay != 1 {
		t.Fatalf("beds = %+v err=%v", got, err)
	}
	if len(au.actions) != 1 || au.actions[0] != "inpatient.beds_list" {
		t.Fatalf("audit = %v", au.actions)
	}
	if _, err := newSvc(st, "clinic", &fakeAudit{fail: true}, service.WithOccupants(occ)).Beds(context.Background(), who("nurse"), domain.BedFilter{}); err == nil {
		t.Fatal("audit failure must fail the read")
	}
	var ve *domain.ValidationError
	if _, err := newSvc(st, "clinic", au).Beds(context.Background(), who("nurse"), domain.BedFilter{Ward: "Z", Status: "x"}); !errors.As(err, &ve) || len(ve.Fields) != 2 {
		t.Fatalf("filter validation: %v", err)
	}
}

func TestSummary(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Jakarta")
	now := time.Date(2026, 10, 7, 9, 0, 0, 0, loc)
	mk := func(i int, status string) domain.Bed {
		return domain.Bed{ID: string(rune('a' + i)), Ordinal: i, Status: status}
	}
	st := &fakeStore{beds: []domain.Bed{
		mk(0, domain.StatusOccupied), mk(1, domain.StatusOccupied), mk(2, domain.StatusOccupied),
		mk(3, domain.StatusCleaning), mk(4, domain.StatusOutOfService), mk(5, domain.StatusAvailable), mk(6, domain.StatusAvailable),
	}}
	occ := fakeOccupants{today: 2, stays: map[string]domain.Stay{
		"a": {AdmittedAt: time.Date(2026, 10, 7, 1, 0, 0, 0, loc)}, // day 1
		"b": {AdmittedAt: time.Date(2026, 10, 1, 8, 0, 0, 0, loc)}, // day 7: due today
		"c": {AdmittedAt: time.Date(2026, 9, 29, 8, 0, 0, 0, loc)}, // day 9: over stay
	}}
	s := newSvc(st, "clinic", &fakeAudit{}, service.WithOccupants(occ), service.WithClock(func() time.Time { return now }))
	c, err := s.Summary(context.Background(), who("staff"))
	if err != nil {
		t.Fatal(err)
	}
	want := domain.Counts{Total: 7, Occupied: 3, Free: 2, Cleaning: 1, OutOfService: 1, OverStay: 1, DueToday: 1, AdmittedToday: 2}
	if c != want {
		t.Fatalf("summary = %+v, want %+v", c, want)
	}
}

func TestOutOfServiceRules(t *testing.T) {
	var ve *domain.ValidationError
	s := newSvc(&fakeStore{}, "clinic", &fakeAudit{})
	if _, err := s.SetOutOfService(context.Background(), who("admin"), bedID, true, ""); !errors.As(err, &ve) {
		t.Fatalf("reason required: %v", err)
	}
	if _, err := s.SetOutOfService(context.Background(), who("admin"), "not-a-uuid", false, ""); !errors.Is(err, domain.ErrBedNotFound) {
		t.Fatalf("bad id: %v", err)
	}
	if _, err := s.SetOutOfService(context.Background(), who("admin"), bedID, false, ""); err != nil {
		t.Fatalf("bring back needs no reason: %v", err)
	}
}
