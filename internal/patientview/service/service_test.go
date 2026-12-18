package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/patientview/domain"
	"github.com/sangmul/medikmu-backend/internal/patientview/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

func TestFlag(t *testing.T) {
	for _, c := range []struct {
		v, lo, hi float64
		want      string
	}{
		{10.9, 11, 14, "low"}, {11, 11, 14, "normal"}, {12, 11, 14, "normal"}, {14, 11, 14, "normal"}, {14.1, 11, 14, "high"}, {0, 0, 5, "normal"},
	} {
		if got := service.Flag(c.v, c.lo, c.hi); got != c.want {
			t.Errorf("Flag(%v, %v, %v) = %s, want %s", c.v, c.lo, c.hi, got, c.want)
		}
	}
}

type fakeMembers struct{ m domain.Member }

func (f fakeMembers) Member(_ context.Context, userID, id string) (domain.Member, error) {
	if userID != "11111111-1111-1111-1111-111111111111" || id != f.m.ID {
		return domain.Member{}, domain.ErrFamilyMemberNotFound
	}
	return f.m, nil
}
func (f fakeMembers) All(context.Context, string) ([]domain.Member, error) {
	return []domain.Member{f.m}, nil
}

type fakeChart struct{ calls []string }

func (f *fakeChart) Profile(_ context.Context, fac, _ string) (domain.Profile, error) {
	f.calls = append(f.calls, fac)
	return domain.Profile{}, nil
}
func (f *fakeChart) Vitals(_ context.Context, fac, _, _, _ string, _ int) ([]domain.VitalSet, error) {
	f.calls = append(f.calls, fac)
	return nil, nil
}
func (f *fakeChart) Visits(_ context.Context, fac, _ string, _, _ time.Time, _ int) ([]domain.Visit, error) {
	f.calls = append(f.calls, fac)
	return nil, nil
}

type fakeLabs struct{}

func (fakeLabs) Results(context.Context, string, string, string, string, int) ([]domain.LabResult, error) {
	return nil, nil
}
func (fakeLabs) Result(context.Context, string, string, string) (domain.LabResult, error) {
	return domain.LabResult{}, domain.ErrLabResultNotFound
}

type fakeViews struct{}

func (fakeViews) Viewed(context.Context, string, []string) (map[string]bool, error) {
	return map[string]bool{}, nil
}
func (fakeViews) MarkViewed(context.Context, string, string, time.Time) error { return nil }

// failingAudit makes every audit write fail.
type failingAudit struct{}

func (failingAudit) Record(context.Context, audit.Entry) error { return errors.New("audit down") }

const (
	user   = "11111111-1111-1111-1111-111111111111"
	member = "22222222-2222-2222-2222-222222222222"
)

func newService(rec audit.Recorder, chart domain.Chart) *service.Service {
	m := domain.Member{ID: member, Name: "Salsabila", Links: []domain.Link{
		{PatientID: "33333333-3333-3333-3333-333333333333", FacilityID: "fac-a", FacilityName: "A"},
		{PatientID: "44444444-4444-4444-4444-444444444444", FacilityID: "fac-b", FacilityName: "B"},
	}}
	return service.New(fakeMembers{m}, chart, fakeLabs{}, fakeViews{}, rec)
}

func TestRecordsAccess(t *testing.T) {
	patient := authctx.Principal{UserID: user}
	t.Run("staff and anonymous callers are refused", func(t *testing.T) {
		s := newService(&audit.Memory{}, &fakeChart{})
		for _, who := range []authctx.Principal{{UserID: user, FacilityID: "fac-a", Role: "doctor"}, {}} {
			if _, err := s.Records(context.Background(), who, member); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("%+v: %v", who, err)
			}
		}
	})
	t.Run("another account's member is not found", func(t *testing.T) {
		s := newService(&audit.Memory{}, &fakeChart{})
		if _, err := s.Records(context.Background(), authctx.Principal{UserID: "99999999-9999-9999-9999-999999999999"}, member); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
			t.Errorf("err = %v", err)
		}
		if _, err := s.Records(context.Background(), patient, "junk"); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
			t.Errorf("junk id: %v", err)
		}
	})
	t.Run("each linked facility is read once and audited once", func(t *testing.T) {
		rec, chart := &audit.Memory{}, &fakeChart{}
		if _, err := newService(rec, chart).Records(context.Background(), patient, member); err != nil {
			t.Fatal(err)
		}
		if got := len(rec.Entries); got != 2 {
			t.Errorf("audit rows = %d, want one per facility", got)
		}
		for _, e := range rec.Entries {
			if e.ActorRole != "patient" || e.PatientID == "" || e.FacilityID == "" {
				t.Errorf("entry: %+v", e)
			}
		}
	})
	t.Run("a failing audit returns no data", func(t *testing.T) {
		v, err := newService(failingAudit{}, &fakeChart{}).Records(context.Background(), patient, member)
		if err == nil || len(v.Links) != 0 {
			t.Errorf("want an error and no data, got %v %+v", err, v)
		}
	})
}

func TestValidation(t *testing.T) {
	s := newService(&audit.Memory{}, &fakeChart{})
	patient := authctx.Principal{UserID: user}
	for name, q := range map[string]service.VitalsQuery{
		"bad type":   {FamilyMemberID: member, Types: []string{"mood"}},
		"bad date":   {FamilyMemberID: member, From: "2026-13-40"},
		"big limit":  {FamilyMemberID: member, Limit: 101},
		"bad cursor": {FamilyMemberID: member, Cursor: "!!"},
	} {
		_, err := s.Vitals(context.Background(), patient, q)
		var ve *domain.ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := s.LabResults(context.Background(), patient, service.LabQuery{FamilyMemberID: member, Status: "old"}); err == nil {
		t.Error("bad status accepted")
	}
}
