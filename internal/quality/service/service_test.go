package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/quality/domain"
	"github.com/sangmul/medikmu-backend/internal/quality/service"
)

const (
	fac = "11111111-1111-4111-8111-111111111111"
	pat = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
)

// fakeStore keeps only what the service rules need.
type fakeStore struct {
	inserted []domain.Incident
	hygiene  []domain.HandHygieneAudit
	waste    []domain.WasteEntry
	listed   domain.IncidentFilter
}

func (f *fakeStore) InsertIncident(_ context.Context, in domain.Incident) (domain.Incident, error) {
	in.ID, in.Number, in.Status = "id", "INS-2026-0001", domain.StatusReported
	f.inserted = append(f.inserted, in)
	return in, nil
}
func (f *fakeStore) IncidentByID(context.Context, string, string) (domain.Incident, error) {
	return domain.Incident{}, domain.ErrIncidentNotFound
}
func (f *fakeStore) ListIncidents(_ context.Context, _ string, fl domain.IncidentFilter) (domain.IncidentPage, error) {
	f.listed = fl
	return domain.IncidentPage{Incidents: []domain.Incident{{ID: "i", PatientID: pat, PatientName: "Rendra"}}}, nil
}
func (f *fakeStore) StartReview(_ context.Context, _, id, _ string, at time.Time) (domain.Incident, error) {
	return domain.Incident{ID: id, Status: domain.StatusInvestigating, InvestigationStartedAt: &at, PatientID: pat}, nil
}
func (f *fakeStore) CloseIncident(_ context.Context, _, id, _, rc, ca string, at time.Time) (domain.Incident, error) {
	return domain.Incident{ID: id, Status: domain.StatusClosed, ClosedAt: &at, RootCause: rc, CorrectiveAction: ca, PatientID: pat}, nil
}
func (f *fakeStore) OpenIncidentCounts(context.Context, string, string) (int, int, error) {
	return 2, 1, nil
}
func (f *fakeStore) InsertHygiene(_ context.Context, a domain.HandHygieneAudit, _ string) (domain.HandHygieneAudit, error) {
	f.hygiene = append(f.hygiene, a)
	a.ID = "h"
	return a, nil
}
func (f *fakeStore) ListHygiene(context.Context, string, domain.HygieneFilter) ([]domain.HandHygieneAudit, string, error) {
	return f.hygiene, "", nil
}
func (f *fakeStore) HygieneMonth(_ context.Context, _, month, _ string) (domain.MonthRate, error) {
	return domain.MonthRate{Month: month, Observed: 140, Compliant: 121}, nil
}
func (f *fakeStore) InsertWaste(_ context.Context, w domain.WasteEntry, _ string) (domain.WasteEntry, error) {
	f.waste = append(f.waste, w)
	w.ID = "w"
	return w, nil
}
func (f *fakeStore) ListWaste(context.Context, string, domain.WasteFilter) (domain.WastePage, error) {
	return domain.WastePage{}, nil
}
func (f *fakeStore) HandOver(_ context.Context, _, id, _ string, h domain.Handover) (domain.WasteEntry, error) {
	return domain.WasteEntry{ID: id, Handover: &h}, nil
}
func (f *fakeStore) OverdueWasteCount(context.Context, string, string) (int, error) { return 1, nil }

type fakePatients struct{}

func (fakePatients) Exists(_ context.Context, _, id string) (bool, error) { return id == pat, nil }

type rec struct{ actions []string }

func (r *rec) Record(_ context.Context, e audit.Entry) error {
	r.actions = append(r.actions, e.Action)
	return nil
}

var clock = time.Date(2026, 11, 29, 1, 10, 0, 0, time.UTC) // 08:10 WIB

func who(role string) authctx.Principal {
	return authctx.Principal{UserID: "u-" + role, FacilityID: fac, Role: role}
}

func newSvc() (*service.Service, *fakeStore, *rec) {
	st, r := &fakeStore{}, &rec{}
	return service.New(st, fakePatients{}, r, service.WithClock(func() time.Time { return clock })), st, r
}

func validReport() service.ReportInput {
	return service.ReportInput{Date: "2026-11-28", Time: "14:30", Type: "KNC", Category: "Medication", Grade: "blue", Location: "Consulting room 2",
		PatientID: pat, Description: "Wrong strength of syrup prepared, noticed before hand-over.", ImmediateAction: "Discarded and redone."}
}

func fieldOf(t *testing.T, err error, field string) {
	t.Helper()
	var ve *domain.ValidationError
	if !errors.As(err, &ve) || ve.Fields[field] == "" {
		t.Fatalf("want validation error on %s, got %v", field, err)
	}
}

func TestReportRules(t *testing.T) {
	ctx := context.Background()
	svc, st, r := newSvc()
	cases := []struct {
		name   string
		mutate func(*service.ReportInput)
		field  string
	}{
		{"future date", func(i *service.ReportInput) { i.Date = "2026-11-30" }, "date"},
		{"unreal date", func(i *service.ReportInput) { i.Date = "2026-02-30" }, "date"},
		{"bad time", func(i *service.ReportInput) { i.Time = "25:00" }, "time"},
		{"unknown type", func(i *service.ReportInput) { i.Type = "X" }, "type"},
		{"unknown category", func(i *service.ReportInput) { i.Category = "X" }, "category"},
		{"unknown grade", func(i *service.ReportInput) { i.Grade = "purple" }, "grade"},
		{"sentinel must be red", func(i *service.ReportInput) { i.Type = "Sentinel"; i.Grade = "yellow" }, "grade"},
		{"missing location", func(i *service.ReportInput) { i.Location = "  " }, "location"},
		{"short description", func(i *service.ReportInput) { i.Description = "too short" }, "description"},
		{"missing immediate action", func(i *service.ReportInput) { i.ImmediateAction = "" }, "immediate_action"},
		{"unsafe condition names no patient", func(i *service.ReportInput) { i.Type = "KPC" }, "patient_id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := validReport()
			c.mutate(&in)
			_, err := svc.Report(ctx, who("nurse"), in)
			fieldOf(t, err, c.field)
		})
	}
	if len(st.inserted) != 0 || len(r.actions) != 0 {
		t.Fatal("a rejected report leaves nothing behind")
	}
	in := validReport()
	in.PatientID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	if _, err := svc.Report(ctx, who("nurse"), in); !errors.Is(err, domain.ErrPatientNotFound) {
		t.Fatalf("foreign patient: %v", err)
	}
	// Deadlines by grade, counted from the incident date.
	for _, tc := range []struct{ grade, due, kind string }{{"blue", "2026-12-05", "Simple review"}, {"green", "2026-12-05", "Simple review"}, {"yellow", "2027-01-12", "Root cause analysis"}, {"red", "2027-01-12", "Root cause analysis"}} {
		in := validReport()
		in.Grade = tc.grade
		inc, err := svc.Report(ctx, who("staff"), in)
		if err != nil || inc.DueDate != tc.due || domain.ReviewKind(tc.grade) != tc.kind {
			t.Errorf("%s: due %s kind %s err %v", tc.grade, inc.DueDate, domain.ReviewKind(tc.grade), err)
		}
	}
	// A sentinel event is stored red.
	in = validReport()
	in.Type, in.Grade = "Sentinel", "red"
	if inc, err := svc.Report(ctx, who("doctor"), in); err != nil || inc.Grade != "red" {
		t.Fatalf("sentinel: %+v %v", inc, err)
	}
	// Today is allowed.
	in = validReport()
	in.Date = "2026-11-29"
	if _, err := svc.Report(ctx, who("doctor"), in); err != nil {
		t.Fatalf("today: %v", err)
	}
	if r.actions[0] != "incident.create" {
		t.Fatalf("audit: %v", r.actions)
	}
}

func TestIncidentOverdueEdge(t *testing.T) {
	inc := domain.Incident{DueDate: "2026-12-05", Status: domain.StatusReported}
	if inc.Overdue("2026-12-05") || !inc.Overdue("2026-12-06") {
		t.Fatal("overdue starts the day after the due date")
	}
	inc.Status = domain.StatusClosed
	if inc.Overdue("2027-01-01") {
		t.Fatal("a closed report is never overdue")
	}
}

func TestIdentityAndRoles(t *testing.T) {
	ctx := context.Background()
	svc, st, r := newSvc()
	for role, want := range map[string]bool{"admin": true, "doctor": true, "nurse": false, "staff": false, "pharmacist": false, "finance": false} {
		res, err := svc.Incidents(ctx, who(role), service.IncidentQuery{})
		if err != nil {
			t.Fatalf("%s: %v", role, err)
		}
		if got := res.Incidents[0].PatientID != ""; got != want {
			t.Errorf("%s sees patient: %v want %v", role, got, want)
		}
	}
	if st.listed.Today != "2026-11-29" {
		t.Errorf("today %q", st.listed.Today)
	}
	if _, err := svc.Incidents(ctx, who("nurse"), service.IncidentQuery{CSV: true}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("nurse export: %v", err)
	}
	if _, err := svc.Incidents(ctx, who("doctor"), service.IncidentQuery{CSV: true, Limit: 5, Cursor: "x"}); err != nil || st.listed.Limit != service.MaxExport || st.listed.Cursor != "" {
		t.Fatalf("export: %v %+v", err, st.listed)
	}
	if _, err := svc.Incidents(ctx, who("doctor"), service.IncidentQuery{Status: "weird"}); err == nil {
		t.Fatal("bad status")
	}
	for _, role := range []string{"nurse", "staff", "finance", "pharmacist"} {
		if _, err := svc.StartReview(ctx, who(role), "cccccccc-cccc-4ccc-8ccc-cccccccccccc"); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s start review: %v", role, err)
		}
	}
	inc, err := svc.StartReview(ctx, who("nurse2"), "x")
	_ = inc
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("unknown role: %v", err)
	}
	if got, err := svc.StartReview(ctx, who("doctor"), "cccccccc-cccc-4ccc-8ccc-cccccccccccc"); err != nil || got.Status != domain.StatusInvestigating {
		t.Fatalf("start review: %+v %v", got, err)
	}
	if _, err := svc.Close(ctx, who("doctor"), "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "abcd", "long enough text"); err == nil {
		t.Fatal("root cause under 5 characters")
	} else {
		fieldOf(t, err, "root_cause")
	}
	closed, err := svc.Close(ctx, who("admin"), "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "Two shelves unlabeled", "Colour labels")
	if err != nil || closed.Status != domain.StatusClosed {
		t.Fatalf("close: %+v %v", closed, err)
	}
	want := map[string]bool{"incident.read": true, "incident.export": true, "incident.review.start": true, "incident.close": true}
	for _, a := range r.actions {
		delete(want, a)
	}
	if len(want) != 0 {
		t.Fatalf("missing audit actions %v in %v", want, r.actions)
	}
}

func TestHygieneRules(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newSvc()
	ok := service.HygieneInput{Date: "2026-11-27", Unit: "Consulting room", Observer: "Ns. Dewi", Observed: 20, Compliant: 17}
	cases := []struct {
		name   string
		mutate func(*service.HygieneInput)
		field  string
	}{
		{"future", func(i *service.HygieneInput) { i.Date = "2026-11-30" }, "date"},
		{"unit", func(i *service.HygieneInput) { i.Unit = "Kitchen" }, "unit"},
		{"observer", func(i *service.HygieneInput) { i.Observer = "" }, "observer"},
		{"observed zero", func(i *service.HygieneInput) { i.Observed = 0 }, "observed"},
		{"compliant above observed", func(i *service.HygieneInput) { i.Compliant = 21 }, "compliant"},
		{"compliant negative", func(i *service.HygieneInput) { i.Compliant = -1 }, "compliant"},
		{"notes", func(i *service.HygieneInput) { i.Notes = string(make([]rune, 501)) }, "notes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := ok
			c.mutate(&in)
			if c.name == "notes" {
				in.Notes = string(rep('a', 501))
			}
			_, err := svc.AddHygiene(ctx, who("staff"), in)
			fieldOf(t, err, c.field)
		})
	}
	a, err := svc.AddHygiene(ctx, who("staff"), ok)
	if err != nil || domain.Rate(a.Compliant, a.Observed) != 85 {
		t.Fatalf("add: %+v %v", a, err)
	}
	if _, err := svc.Hygiene(ctx, who("nurse"), service.HygieneQuery{}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("nurse read: %v", err)
	}
	res, err := svc.Hygiene(ctx, who("doctor"), service.HygieneQuery{Month: "2026-11"})
	if err != nil || res.MonthRate == nil || domain.Rate(res.MonthRate.Compliant, res.MonthRate.Observed) != 86 {
		t.Fatalf("month rate: %+v %v", res, err)
	}
	if _, err := svc.Hygiene(ctx, who("doctor"), service.HygieneQuery{Month: "2026-13"}); err == nil {
		t.Fatal("bad month")
	}
}

func rep(r rune, n int) []rune {
	out := make([]rune, n)
	for i := range out {
		out[i] = r
	}
	return out
}

func TestRateUsesTotals(t *testing.T) {
	// Unequal units: 1 of 1 (100%) and 0 of 99 (0%) average 50%, but the month is 1 of 100.
	if got := domain.Rate(1, 100); got != 1 {
		t.Fatalf("rate %d", got)
	}
	if domain.Rate(17, 20) != 85 || domain.Rate(2, 3) != 67 || domain.Rate(0, 0) != 0 {
		t.Fatal("rounding")
	}
}

func TestWasteRules(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newSvc()
	ok := service.WasteInput{Date: "2026-11-28", Category: "infectious", KG: 3.5, StoredAt: "Locked bin"}
	cases := []struct {
		name   string
		mutate func(*service.WasteInput)
		field  string
	}{
		{"future", func(i *service.WasteInput) { i.Date = "2026-11-30" }, "date"},
		{"category", func(i *service.WasteInput) { i.Category = "paper" }, "category"},
		{"zero", func(i *service.WasteInput) { i.KG = 0 }, "kg"},
		{"over 500", func(i *service.WasteInput) { i.KG = 500.01 }, "kg"},
		{"three decimals", func(i *service.WasteInput) { i.KG = 1.005 }, "kg"},
		{"stored_at", func(i *service.WasteInput) { i.StoredAt = " " }, "stored_at"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := ok
			c.mutate(&in)
			_, err := svc.LogWaste(ctx, who("staff"), in)
			fieldOf(t, err, c.field)
		})
	}
	in := ok
	in.KG = 500
	if _, err := svc.LogWaste(ctx, who("staff"), in); err != nil {
		t.Fatalf("500 kg is allowed: %v", err)
	}
	if _, err := svc.Waste(ctx, who("staff"), service.WasteQuery{}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("staff read: %v", err)
	}
	if _, err := svc.HandOver(ctx, who("staff"), "cccccccc-cccc-4ccc-8ccc-cccccccccccc", service.HandOverInput{}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("staff handover: %v", err)
	}
	if _, err := svc.HandOver(ctx, who("nurse"), "cccccccc-cccc-4ccc-8ccc-cccccccccccc", service.HandOverInput{Date: "2026-11-29", Transporter: "", Manifest: "M"}); err == nil {
		t.Fatal("transporter required")
	} else {
		fieldOf(t, err, "transporter")
	}
	if _, err := svc.HandOver(ctx, who("nurse"), "cccccccc-cccc-4ccc-8ccc-cccccccccccc", service.HandOverInput{Date: "2026-11-30", Transporter: "T", Manifest: "M"}); err == nil {
		t.Fatal("future date")
	}
	if w, err := svc.HandOver(ctx, who("nurse"), "cccccccc-cccc-4ccc-8ccc-cccccccccccc", service.HandOverInput{Date: "2026-11-29", Transporter: "T", Manifest: "M"}); err != nil || w.Handover == nil {
		t.Fatalf("handover: %+v %v", w, err)
	}
}

func TestWasteOverdueAtTheLimitDay(t *testing.T) {
	w := domain.WasteEntry{Date: "2026-11-27", Category: "infectious"}
	for _, tc := range []struct {
		today   string
		days    int
		overdue bool
	}{{"2026-11-28", 1, false}, {"2026-11-29", 2, false}, {"2026-11-30", 3, true}} {
		if w.StorageDays(tc.today) != tc.days || w.Overdue(tc.today) != tc.overdue {
			t.Errorf("today %s: days %d overdue %v", tc.today, w.StorageDays(tc.today), w.Overdue(tc.today))
		}
	}
	p := domain.WasteEntry{Date: "2026-09-01", Category: "pharmaceutical"}
	if p.Overdue("2026-11-30") || !p.Overdue("2026-12-02") { // 90 days is Nov 30
		t.Errorf("pharmaceutical limit: %d days", p.StorageDays("2026-11-30"))
	}
	w.Handover = &domain.Handover{}
	if w.Overdue("2027-01-01") {
		t.Error("handed over is never overdue")
	}
}

func TestCounters(t *testing.T) {
	svc, _, _ := newSvc()
	open, overdue, err := svc.OpenIncidents(context.Background(), fac)
	if err != nil || open != 2 || overdue != 1 {
		t.Fatalf("%d %d %v", open, overdue, err)
	}
}
