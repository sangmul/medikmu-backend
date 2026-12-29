package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
)

type fakeDuty struct{ on bool }

func (f fakeDuty) OnDuty(context.Context, string, time.Time) (bool, error) { return f.on, nil }

func TestRosterSupplementsTheDutyConfirmation(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		manual, roster bool
		want           error
	}{
		"manual confirmation only": {true, false, nil},
		"roster only":              {false, true, nil},
		"neither":                  {false, false, domain.ErrNoDutyDoctor},
		"both":                     {true, true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			set := domain.Settings{Enabled: true, BedCount: 12, OnDutyConfirmed: tc.manual}
			staff := fakeStaff{docID: {ID: docID, Name: "dr. Rina", Role: "doctor"}, "u1": {ID: "u1", Name: "Actor", Role: "admin"}}
			s := service.New(&settingsStore{set: set}, fakeFacilities{"clinic"}, &fakeAudit{}, service.WithAdmissions(&fakeAdm{}, staff, fakePatients{}), service.WithDuty(fakeDuty{tc.roster}))
			_, err := s.Admit(ctx, who("admin"), validAdmit())
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

type fakeRefs struct {
	fakeAdm
	created []domain.NewReferral
	status  string
	accept  *domain.AdmitRecord
}

func (f *fakeRefs) Get(_ context.Context, _, id string) (domain.Admission, error) {
	st := domain.Admitted
	if f.status != "" {
		st = f.status
	}
	return domain.Admission{ID: id, Name: "Aisyah", Age: "4 years", Sex: "F", Status: st}, nil
}
func (f *fakeRefs) CreateReferral(_ context.Context, _ string, n domain.NewReferral) (domain.Referral, error) {
	f.created = append(f.created, n)
	return domain.Referral{ID: "r1", Direction: n.Direction, AdmissionID: n.AdmissionID, Letter: n.Letter, Status: domain.RefLetterSent}, nil
}
func (f *fakeRefs) Referral(_ context.Context, _, id string) (domain.Referral, error) {
	return domain.Referral{ID: id}, nil
}
func (f *fakeRefs) AcceptReferral(_ context.Context, _, id string, r domain.AdmitRecord) (domain.Referral, domain.Admission, error) {
	f.accept = &r
	return domain.Referral{ID: id, Status: domain.RefAccepted}, domain.Admission{ID: admID, Status: domain.Admitted}, nil
}
func (f *fakeRefs) HospitalAccepts(_ context.Context, _, id, by string, _ time.Time) (domain.Referral, error) {
	return domain.Referral{ID: id, AcceptedBy: by}, nil
}

func refSvc(adm *fakeRefs, set domain.Settings) (*service.Service, *fakeAudit) {
	au := &fakeAudit{}
	staff := fakeStaff{docID: {ID: docID, Name: "dr. Rina Hartono", Role: "doctor"}, nurseID: {ID: nurseID, Name: "Ns. Wulan", Role: "nurse"}, "u1": {ID: "u1", Name: "Actor", Role: "doctor"}}
	return service.New(&settingsStore{set: set}, fakeFacilities{"clinic"}, au, service.WithAdmissions(adm, staff, fakePatients{})), au
}

func outgoingIn() service.OutgoingInput {
	return service.OutgoingInput{AdmissionID: admID, Reason: "Needs PICU", Facility: "RSUD Kota Bandung", Urgent: true, Letter: domain.Letter{Diagnosis: "Severe dengue"}}
}

func TestCreateOutgoingRules(t *testing.T) {
	ctx := context.Background()
	t.Run("a doctor sends it, the stay gives the patient and the doctor signs", func(t *testing.T) {
		adm := &fakeRefs{}
		s, au := refSvc(adm, openSettings)
		r, err := s.CreateOutgoing(ctx, who("doctor"), outgoingIn())
		if err != nil || r.Letter.SignedBy != "Actor" || adm.created[0].PatientName != "Aisyah" || adm.created[0].Sex != "F" || len(au.actions) != 1 || au.actions[0] != "referral.create" {
			t.Fatalf("r = %+v created=%+v audit=%v err=%v", r, adm.created, au.actions, err)
		}
	})
	for _, role := range []string{"nurse", "admin", "staff", "finance"} {
		s, _ := refSvc(&fakeRefs{}, openSettings)
		if _, err := s.CreateOutgoing(ctx, who(role), outgoingIn()); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s sending a letter: %v", role, err)
		}
	}
	s, _ := refSvc(&fakeRefs{status: domain.Discharged}, openSettings)
	if _, err := s.CreateOutgoing(ctx, who("doctor"), outgoingIn()); !errors.Is(err, domain.ErrNotAdmitted) {
		t.Errorf("discharged stay: %v", err)
	}
	s, _ = refSvc(&fakeRefs{}, openSettings)
	var ve *domain.ValidationError
	for field, mut := range map[string]func(*service.OutgoingInput){
		"facility":         func(i *service.OutgoingInput) { i.Facility = " " },
		"reason":           func(i *service.OutgoingInput) { i.Reason = "ab" },
		"letter.diagnosis": func(i *service.OutgoingInput) { i.Letter.Diagnosis = "ab" },
		"patient_name":     func(i *service.OutgoingInput) { i.AdmissionID = "" },
	} {
		in := outgoingIn()
		mut(&in)
		if _, err := s.CreateOutgoing(ctx, who("doctor"), in); !errors.As(err, &ve) || ve.Fields[field] == "" {
			t.Errorf("%s: %v", field, err)
		}
	}
}

func TestReferralRolesAndValidation(t *testing.T) {
	ctx := context.Background()
	id := "0192e100-0000-7000-8000-000000000001"
	s, _ := refSvc(&fakeRefs{}, openSettings)
	var ve *domain.ValidationError
	if _, err := s.HospitalAccepts(ctx, who("doctor"), id, "dr"); !errors.As(err, &ve) {
		t.Errorf("short name: %v", err)
	}
	if _, err := s.HospitalAccepts(ctx, who("doctor"), id, "dr. Hasan"); err != nil {
		t.Errorf("accepts: %v", err)
	}
	for name, call := range map[string]func(role string) error{
		"accepts by staff":   func(r string) error { _, err := s.HospitalAccepts(ctx, who(r), id, "dr. Hasan"); return err },
		"summary by a nurse": func(r string) error { _, err := s.AddSummary(ctx, who(r), id, "Admitted to PICU"); return err },
		"cancel by a nurse":  func(r string) error { _, err := s.CancelOutgoing(ctx, who(r), id); return err },
		"accept by a nurse":  func(r string) error { _, err := s.AcceptIncoming(ctx, who(r), id, bedID, docID); return err },
		"decline by a nurse": func(r string) error { _, err := s.DeclineIncoming(ctx, who(r), id, "No bed"); return err },
		"checks by staff":    func(r string) error { _, err := s.SetChecks(ctx, who(r), id, domain.RefChecks{}); return err },
		"list by finance":    func(r string) error { _, err := s.Referrals(ctx, who(r), domain.ReferralFilter{}); return err },
	} {
		role := map[string]string{"accepts by staff": "staff", "summary by a nurse": "nurse", "cancel by a nurse": "nurse", "accept by a nurse": "nurse", "decline by a nurse": "nurse", "checks by staff": "staff", "list by finance": "finance"}[name]
		if err := call(role); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.AddSummary(ctx, who("doctor"), id, "ab"); !errors.As(err, &ve) {
		t.Errorf("short summary: %v", err)
	}
	if _, err := s.DeclineIncoming(ctx, who("doctor"), id, "ab"); !errors.As(err, &ve) {
		t.Errorf("short reason: %v", err)
	}
	if _, err := s.Dispatch(ctx, who("nurse"), id, domain.Ambulance{Driver: "Pak Dedi"}); !errors.As(err, &ve) || ve.Fields["plate"] == "" {
		t.Errorf("plate required: %v", err)
	}
	if _, err := s.Arrived(ctx, who("staff"), id); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff arrived: %v", err)
	}
}

func TestAcceptIncomingAppliesAdmissionRules(t *testing.T) {
	ctx := context.Background()
	id := "0192e100-0000-7000-8000-000000000002"
	for name, tc := range map[string]struct {
		set  domain.Settings
		want error
	}{
		"inpatient not enabled": {domain.Settings{BedCount: 12, OnDutyConfirmed: true}, domain.ErrNotEnabled},
		"no duty doctor":        {domain.Settings{Enabled: true, BedCount: 12}, domain.ErrNoDutyDoctor},
		"all good":              {openSettings, nil},
	} {
		t.Run(name, func(t *testing.T) {
			adm := &fakeRefs{}
			s, au := refSvc(adm, tc.set)
			res, err := s.AcceptIncoming(ctx, who("doctor"), id, bedID, docID)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if err != nil {
				if adm.accept != nil {
					t.Fatal("a refused accept reached the store")
				}
				return
			}
			if res.Admission.ID != admID || adm.accept.DoctorName != "dr. Rina Hartono" || adm.accept.MaxActive != 12 {
				t.Fatalf("record = %+v", adm.accept)
			}
			var admit, ref bool
			for _, a := range au.actions {
				admit = admit || a == "inpatient.admit"
				ref = ref || a == "referral.accept"
			}
			if !admit || !ref {
				t.Fatalf("audit = %v", au.actions)
			}
		})
	}
	s, _ := refSvc(&fakeRefs{}, openSettings)
	var ve *domain.ValidationError
	if _, err := s.AcceptIncoming(ctx, who("doctor"), id, bedID, nurseID); !errors.As(err, &ve) || ve.Fields["doctor_user_id"] == "" {
		t.Fatalf("a nurse as the doctor: %v", err)
	}
}
