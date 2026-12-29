package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/emergency/domain"
	"github.com/sangmul/medikmu-backend/internal/emergency/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	caseID = "0192c900-0000-7000-8000-000000000001"
	patID  = "0192f700-0000-7000-8000-000000000099"
)

func iv(v int) *int { return &v }

type fakeStore struct {
	domain.Store
	registered []domain.NewCase
	c          domain.Case
	triage     int
	listed     domain.ListFilter
	rows       []domain.Row
	exportRows []domain.ExportRow
	readingErr error
}

func (f *fakeStore) Register(_ context.Context, _ string, n domain.NewCase) (domain.Case, error) {
	f.registered = append(f.registered, n)
	return domain.Case{ID: caseID, Number: "ER-26-001", PatientID: n.PatientID, Name: n.Name, Age: n.Age, Sex: n.Sex, Triage: n.Triage, Status: domain.Waiting, ArrivedAt: n.Now}, nil
}
func (f *fakeStore) Get(context.Context, string, string) (domain.Case, error) { return f.c, nil }
func (f *fakeStore) List(_ context.Context, _ string, fl domain.ListFilter) ([]domain.Row, string, error) {
	f.listed = fl
	return f.rows, "", nil
}
func (f *fakeStore) AddReading(_ context.Context, _, _ string, r domain.Reading) (domain.Reading, int, error) {
	return r, f.triage, f.readingErr
}
func (f *fakeStore) Export(context.Context, string, time.Time, time.Time) ([]domain.ExportRow, error) {
	return f.exportRows, nil
}
func (f *fakeStore) Close(_ context.Context, _, _ string, c domain.CloseRecord) (domain.Case, error) {
	return domain.Case{ID: caseID, Status: c.Kind, Outcome: &domain.Outcome{Kind: c.Kind, Text: c.Text, Destination: c.Destination, Transport: c.Transport}}, nil
}

type fakePatients struct{ err error }

func (p fakePatients) Snapshot(_ context.Context, _, _, _, id string) (domain.Snapshot, error) {
	if p.err != nil {
		return domain.Snapshot{}, p.err
	}
	return domain.Snapshot{PatientID: id, Name: "Budi Santoso", Age: "46 years", Sex: "male?"}, nil
}

type fakeStaff struct{}

func (fakeStaff) Name(context.Context, string, string) (string, error) { return "Ns. Wulan", nil }

type fakeAudit struct {
	entries []audit.Entry
	err     error
}

func (f *fakeAudit) Record(_ context.Context, e audit.Entry) error {
	f.entries = append(f.entries, e)
	return f.err
}

func (f *fakeAudit) actions() []string {
	var out []string
	for _, e := range f.entries {
		out = append(out, e.Action)
	}
	return out
}

func who(role string) authctx.Principal {
	return authctx.Principal{UserID: "0192f000-0000-7000-8000-000000000020", FacilityID: "f1", Role: role}
}

var now = time.Date(2026, 10, 21, 7, 20, 0, 0, time.UTC)

func newSvc(st *fakeStore, p fakePatients) (*service.Service, *fakeAudit) {
	au := &fakeAudit{}
	return service.New(st, p, fakeStaff{}, au, service.WithClock(func() time.Time { return now })), au
}

func arrival() service.RegisterInput {
	return service.RegisterInput{Name: "Unknown male", Age: "about 40 years", Sex: "unknown", Arrival: "ambulance", Complaint: "Found unconscious after a crash", Triage: 1}
}

func TestRegisterValidation(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name  string
		mut   func(*service.RegisterInput)
		want  error
		field string
	}{
		{"ok", func(*service.RegisterInput) {}, nil, ""},
		{"no name and no patient", func(i *service.RegisterInput) { i.Name = " " }, domain.ErrNameRequired, ""},
		{"short complaint", func(i *service.RegisterInput) { i.Complaint = "ab" }, domain.ErrComplaint, ""},
		{"triage 0", func(i *service.RegisterInput) { i.Triage = 0 }, nil, "triage"},
		{"triage 6", func(i *service.RegisterInput) { i.Triage = 6 }, nil, "triage"},
		{"arrival", func(i *service.RegisterInput) { i.Arrival = "taxi" }, nil, "arrival"},
		{"sex", func(i *service.RegisterInput) { i.Sex = "X" }, nil, "sex"},
		{"spo2", func(i *service.RegisterInput) { i.Reading = &domain.Reading{SpO2: iv(20)} }, nil, "spo2"},
		{"gcs", func(i *service.RegisterInput) { i.Reading = &domain.Reading{GCS: iv(20)} }, nil, "gcs"},
		{"bp incomplete", func(i *service.RegisterInput) { i.Reading = &domain.Reading{BPSys: iv(120)} }, nil, "bp_dia"},
		{"systolic not above diastolic", func(i *service.RegisterInput) { i.Reading = &domain.Reading{BPSys: iv(70), BPDia: iv(80)} }, nil, "bp_sys"},
		{"patient id not a uuid", func(i *service.RegisterInput) { i.PatientID = "nope" }, domain.ErrPatientNotFound, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newSvc(&fakeStore{}, fakePatients{})
			in := arrival()
			tc.mut(&in)
			_, err := s.Register(ctx, who("nurse"), in)
			var ve *domain.ValidationError
			switch {
			case tc.field != "":
				if !errors.As(err, &ve) || ve.Fields[tc.field] == "" {
					t.Fatalf("err = %v", err)
				}
			case !errors.Is(err, tc.want):
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRegisterTriageTooLow(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		triage int
		low    bool
	}{"level 1 as hinted": {1, false}, "one below the hint is allowed": {2, false}, "two below the hint": {3, true}, "far below the hint": {5, true}} {
		t.Run(name, func(t *testing.T) {
			s, _ := newSvc(&fakeStore{}, fakePatients{})
			in := arrival()
			in.Triage = tc.triage
			in.Reading = &domain.Reading{SpO2: iv(88)}
			_, err := s.Register(ctx, who("nurse"), in)
			var low *domain.TriageTooLowError
			if tc.low != errors.As(err, &low) || (!tc.low && err != nil) {
				t.Fatalf("err = %v", err)
			}
			if tc.low && (low.Hint.Level != 1 || low.Hint.Why != "Oxygen under 90%") {
				t.Fatalf("hint = %+v", low.Hint)
			}
		})
	}
}

func TestRegisterCopiesThePatientAndAudits(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	s, au := newSvc(st, fakePatients{})
	in := arrival()
	in.PatientID, in.Name = patID, ""
	v, err := s.Register(ctx, who("staff"), in)
	if err != nil || v.Case.Name != "Budi Santoso" || st.registered[0].Name != "Budi Santoso" || st.registered[0].Sex != domain.SexUnknown || st.registered[0].Year != 2026 || st.registered[0].ByName != "Ns. Wulan" {
		t.Fatalf("v = %+v reg=%+v err=%v", v.Case, st.registered, err)
	}
	if len(au.entries) != 1 || au.entries[0].Action != "emergency.arrival" || au.entries[0].PatientID != patID || au.entries[0].ResourceID != caseID {
		t.Fatalf("audit = %+v", au.entries)
	}
	if _, err := newSvcErr(fakePatients{err: domain.ErrPatientNotFound}).Register(ctx, who("nurse"), in); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Fatalf("unknown patient: %v", err)
	}
	// A failed audit fails the request (fail closed).
	s2, au2 := newSvc(&fakeStore{}, fakePatients{})
	au2.err = errors.New("db down")
	if _, err := s2.Register(ctx, who("nurse"), arrival()); err == nil {
		t.Fatal("audit failure was swallowed")
	}
	for _, role := range []string{"finance", "pharmacist", ""} {
		if _, err := s.Register(ctx, who(role), arrival()); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%q registering: %v", role, err)
		}
	}
}

func newSvcErr(p fakePatients) *service.Service { s, _ := newSvc(&fakeStore{}, p); return s }

func TestRolesPerAction(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{c: domain.Case{ID: caseID, Status: domain.InTreatment}}
	s, _ := newSvc(st, fakePatients{})
	calls := map[string]func(role string) error{
		"queue":   func(r string) error { _, err := s.Queue(ctx, who(r)); return err },
		"beds":    func(r string) error { _, err := s.Beds(ctx, who(r)); return err },
		"get":     func(r string) error { _, err := s.Get(ctx, who(r), caseID); return err },
		"summary": func(r string) error { _, err := s.Summary(ctx, who(r), ""); return err },
		"start":   func(r string) error { _, err := s.Start(ctx, who(r), caseID); return err },
		"reading": func(r string) error {
			_, err := s.AddReading(ctx, who(r), caseID, domain.Reading{HR: iv(80)})
			return err
		},
		"note":    func(r string) error { _, err := s.AddNote(ctx, who(r), caseID, "IV line placed"); return err },
		"triage":  func(r string) error { _, err := s.ChangeTriage(ctx, who(r), caseID, 2, "SpO2 dropped"); return err },
		"observe": func(r string) error { _, err := s.Observe(ctx, who(r), caseID, "OBS-1", 30); return err },
		"review":  func(r string) error { _, err := s.Review(ctx, who(r), caseID, 30); return err },
		"close": func(r string) error {
			_, err := s.Close(ctx, who(r), caseID, service.CloseInput{Kind: "discharged", Text: "Advice"})
			return err
		},
		"export": func(r string) error { _, err := s.ExportRegister(ctx, who(r), "2026-10-01", "2026-10-31"); return err },
		"list":   func(r string) error { _, err := s.List(ctx, who(r), service.ListQuery{}); return err },
		"link":   func(r string) error { _, err := s.LinkPatient(ctx, who(r), caseID, patID); return err },
	}
	allowed := map[string]string{
		"queue": "doctor nurse admin", "beds": "doctor nurse admin", "get": "doctor nurse admin", "summary": "doctor nurse admin",
		"start": "doctor nurse", "reading": "doctor nurse", "note": "doctor nurse", "triage": "doctor nurse", "observe": "doctor nurse", "review": "doctor nurse",
		"close": "doctor", "export": "doctor admin", "list": "doctor nurse admin staff", "link": "doctor nurse admin staff",
	}
	for name, call := range calls {
		for _, role := range []string{"doctor", "nurse", "admin", "staff", "finance", "pharmacist"} {
			err := call(role)
			ok := strings.Contains(allowed[name], role)
			if ok && errors.Is(err, domain.ErrForbidden) {
				t.Errorf("%s: %s refused", name, role)
			}
			if !ok && !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("%s: %s allowed (err=%v)", name, role, err)
			}
		}
	}
}

func TestReceptionSeesNoComplaint(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{rows: []domain.Row{{ID: caseID, Number: "ER-26-001", Name: "Unknown male", Triage: 2, Status: domain.Waiting, ArrivedAt: now.Add(-11 * time.Minute), Complaint: "Chest pain"}}}
	s, au := newSvc(st, fakePatients{})
	for role, want := range map[string]string{"staff": "", "nurse": "Chest pain", "doctor": "Chest pain"} {
		p, err := s.List(ctx, who(role), service.ListQuery{})
		if err != nil || p.Rows[0].Complaint != want {
			t.Errorf("%s: complaint %q err=%v", role, p.Rows[0].Complaint, err)
		}
		if p.Rows[0].Waited != 11 || !p.Rows[0].OverTarget {
			t.Errorf("%s: waited %d over %v: level 2 allows 10 minutes", role, p.Rows[0].Waited, p.Rows[0].OverTarget)
		}
	}
	if len(au.entries) != 3 || au.entries[0].Action != "emergency.list" {
		t.Fatalf("audit = %v", au.actions())
	}
}

func TestListFilters(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	s, _ := newSvc(st, fakePatients{})
	if _, err := s.List(ctx, who("nurse"), service.ListQuery{}); err != nil || len(st.listed.Statuses) != 3 || st.listed.Limit != 50 {
		t.Fatalf("defaults = %+v err=%v", st.listed, err)
	}
	if _, err := s.List(ctx, who("nurse"), service.ListQuery{Status: "waiting, observation", Date: "2026-10-21", Triage: "2", Limit: 500}); err != nil ||
		len(st.listed.Statuses) != 2 || st.listed.Triage != 2 || st.listed.Limit != 50 || st.listed.From == nil || st.listed.To.Sub(*st.listed.From) != 24*time.Hour {
		t.Fatalf("filters = %+v err=%v", st.listed, err)
	}
	// 2026-10-21 in Jakarta starts at 17:00 UTC the day before.
	if st.listed.From.UTC().Format(time.RFC3339) != "2026-10-20T17:00:00Z" {
		t.Fatalf("the day is the Jakarta day: %s", st.listed.From.UTC().Format(time.RFC3339))
	}
	var ve *domain.ValidationError
	for _, q := range []service.ListQuery{{Status: "gone"}, {Date: "21-10-2026"}, {Triage: "9"}, {Triage: "x"}} {
		if _, err := s.List(ctx, who("nurse"), q); !errors.As(err, &ve) {
			t.Errorf("%+v: %v", q, err)
		}
	}
}

func TestReadingHintOnlyWhenMoreUrgent(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		triage int
		r      domain.Reading
		hint   int
	}{
		"more urgent than the case": {3, domain.Reading{HR: iv(138)}, 2},
		"same level as the case":    {2, domain.Reading{HR: iv(138)}, 0},
		"less urgent than the case": {1, domain.Reading{HR: iv(138)}, 0},
		"no worrying value":         {3, domain.Reading{HR: iv(80)}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			st := &fakeStore{triage: tc.triage}
			s, au := newSvc(st, fakePatients{})
			res, err := s.AddReading(ctx, who("nurse"), caseID, tc.r)
			if err != nil || (tc.hint == 0) != (res.Hint == nil) || (res.Hint != nil && res.Hint.Level != tc.hint) {
				t.Fatalf("res = %+v err=%v", res, err)
			}
			if res.Reading.By != "Ns. Wulan" || !res.Reading.At.Equal(now) || len(au.entries) != 1 || au.entries[0].Action != "emergency.reading" {
				t.Fatalf("reading = %+v audit=%v", res.Reading, au.actions())
			}
		})
	}
	s, _ := newSvc(&fakeStore{}, fakePatients{})
	if _, err := s.AddReading(ctx, who("nurse"), caseID, domain.Reading{Note: "  "}); !errors.Is(err, domain.ErrNoReadings) {
		t.Fatalf("empty: %v", err)
	}
	if _, err := s.AddReading(ctx, who("nurse"), caseID, domain.Reading{BPDia: iv(70)}); !errors.Is(err, domain.ErrBPIncomplete) {
		t.Fatalf("bp: %v", err)
	}
	if _, err := s.AddReading(ctx, who("nurse"), "not-a-uuid", domain.Reading{HR: iv(80)}); !errors.Is(err, domain.ErrCaseNotFound) {
		t.Fatalf("bad id: %v", err)
	}
}

func TestCloseValidation(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		in   service.CloseInput
		want error
	}{
		{"discharge", service.CloseInput{Kind: "discharged", Text: "Observed 4 hours, vitals stable."}, nil},
		{"referral", service.CloseInput{Kind: "referred", Text: "Suspected bleed", Destination: "RSUP", Transport: "Ambulance"}, nil},
		{"short text", service.CloseInput{Kind: "discharged", Text: "ab"}, domain.ErrTextRequired},
		{"referral without destination", service.CloseInput{Kind: "referred", Text: "Suspected bleed", Transport: "Ambulance"}, domain.ErrDestination},
		{"referral without transport", service.CloseInput{Kind: "referred", Text: "Suspected bleed", Destination: "RSUP"}, domain.ErrTransport},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, au := newSvc(&fakeStore{}, fakePatients{})
			_, err := s.Close(ctx, who("doctor"), caseID, tc.in)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.want == nil && (len(au.entries) != 1 || au.entries[0].Action != "emergency.close") {
				t.Fatalf("audit = %v", au.actions())
			}
		})
	}
	s, _ := newSvc(&fakeStore{}, fakePatients{})
	var ve *domain.ValidationError
	if _, err := s.Close(ctx, who("doctor"), caseID, service.CloseInput{Kind: "admitted", Text: "abc"}); !errors.As(err, &ve) {
		t.Fatalf("kind: %v", err)
	}
	// A discharge ignores a destination that was sent along.
	st := &fakeStore{}
	s, _ = newSvc(st, fakePatients{})
	v, _ := s.Close(ctx, who("doctor"), caseID, service.CloseInput{Kind: "discharged", Text: "Advice", Destination: "RSUP", Transport: "Car"})
	if v.Case.Outcome.Destination != "" || v.Case.Outcome.Transport != "" {
		t.Fatalf("outcome = %+v", v.Case.Outcome)
	}
}

func TestObservationAndTriageValidation(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(&fakeStore{}, fakePatients{})
	var ve *domain.ValidationError
	for name, err := range map[string]error{
		"review 9":     errOf(s.Observe(ctx, who("nurse"), caseID, "OBS-1", 9)),
		"review 481":   errOf(s.Observe(ctx, who("nurse"), caseID, "OBS-1", 481)),
		"no bed":       errOf(s.Observe(ctx, who("nurse"), caseID, " ", 30)),
		"in_minutes 9": errOf(s.Review(ctx, who("nurse"), caseID, 9)),
		"level 0":      errOf(s.ChangeTriage(ctx, who("nurse"), caseID, 0, "reason")),
		"short reason": errOf(s.ChangeTriage(ctx, who("nurse"), caseID, 2, "ab")),
		"short note":   errNote(s.AddNote(ctx, who("nurse"), caseID, "a")),
	} {
		if !errors.As(err, &ve) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := errOf(s.Observe(ctx, who("nurse"), caseID, "OBS-1", 10)); errors.As(err, &ve) {
		t.Errorf("10 minutes is allowed: %v", err)
	}
}

func errOf(_ service.View, err error) error  { return err }
func errNote(_ domain.Note, err error) error { return err }

func TestReviewOverdue(t *testing.T) {
	ctx := context.Background()
	review := now.Add(-10 * time.Minute)
	for name, tc := range map[string]struct {
		readings []domain.Reading
		want     bool
	}{
		"no reading since the review time": {[]domain.Reading{{At: review.Add(-time.Hour)}}, true},
		"a reading at the review time":     {[]domain.Reading{{At: review}}, false},
		"a reading after the review time":  {[]domain.Reading{{At: review.Add(time.Minute)}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newSvc(&fakeStore{c: domain.Case{ID: caseID, Status: domain.Observation, ReviewAt: &review, Readings: tc.readings}}, fakePatients{})
			v, err := s.Get(ctx, who("doctor"), caseID)
			if err != nil || v.ReviewOverdue != tc.want {
				t.Fatalf("overdue = %v err=%v", v.ReviewOverdue, err)
			}
		})
	}
	future := now.Add(time.Hour)
	s, _ := newSvc(&fakeStore{c: domain.Case{ID: caseID, Status: domain.Observation, ReviewAt: &future}}, fakePatients{})
	if v, _ := s.Get(ctx, who("doctor"), caseID); v.ReviewOverdue {
		t.Fatal("a review in the future is not overdue")
	}
}

func TestExportRegister(t *testing.T) {
	ctx := context.Background()
	seen := now.Add(4 * time.Minute)
	closed := now.Add(50 * time.Minute)
	st := &fakeStore{exportRows: []domain.ExportRow{
		{Case: domain.Case{Number: "ER-26-001", Name: "Unknown male", Age: "about 40 years", Sex: "unknown", ArrivedAt: now, Arrival: "ambulance", Complaint: "Found unconscious, crash", Triage: 1,
			SeenAt: &seen, ClosedAt: &closed, Outcome: &domain.Outcome{Kind: "referred", Destination: "RSUP Hasan Sadikin"}}, Medicines: "Morphine x 1"},
		{Case: domain.Case{Number: "ER-26-002", Name: "=HYPERLINK(\"http://x\")", Sex: "F", ArrivedAt: now, Arrival: "walk_in", Complaint: "-2+3", Triage: 5}},
	}}
	s, au := newSvc(st, fakePatients{})
	b, err := s.ExportRegister(ctx, who("admin"), "2026-10-21", "2026-10-21")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 3 || lines[0] != "Number,Arrived,Name,Age,Sex,Arrival,Complaint,Triage,Seen,Waited (min),Outcome,Destination,Closed,Medicines given" {
		t.Fatalf("csv = %q", b)
	}
	if lines[1] != `ER-26-001,2026-10-21 14:20,Unknown male,about 40 years,Unknown,Ambulance,"Found unconscious, crash",1,2026-10-21 14:24,4,Referred,RSUP Hasan Sadikin,2026-10-21 15:10,Morphine x 1` {
		t.Fatalf("line 1 = %q", lines[1])
	}
	if !strings.Contains(lines[2], `"'=HYPERLINK(""http://x"")"`) || !strings.Contains(lines[2], ",'-2+3,") || !strings.Contains(lines[2], ",Female,Walk-in,") {
		t.Fatalf("formulas must be neutralised: %q", lines[2])
	}
	if len(au.entries) != 1 || au.entries[0].Action != "emergency.export.register" {
		t.Fatalf("audit = %v", au.actions())
	}
	var ve *domain.ValidationError
	for name, c := range map[string][2]string{"reversed": {"2026-10-21", "2026-10-20"}, "too long": {"2025-01-01", "2026-10-21"}, "bad date": {"x", "2026-10-21"}, "bad to": {"2026-10-21", "y"}} {
		if _, err := s.ExportRegister(ctx, who("admin"), c[0], c[1]); !errors.As(err, &ve) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.ExportRegister(ctx, who("admin"), "2025-10-20", "2026-10-21"); !errors.As(err, &ve) {
		t.Errorf("367 days is too long: %v", err)
	}
	if _, err := s.ExportRegister(ctx, who("doctor"), "2025-10-21", "2026-10-21"); err != nil {
		t.Errorf("366 days is allowed: %v", err)
	}
}

func (f *fakeStore) Queue(context.Context, string) ([]domain.Row, error) { return f.rows, nil }
func (f *fakeStore) Beds(context.Context, string) ([]domain.Bed, error)  { return nil, nil }
func (f *fakeStore) Summary(context.Context, string, time.Time, time.Time) (domain.Summary, error) {
	return domain.Summary{}, nil
}
func (f *fakeStore) StartTreatment(context.Context, string, string, string, string, time.Time) (domain.Case, []domain.Ahead, error) {
	return f.c, nil, nil
}
func (f *fakeStore) AddNote(_ context.Context, _, _ string, n domain.Note) (domain.Note, error) {
	return n, nil
}
func (f *fakeStore) ChangeTriage(context.Context, string, string, int, string, string, time.Time) (domain.Case, error) {
	return f.c, nil
}
func (f *fakeStore) StartObservation(context.Context, string, string, string, int, string, time.Time) (domain.Case, error) {
	return f.c, nil
}
func (f *fakeStore) ScheduleReview(context.Context, string, string, int, string, time.Time) (domain.Case, error) {
	return f.c, nil
}
func (f *fakeStore) LinkPatient(context.Context, string, string, domain.Ident, string, time.Time) (domain.Case, error) {
	return f.c, nil
}
