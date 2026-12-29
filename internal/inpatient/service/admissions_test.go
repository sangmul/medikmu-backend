package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
)

const (
	admID   = "0192b200-0000-7000-8000-000000000001"
	docID   = "0192f000-0000-7000-8000-000000000020"
	nurseID = "0192f000-0000-7000-8000-000000000021"
	patID   = "0192f700-0000-7000-8000-000000000001"
)

type fakeAdm struct {
	domain.AdmissionStore // unimplemented methods panic: the test must not reach them
	admitted              *domain.AdmitRecord
	listed                domain.ListFilter
	signed                bool
}

func (f *fakeAdm) Admit(_ context.Context, fid string, r domain.AdmitRecord) (domain.Admission, error) {
	f.admitted = &r
	return domain.Admission{ID: admID, Number: "RI-26-001", PatientID: r.PatientID, Name: r.Name, Status: domain.Admitted, AdmittedAt: r.Now, Diagnosis: r.Diagnosis, BedID: r.BedID}, nil
}
func (f *fakeAdm) Get(_ context.Context, _, id string) (domain.Admission, error) {
	return domain.Admission{ID: id, Status: domain.Admitted, AdmittedAt: time.Now()}, nil
}
func (f *fakeAdm) List(_ context.Context, _ string, fl domain.ListFilter) ([]domain.Admission, string, error) {
	f.listed = fl
	return []domain.Admission{{ID: admID, Diagnosis: "Dengue", AdmittedAt: time.Now(), Status: domain.Admitted}}, "", nil
}
func (f *fakeAdm) SignRound(context.Context, string, string, string, string, string, int, domain.RoundInput, time.Time) (domain.Round, error) {
	f.signed = true
	return domain.Round{ID: "r1", Status: "signed"}, nil
}
func (f *fakeAdm) AddOrder(context.Context, string, string, string, string, string, string, string, time.Time) (domain.Order, error) {
	return domain.Order{ID: "o1"}, nil
}
func (f *fakeAdm) AddNote(_ context.Context, _, _, by, text string, at time.Time) (domain.Event, error) {
	return domain.Event{By: by, Text: text, At: at}, nil
}

type fakeStaff map[string]domain.StaffMember

func (s fakeStaff) Member(_ context.Context, _, id string) (domain.StaffMember, bool, error) {
	m, ok := s[id]
	return m, ok, nil
}

type fakePatients struct{ err error }

func (p fakePatients) Snapshot(_ context.Context, _, _, _, id string) (domain.Snapshot, error) {
	if p.err != nil {
		return domain.Snapshot{}, p.err
	}
	return domain.Snapshot{PatientID: id, Name: "Aisyah Putri", Age: "4 yr", Sex: "F", Allergies: []string{"Penicillin"}}, nil
}

type settingsStore struct {
	fakeStore
	set domain.Settings
}

func (s *settingsStore) Settings(_ context.Context, fid string) (domain.Settings, error) {
	s.set.FacilityID = fid
	return s.set, nil
}

func admSvc(set domain.Settings, adm *fakeAdm, au *fakeAudit, p fakePatients) *service.Service {
	staff := fakeStaff{docID: {ID: docID, Name: "dr. Rina Hartono", Role: "doctor"}, nurseID: {ID: nurseID, Name: "Ns. Wulan", Role: "nurse"}, "u1": {ID: "u1", Name: "Actor", Role: "admin"}}
	return service.New(&settingsStore{set: set}, fakeFacilities{"clinic"}, au, service.WithAdmissions(adm, staff, p))
}

var openSettings = domain.Settings{Enabled: true, BedCount: 12, OnDutyConfirmed: true}

func validAdmit() domain.AdmitInput {
	return domain.AdmitInput{PatientID: patID, Source: domain.SourceEmergency, Diagnosis: "Dengue fever, day 4", DoctorID: docID, BedID: bedID}
}

func TestAdmitRuleOrder(t *testing.T) {
	tests := []struct {
		name string
		set  domain.Settings
		in   func(*domain.AdmitInput)
		want error
	}{
		{"not enabled comes first", domain.Settings{BedCount: 12, OnDutyConfirmed: true}, func(i *domain.AdmitInput) { i.Diagnosis = "" }, domain.ErrNotEnabled},
		{"no beds", domain.Settings{Enabled: true, OnDutyConfirmed: true}, func(i *domain.AdmitInput) { i.Diagnosis = "" }, domain.ErrNoBeds},
		{"no duty doctor", domain.Settings{Enabled: true, BedCount: 3}, func(i *domain.AdmitInput) { i.Diagnosis = "" }, domain.ErrNoDutyDoctor},
		{"all good", openSettings, func(*domain.AdmitInput) {}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := validAdmit()
			tc.in(&in)
			_, err := admSvc(tc.set, &fakeAdm{}, &fakeAudit{}, fakePatients{}).Admit(context.Background(), who("nurse"), in)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestAdmitValidation(t *testing.T) {
	tests := []struct {
		name  string
		mod   func(*domain.AdmitInput)
		field string
	}{
		{"short diagnosis", func(i *domain.AdmitInput) { i.Diagnosis = " ab " }, "diagnosis"},
		{"bad source", func(i *domain.AdmitInput) { i.Source = "walk" }, "source"},
		{"nurse is not a doctor", func(i *domain.AdmitInput) { i.DoctorID = nurseID }, "doctor_user_id"},
		{"unknown doctor", func(i *domain.AdmitInput) { i.DoctorID = "0192f000-0000-7000-8000-0000000000ff" }, "doctor_user_id"},
		{"unregistered needs name", func(i *domain.AdmitInput) { i.PatientID, i.Age, i.Sex = "", "4 years", "F" }, "name"},
		{"unregistered needs age", func(i *domain.AdmitInput) { i.PatientID, i.Name, i.Sex = "", "Budi", "F" }, "age"},
		{"unregistered needs sex", func(i *domain.AdmitInput) { i.PatientID, i.Name, i.Age, i.Sex = "", "Budi", "4 years", "X" }, "sex"},
		{"bad bed id", func(i *domain.AdmitInput) { i.BedID = "A-01" }, "bed_id"},
		{"bad patient id", func(i *domain.AdmitInput) { i.PatientID = "nope" }, "patient_id"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := validAdmit()
			tc.mod(&in)
			adm := &fakeAdm{}
			_, err := admSvc(openSettings, adm, &fakeAudit{}, fakePatients{}).Admit(context.Background(), who("doctor"), in)
			var ve *domain.ValidationError
			if !errors.As(err, &ve) || ve.Fields[tc.field] == "" || adm.admitted != nil {
				t.Fatalf("err = %v admitted=%v, want a validation error on %s", err, adm.admitted, tc.field)
			}
		})
	}
}

func TestAdmitCopiesPatientAndAudits(t *testing.T) {
	adm, au := &fakeAdm{}, &fakeAudit{}
	v, err := admSvc(openSettings, adm, au, fakePatients{}).Admit(context.Background(), who("nurse"), validAdmit())
	if err != nil {
		t.Fatal(err)
	}
	r := adm.admitted
	if r.Name != "Aisyah Putri" || r.DoctorName != "dr. Rina Hartono" || r.ByName != "Actor" || r.MaxActive != 12 || r.Year != r.Now.In(time.FixedZone("", 7*3600)).Year() {
		t.Fatalf("record = %+v", r)
	}
	if len(v.Allergies) != 1 || len(au.actions) != 1 || au.actions[0] != "inpatient.admit" {
		t.Fatalf("view = %+v audit = %v", v, au.actions)
	}
	// Capacity is the lower of 30 and the bed count.
	big := openSettings
	big.BedCount = 30
	if _, err := admSvc(big, adm, au, fakePatients{}).Admit(context.Background(), who("nurse"), validAdmit()); err != nil || adm.admitted.MaxActive != 30 {
		t.Fatalf("max active = %d err=%v", adm.admitted.MaxActive, err)
	}
	if _, err := admSvc(openSettings, adm, au, fakePatients{err: domain.ErrPatientNotFound}).Admit(context.Background(), who("nurse"), validAdmit()); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Fatalf("foreign patient: %v", err)
	}
	if _, err := admSvc(openSettings, adm, &fakeAudit{fail: true}, fakePatients{}).Admit(context.Background(), who("nurse"), validAdmit()); err == nil {
		t.Fatal("audit failure must fail the admission")
	}
}

func TestAdmissionRoles(t *testing.T) {
	ctx := context.Background()
	rounds := domain.RoundInput{S: "abc", O: "abc", A: "abc", P: "abc"}
	tests := []struct {
		name string
		role string
		call func(*service.Service) error
		ok   bool
	}{
		{"staff cannot admit", "staff", func(s *service.Service) error { _, err := s.Admit(ctx, who("staff"), validAdmit()); return err }, false},
		{"pharmacist cannot admit", "pharmacist", func(s *service.Service) error { _, err := s.Admit(ctx, who("pharmacist"), validAdmit()); return err }, false},
		{"staff cannot read a chart", "staff", func(s *service.Service) error { _, err := s.Get(ctx, who("staff"), admID); return err }, false},
		{"finance cannot read a chart", "finance", func(s *service.Service) error { _, err := s.Get(ctx, who("finance"), admID); return err }, false},
		{"nurse cannot create orders", "nurse", func(s *service.Service) error {
			_, err := s.AddOrder(ctx, who("nurse"), admID, "diet", "Soft diet", "")
			return err
		}, false},
		{"doctor creates orders", "doctor", func(s *service.Service) error {
			_, err := s.AddOrder(ctx, who("doctor"), admID, "diet", "Soft diet", "")
			return err
		}, true},
		{"nurse cannot sign a round", "nurse", func(s *service.Service) error { _, err := s.SignRound(ctx, who("nurse"), admID, rounds); return err }, false},
		{"admin cannot sign a round", "admin", func(s *service.Service) error { _, err := s.SignRound(ctx, who("admin"), admID, rounds); return err }, false},
		{"doctor signs a round", "doctor", func(s *service.Service) error { _, err := s.SignRound(ctx, who("doctor"), admID, rounds); return err }, true},
		{"nurse writes a note", "nurse", func(s *service.Service) error {
			_, err := s.AddNote(ctx, who("nurse"), admID, "Vomited once")
			return err
		}, true},
		{"nurse cannot patch", "nurse", func(s *service.Service) error {
			d := "Dengue"
			_, err := s.Update(ctx, who("nurse"), admID, service.UpdateInput{Diagnosis: &d})
			return err
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call(admSvc(openSettings, &fakeAdm{}, &fakeAudit{}, fakePatients{}))
			if tc.ok && err != nil {
				t.Fatalf("unexpected %v", err)
			}
			if !tc.ok && !errors.Is(err, domain.ErrForbidden) {
				t.Fatalf("err = %v, want forbidden", err)
			}
		})
	}
}

func TestSignRoundNeedsCompleteSOAP(t *testing.T) {
	adm := &fakeAdm{}
	s := admSvc(openSettings, adm, &fakeAudit{}, fakePatients{})
	var inc *domain.RoundIncompleteError
	_, err := s.SignRound(context.Background(), who("doctor"), admID, domain.RoundInput{S: "abc", O: "abc", A: "ab", P: "abc"})
	if !errors.As(err, &inc) || inc.Field != "a" || adm.signed {
		t.Fatalf("err = %v signed=%v", err, adm.signed)
	}
	var ve *domain.ValidationError
	if _, err := s.SignRound(context.Background(), who("doctor"), admID, domain.RoundInput{S: "abc", O: "abc", A: "abc", P: "abc", Orders: []string{"x"}}); !errors.As(err, &ve) {
		t.Fatalf("unknown order code: %v", err)
	}
}

func TestStaffAndFinanceListHasNoDiagnosis(t *testing.T) {
	for _, role := range []string{"staff", "finance", "doctor"} {
		adm, au := &fakeAdm{}, &fakeAudit{}
		page, err := admSvc(openSettings, adm, au, fakePatients{}).List(context.Background(), who(role), domain.ListFilter{})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("%s: %v", role, err)
		}
		if hide := page.Items[0].HideClinical; hide != (role != "doctor") {
			t.Errorf("%s: HideClinical = %v", role, hide)
		}
		if adm.listed.Status != domain.Admitted || adm.listed.Limit != 50 || len(au.actions) != 1 {
			t.Errorf("%s: defaults %+v audit %v", role, adm.listed, au.actions)
		}
	}
	var ve *domain.ValidationError
	if _, err := admSvc(openSettings, &fakeAdm{}, &fakeAudit{}, fakePatients{}).List(context.Background(), who("doctor"), domain.ListFilter{Status: "x", Ward: "Z"}); !errors.As(err, &ve) || len(ve.Fields) != 2 {
		t.Fatalf("filter validation: %v", err)
	}
	var _ audit.Recorder = &fakeAudit{}
}

func TestVitalsInput(t *testing.T) {
	s := admSvc(openSettings, &fakeAdm{}, &fakeAudit{}, fakePatients{})
	if _, err := s.AddVitals(context.Background(), who("nurse"), admID, domain.VitalInput{Note: "x"}); !errors.Is(err, domain.ErrNoReadings) {
		t.Fatalf("empty: %v", err)
	}
	hr := 300
	var ve *domain.ValidationError
	if _, err := s.AddVitals(context.Background(), who("nurse"), admID, domain.VitalInput{HR: &hr}); !errors.As(err, &ve) || ve.Fields["hr"] == "" {
		t.Fatalf("bounds: %v", err)
	}
	if _, err := s.AddNote(context.Background(), who("nurse"), admID, "ab"); !errors.As(err, &ve) {
		t.Fatalf("short note: %v", err)
	}
}
