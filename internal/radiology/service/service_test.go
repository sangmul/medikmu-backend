package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/radiology/domain"
	"github.com/sangmul/medikmu-backend/internal/radiology/service"
)

const stayID = "0192b200-0000-7000-8000-000000000001"

type fakeStore struct {
	domain.Store
	orders  map[string]domain.Order
	created []domain.NewOrder
}

func (f *fakeStore) Create(_ context.Context, _ string, n domain.NewOrder) (domain.Order, error) {
	f.created = append(f.created, n)
	o := domain.Order{ID: "0192d100-0000-7000-8000-000000000001", AdmissionID: n.AdmissionID, PatientID: n.PatientID, PatientName: n.PatientName, Bed: n.Bed, ExamCode: n.Exam.Code, Exam: n.Exam.Label,
		Modality: n.Exam.Modality, Status: n.Status, Pregnant: n.Pregnant, PregnancyOverride: n.PregnancyOverride}
	f.orders[o.ID] = o
	return o, nil
}
func (f *fakeStore) Get(_ context.Context, _, id string) (domain.Order, error) {
	o, ok := f.orders[id]
	if !ok {
		return domain.Order{}, domain.ErrOrderNotFound
	}
	return o, nil
}
func (f *fakeStore) Take(_ context.Context, _, id string, now time.Time) (domain.Order, error) {
	o := f.orders[id]
	o.Status, o.TakenAt, o.SentAt = domain.StatusWaiting, &now, &now
	f.orders[id] = o
	return o, nil
}
func (f *fakeStore) Report(_ context.Context, _, id string, r domain.Report) (domain.Order, error) {
	o := f.orders[id]
	o.Status, o.Report = domain.StatusReported, &r
	f.orders[id] = o
	return o, nil
}
func (f *fakeStore) Resend(_ context.Context, _, id string, now time.Time) (domain.Order, error) {
	o := f.orders[id]
	o.SentAt = &now
	return o, nil
}
func (f *fakeStore) List(context.Context, string, domain.Filter, *time.Location) ([]domain.Order, string, error) {
	return []domain.Order{}, "", nil
}
func (f *fakeStore) Summary(context.Context, string, time.Time, *time.Location) (domain.Summary, error) {
	return domain.Summary{}, nil
}

type fakeStays struct {
	active  bool
	closed  bool
	charges []domain.Charge
	notes   []string
}

func (f *fakeStays) Stay(_ context.Context, _, id string) (domain.Stay, error) {
	return domain.Stay{ID: id, Name: "Aisyah", Bed: "A-03", PatientID: "", Active: f.active}, nil
}
func (f *fakeStays) Charge(_ context.Context, _ domain.Actor, _ string, c domain.Charge) error {
	if f.closed {
		return domain.ErrBillClosed
	}
	f.charges = append(f.charges, c)
	return nil
}
func (f *fakeStays) Note(_ context.Context, _, _, _, text string) error {
	f.notes = append(f.notes, text)
	return nil
}

type fakeStaff struct{}

func (fakeStaff) Name(context.Context, string, string) (string, bool, error) {
	return "Ns. Wulan", true, nil
}

type fakeAudit struct{ actions []string }

func (f *fakeAudit) Record(_ context.Context, e audit.Entry) error {
	f.actions = append(f.actions, e.Action)
	return nil
}

func who(role string) authctx.Principal {
	return authctx.Principal{UserID: "u1", FacilityID: "f1", Role: role}
}

func newSvc(active bool) (*service.Service, *fakeStore, *fakeStays, *fakeAudit) {
	st := &fakeStore{orders: map[string]domain.Order{}}
	stays := &fakeStays{active: active}
	au := &fakeAudit{}
	now := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	return service.New(st, stays, fakeStaff{}, au, service.WithClock(func() time.Time { return now })), st, stays, au
}

func TestCreateRules(t *testing.T) {
	ctx := context.Background()
	future := time.Date(2026, 10, 22, 3, 0, 0, 0, time.UTC)
	past := time.Date(2026, 10, 20, 3, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		role   string
		in     service.OrderInput
		err    error
		status string
	}{
		{"stay order, now", "doctor", service.OrderInput{AdmissionID: stayID, ExamCode: "chest_xray", Reason: "Cough, rule out pneumonia"}, nil, domain.StatusOrdered},
		{"stay order, future", "doctor", service.OrderInput{AdmissionID: stayID, ExamCode: "chest_xray", Reason: "Cough", ScheduledAt: &future}, nil, domain.StatusScheduled},
		{"past time is ordered", "doctor", service.OrderInput{AdmissionID: stayID, ExamCode: "chest_xray", Reason: "Cough", ScheduledAt: &past}, nil, domain.StatusOrdered},
		{"walk-in with a name", "doctor", service.OrderInput{PatientName: "Pak Slamet", ExamCode: "abdominal_us", Reason: "Pain"}, nil, domain.StatusOrdered},
		{"nurse cannot order", "nurse", service.OrderInput{AdmissionID: stayID, ExamCode: "chest_xray", Reason: "Cough"}, domain.ErrForbidden, ""},
		{"unknown exam", "doctor", service.OrderInput{AdmissionID: stayID, ExamCode: "mri", Reason: "Cough"}, domain.ErrExamNotFound, ""},
		{"no patient", "doctor", service.OrderInput{ExamCode: "chest_xray", Reason: "Cough"}, domain.ErrPatientRequired, ""},
		{"pregnant xray needs a reason", "doctor", service.OrderInput{AdmissionID: stayID, ExamCode: "chest_xray", Reason: "Cough", Pregnant: true}, domain.ErrPregnancyOverride, ""},
		{"pregnant xray with a reason", "doctor", service.OrderInput{AdmissionID: stayID, ExamCode: "chest_xray", Reason: "Cough", Pregnant: true, PregnancyOverride: "Life-threatening"}, nil, domain.StatusOrdered},
		{"pregnant ultrasound needs none", "doctor", service.OrderInput{AdmissionID: stayID, ExamCode: "obstetric_us", Reason: "Check", Pregnant: true}, nil, domain.StatusOrdered},
		{"short reason", "doctor", service.OrderInput{AdmissionID: stayID, ExamCode: "chest_xray", Reason: "ab"}, &domain.ValidationError{}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, st, _, au := newSvc(true)
			o, err := s.Create(ctx, who(tc.role), tc.in)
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
			if err != nil {
				if len(st.created) != 0 {
					t.Fatal("a refused order was stored")
				}
				return
			}
			if o.Status != tc.status || len(au.actions) != 1 || au.actions[0] != "radiology.order" {
				t.Fatalf("status=%s audit=%v", o.Status, au.actions)
			}
		})
	}
}

func TestCreateOnDischargedStay(t *testing.T) {
	s, _, _, _ := newSvc(false)
	if _, err := s.Create(context.Background(), who("doctor"), service.OrderInput{AdmissionID: stayID, ExamCode: "chest_xray", Reason: "Cough"}); !errors.Is(err, domain.ErrNotAdmitted) {
		t.Fatalf("err = %v", err)
	}
}

func seed(st *fakeStore, status, adm string) string {
	id := "0192d100-0000-7000-8000-0000000000aa"
	st.orders[id] = domain.Order{ID: id, AdmissionID: adm, ExamCode: "chest_xray", Exam: "Chest X-ray", Status: status}
	return id
}

func TestTakeBillsActiveStay(t *testing.T) {
	ctx := context.Background()
	s, st, stays, au := newSvc(true)
	id := seed(st, domain.StatusScheduled, stayID)
	o, err := s.Take(ctx, who("staff"), id)
	if err != nil || o.Status != domain.StatusWaiting || o.TakenAt == nil {
		t.Fatalf("take = %+v err=%v", o, err)
	}
	if len(stays.charges) != 1 || stays.charges[0].Amount != 180000 || stays.charges[0].Kind != "lab" || stays.charges[0].SourceID != "radiology:"+id {
		t.Fatalf("charges = %+v", stays.charges)
	}
	if len(stays.notes) != 1 || stays.notes[0] != "Chest X-ray taken." || au.actions[len(au.actions)-1] != "radiology.take" {
		t.Fatalf("notes=%v audit=%v", stays.notes, au.actions)
	}
	if _, err := s.Take(ctx, who("nurse"), id); !errors.Is(err, domain.ErrAlreadyTaken) {
		t.Fatalf("taking twice: %v", err)
	}
}

func TestTakeClosedBillLeavesOrderUntaken(t *testing.T) {
	s, st, stays, _ := newSvc(true)
	stays.closed = true
	id := seed(st, domain.StatusOrdered, stayID)
	if _, err := s.Take(context.Background(), who("nurse"), id); !errors.Is(err, domain.ErrBillClosed) {
		t.Fatalf("err = %v", err)
	}
	if st.orders[id].Status != domain.StatusOrdered {
		t.Fatalf("status = %s: the exam must not be marked taken", st.orders[id].Status)
	}
}

func TestTakeWithoutActiveStayIsNotBilled(t *testing.T) {
	s, st, stays, _ := newSvc(false)
	id := seed(st, domain.StatusOrdered, stayID)
	if _, err := s.Take(context.Background(), who("doctor"), id); err != nil {
		t.Fatal(err)
	}
	if len(stays.charges) != 0 || len(stays.notes) != 0 {
		t.Fatalf("charges=%v notes=%v", stays.charges, stays.notes)
	}
	s2, st2, stays2, _ := newSvc(true)
	walkin := seed(st2, domain.StatusOrdered, "")
	if _, err := s2.Take(context.Background(), who("doctor"), walkin); err != nil || len(stays2.charges) != 0 {
		t.Fatalf("walk-in: %v %v", err, stays2.charges)
	}
}

func TestReportRules(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		role   string
		status string
		in     service.ReportInput
		err    error
	}{
		{"ok", "doctor", domain.StatusWaiting, service.ReportInput{Text: "No consolidation. Heart size normal."}, nil},
		{"critical with a name", "doctor", domain.StatusWaiting, service.ReportInput{Text: "Large pleural effusion on the right.", Critical: true, PhonedTo: "Ns. Wulan"}, nil},
		{"nurse cannot report", "nurse", domain.StatusWaiting, service.ReportInput{Text: "No consolidation. Heart size normal."}, domain.ErrForbidden},
		{"too short", "doctor", domain.StatusWaiting, service.ReportInput{Text: "Normal"}, domain.ErrReportTooShort},
		{"critical needs who", "doctor", domain.StatusWaiting, service.ReportInput{Text: "Large pleural effusion on the right.", Critical: true, PhonedTo: "ab"}, domain.ErrCriticalPhone},
		{"image not taken", "doctor", domain.StatusScheduled, service.ReportInput{Text: "No consolidation. Heart size normal."}, domain.ErrImageNotTaken},
		{"already reported", "doctor", domain.StatusReported, service.ReportInput{Text: "No consolidation. Heart size normal."}, domain.ErrAlreadyReported},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, st, stays, au := newSvc(true)
			id := seed(st, tc.status, stayID)
			o, err := s.Report(ctx, who(tc.role), id, tc.in)
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if err == nil {
				if o.Report == nil || o.Report.By != "Ns. Wulan" || len(stays.notes) != 1 || au.actions[len(au.actions)-1] != "radiology.report" {
					t.Fatalf("report = %+v notes=%v audit=%v", o.Report, stays.notes, au.actions)
				}
				if !tc.in.Critical && o.Report.PhonedTo != "" {
					t.Fatal("phoned_to only kept for critical findings")
				}
			} else if st.orders[id].Report != nil {
				t.Fatal("a refused report was stored")
			}
		})
	}
}

func TestReadsAreAuditedAndRoleChecked(t *testing.T) {
	ctx := context.Background()
	s, _, _, au := newSvc(true)
	if _, err := s.List(ctx, who("doctor"), domain.Filter{}); err != nil || len(au.actions) != 1 || au.actions[0] != "radiology.list" {
		t.Fatalf("list audit = %v err=%v", au.actions, err)
	}
	for _, role := range []string{"finance", "pharmacist"} {
		if _, err := s.List(ctx, who(role), domain.Filter{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s list: %v", role, err)
		}
		if _, err := s.ExamTypes(ctx, who(role)); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s exam types: %v", role, err)
		}
	}
	if ex, err := s.ExamTypes(ctx, who("staff")); err != nil || len(ex) != 5 {
		t.Fatalf("exam types: %v %v", ex, err)
	}
	if _, err := s.Take(ctx, who("nurse"), "bad-id"); !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("bad id: %v", err)
	}
	if _, err := s.Resend(ctx, who("admin"), stayID); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("admin resend: %v", err)
	}
}
