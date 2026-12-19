package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
)

type fakeSurgery struct {
	fakeAdm
	booked *domain.NewSurgery
	status string
}

func (f *fakeSurgery) Get(_ context.Context, _, id string) (domain.Admission, error) {
	st := domain.Admitted
	if f.status != "" {
		st = f.status
	}
	return domain.Admission{ID: id, Name: "Aisyah", Age: "4 years", Status: st}, nil
}

func (f *fakeSurgery) BookSurgery(_ context.Context, _ string, n domain.NewSurgery) (domain.Surgery, error) {
	f.booked = &n
	status := domain.SurgeryPlanned
	if n.RefusedCode != "" {
		status = domain.SurgeryRefused
	}
	return domain.Surgery{ID: "s1", Status: status, RefusedCode: n.RefusedCode, Room: n.Room}, nil
}

func (f *fakeSurgery) Surgery(_ context.Context, _, id string) (domain.Surgery, error) {
	return domain.Surgery{ID: id}, nil
}

func newSurgerySvc(adm *fakeSurgery, major bool) *service.Service {
	staff := fakeStaff{docID: {ID: docID, Name: "dr. Bagus", Role: "doctor"}, nurseID: {ID: nurseID, Name: "Ns. Wulan", Role: "nurse"}, "u1": {ID: "u1", Name: "Actor", Role: "doctor"}}
	set := openSettings
	set.MajorSurgery = major
	return service.New(&settingsStore{set: set}, fakeFacilities{"clinic"}, &fakeAudit{}, service.WithAdmissions(adm, staff, fakePatients{}))
}

func surgeryIn() domain.SurgeryInput {
	return domain.SurgeryInput{AdmissionID: admID, Operation: "Appendectomy", SurgeonID: docID, AnaesthetistID: docID, Anaesthesia: "general", ASA: 2, Room: 1,
		Start: time.Now().Add(24 * time.Hour), Minutes: 90}
}

func TestBookSurgeryRules(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		major   bool
		mut     func(*domain.SurgeryInput)
		role    string
		wantErr error
		refused string
	}{
		{"planned", true, func(*domain.SurgeryInput) {}, "doctor", nil, ""},
		{"admin may book", true, func(*domain.SurgeryInput) {}, "admin", nil, ""},
		{"nurse may not", true, func(*domain.SurgeryInput) {}, "nurse", domain.ErrForbidden, ""},
		{"general needs an anaesthetist", true, func(i *domain.SurgeryInput) { i.AnaesthetistID = "" }, "doctor", domain.ErrAnaesthetistReq, ""},
		{"local needs none", true, func(i *domain.SurgeryInput) { i.AnaesthetistID = ""; i.Anaesthesia = "local" }, "doctor", nil, ""},
		{"ASA too high is refused but kept", true, func(i *domain.SurgeryInput) { i.ASA = 3 }, "doctor", nil, domain.RefusedASATooHigh},
		{"major surgery off is refused but kept", false, func(*domain.SurgeryInput) {}, "doctor", nil, domain.RefusedMajorSurgeryOff},
		{"nurse is not a surgeon", true, func(i *domain.SurgeryInput) { i.SurgeonID = nurseID }, "doctor", &domain.ValidationError{}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			adm := &fakeSurgery{}
			s := newSurgerySvc(adm, tc.major)
			in := surgeryIn()
			tc.mut(&in)
			c, err := s.BookSurgery(ctx, who(tc.role), in)
			var ve *domain.ValidationError
			switch {
			case tc.wantErr == nil && err != nil:
				t.Fatal(err)
			case tc.wantErr != nil && errors.As(tc.wantErr, &ve):
				if !errors.As(err, &ve) {
					t.Fatalf("err = %v", err)
				}
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if err == nil && c.RefusedCode != tc.refused {
				t.Fatalf("refused = %q, want %q", c.RefusedCode, tc.refused)
			}
			if err == nil && adm.booked.PatientName != "Aisyah" {
				t.Fatalf("patient name comes from the stay: %q", adm.booked.PatientName)
			}
		})
	}
}

func TestBookSurgeryDischargedStay(t *testing.T) {
	s := newSurgerySvc(&fakeSurgery{status: domain.Discharged}, true)
	if _, err := s.BookSurgery(context.Background(), who("doctor"), surgeryIn()); !errors.Is(err, domain.ErrNotAdmitted) {
		t.Fatalf("err = %v", err)
	}
}

func TestSurgeryRolesPerAction(t *testing.T) {
	ctx := context.Background()
	s := newSurgerySvc(&fakeSurgery{}, true)
	id := "0192d200-0000-7000-8000-000000000001"
	if _, err := s.StartSurgery(ctx, who("nurse"), id); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("nurse start: %v", err)
	}
	if _, err := s.FinishSurgery(ctx, who("admin"), id); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("admin finish: %v", err)
	}
	if _, err := s.TickChecklist(ctx, who("admin"), id, "consent", true, ""); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("admin tick: %v", err)
	}
	var ve *domain.ValidationError
	if _, err := s.TickChecklist(ctx, who("nurse"), id, "nonsense", true, ""); !errors.As(err, &ve) {
		t.Errorf("unknown item: %v", err)
	}
	if _, err := s.CancelSurgery(ctx, who("doctor"), id, "x"); !errors.As(err, &ve) {
		t.Errorf("short reason: %v", err)
	}
	if _, err := s.CancelSurgery(ctx, who("nurse"), id, "Patient has fever"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("nurse cancel: %v", err)
	}
	if _, err := s.SetSurgeryTeam(ctx, who("staff"), id, "a", "b"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff team: %v", err)
	}
	if _, err := s.Surgeries(ctx, who("finance"), domain.SurgeryFilter{}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance list: %v", err)
	}
	if _, err := s.StartSurgery(ctx, who("doctor"), "not-a-uuid"); !errors.Is(err, domain.ErrSurgeryNotFound) {
		t.Errorf("bad id: %v", err)
	}
	_ = service.SurgeryList{}
}
