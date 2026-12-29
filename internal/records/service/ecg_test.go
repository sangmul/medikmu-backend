package service_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
	"github.com/sangmul/medikmu-backend/internal/records/recordstest"
	"github.com/sangmul/medikmu-backend/internal/records/service"
)

type ecgEnv struct {
	*notesEnv
	files *recordstest.Files
	labs  *recordstest.Labs
	next  int
}

func newEcgEnv(t *testing.T) *ecgEnv {
	t.Helper()
	e := &ecgEnv{notesEnv: newNotesEnv(t), files: recordstest.NewFiles(), labs: &recordstest.Labs{}}
	e.store.AddUser(admin.UserID, "Admin")
	e.store.AddUser(front.UserID, "Front")
	e.svc = service.New(e.store, e.au, e.visits, e.patient, service.WithDoctors(e.doctors), service.WithEcgFiles(e.files), service.WithLabSeries(e.labs),
		service.WithClock(func() time.Time { return *e.clock }))
	return e
}

func (e *ecgEnv) file(owner authctx.Principal, purpose, contentType string) string {
	e.next++
	id := fmt.Sprintf("f1000000-0000-4000-8000-%012d", e.next)
	e.files.Add(recordstest.FakeFile{ID: id, Owner: owner.UserID, Purpose: purpose, ContentType: contentType, SizeBytes: 100_000})
	return id
}

func ecgInput() domain.EcgInput {
	f := func(x float64) *float64 { return &x }
	return domain.EcgInput{RateBpm: f(88), PRMs: f(168), QRSMs: f(96), QTcMs: f(438), Rhythm: "Sinus", InvertedTLeads: []string{"V4", "V5", "V6"},
		Interpretation: "Sinus rhythm. T-wave inversion in V4 to V6."}
}

func TestEcgCreateReadAndAudit(t *testing.T) {
	e := newEcgEnv(t)
	in := ecgInput()
	in.VisitID = visKen
	in.SourceFileID = e.file(doctor, "medical_document", "application/pdf")
	v, err := e.svc.CreateEcg(t.Context(), doctor, patKen, in)
	if err != nil {
		t.Fatal(err)
	}
	if v.PatientID != patKen || v.VisitID != visKen || v.RateBpm != 88 || v.Reviewed() || v.ReviewedBy != nil || v.CreatedBy.ID != doctor.UserID ||
		!strings.Contains(v.SourceFileURL, in.SourceFileID) || !v.RecordedAt.Equal(*e.clock) {
		t.Fatalf("ecg: %+v", v)
	}
	if e.files.AttachedTo(in.SourceFileID) != v.ID {
		t.Error("the file was not claimed by the recording")
	}
	last := e.au.Entries[len(e.au.Entries)-1]
	if last.Action != "ecg.create" || last.PatientID != patKen || last.ResourceID != v.ID || last.FacilityID != facA || last.ActorID != doctor.UserID {
		t.Errorf("audit: %+v", last)
	}

	t.Run("without visit or file", func(t *testing.T) {
		v, err := e.svc.CreateEcg(t.Context(), doctor, patKen, ecgInput())
		if err != nil || v.VisitID != "" || v.SourceFileURL != "" {
			t.Fatalf("%+v %v", v, err)
		}
	})
	t.Run("get and list audit", func(t *testing.T) {
		before := len(e.au.Entries)
		if _, err := e.svc.GetEcg(t.Context(), doctor2, v.ID); err != nil {
			t.Fatal(err)
		}
		page, err := e.svc.EcgOfPatient(t.Context(), doctor, patKen, 0, nil)
		if err != nil || len(page.Rows) != 2 {
			t.Fatalf("%+v %v", page, err)
		}
		got := e.au.Actions()[before:]
		if len(got) != 2 || got[0] != "ecg.read" || got[1] != "ecg.read" {
			t.Errorf("audit: %v", got)
		}
	})
	t.Run("audit never carries clinical text", func(t *testing.T) {
		for _, en := range e.au.Entries {
			for k, val := range en.Metadata {
				if s, _ := val.(string); strings.Contains(s, "Sinus") || k == "interpretation" || k == "rate_bpm" {
					t.Errorf("audit leaks %s=%v", k, val)
				}
			}
		}
	})
	t.Run("audit failure fails the read", func(t *testing.T) {
		e.au.Err = errors.New("db down")
		defer func() { e.au.Err = nil }()
		if _, err := e.svc.GetEcg(t.Context(), doctor, v.ID); err == nil {
			t.Error("read succeeded without an audit row")
		}
	})
}

func TestEcgRulesAndIsolation(t *testing.T) {
	e := newEcgEnv(t)
	own, _ := e.svc.CreateEcg(t.Context(), doctor, patKen, ecgInput())

	t.Run("only doctors", func(t *testing.T) {
		for _, p := range []authctx.Principal{nurse, admin, front, adminB} {
			if _, err := e.svc.CreateEcg(t.Context(), p, patKen, ecgInput()); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("create as %s: %v", p.Role, err)
			}
			if _, err := e.svc.EcgOfPatient(t.Context(), p, patKen, 0, nil); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("list as %s: %v", p.Role, err)
			}
			if _, err := e.svc.GetEcg(t.Context(), p, own.ID); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("get as %s: %v", p.Role, err)
			}
			s := "x"
			if _, err := e.svc.UpdateEcg(t.Context(), p, own.ID, &s); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("update as %s: %v", p.Role, err)
			}
			if _, err := e.svc.ReviewEcg(t.Context(), p, own.ID); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("review as %s: %v", p.Role, err)
			}
		}
	})
	t.Run("another facility sees nothing", func(t *testing.T) {
		s := "x"
		for name, err := range map[string]error{
			"create": func() error { _, err := e.svc.CreateEcg(t.Context(), doctorB, patKen, ecgInput()); return err }(),
			"list":   func() error { _, err := e.svc.EcgOfPatient(t.Context(), doctorB, patKen, 0, nil); return err }(),
			"get":    func() error { _, err := e.svc.GetEcg(t.Context(), doctorB, own.ID); return err }(),
			"update": func() error { _, err := e.svc.UpdateEcg(t.Context(), doctorB, own.ID, &s); return err }(),
			"review": func() error { _, err := e.svc.ReviewEcg(t.Context(), doctorB, own.ID); return err }(),
		} {
			if !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if got, _ := e.store.GetEcg(t.Context(), facA, own.ID); got.Reviewed() || got.Interpretation != own.Interpretation {
			t.Errorf("facility B changed the recording: %+v", got)
		}
	})
	t.Run("visit of another patient or facility", func(t *testing.T) {
		in := ecgInput()
		in.VisitID = visBob
		if _, err := e.svc.CreateEcg(t.Context(), doctor, patKen, in); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("visit of facility B: %v", err)
		}
		e.visits.Add(facA, domain.VisitRef{ID: visNoPat, PatientID: "c0000000-0000-4000-8000-000000000099", Status: "in_room", Date: "2026-12-01"})
		in.VisitID = visNoPat
		if _, err := e.svc.CreateEcg(t.Context(), doctor, patKen, in); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("visit of another patient: %v", err)
		}
	})
	t.Run("validation lists every field", func(t *testing.T) {
		in := ecgInput()
		in.RateBpm = nil
		in.InvertedTLeads = []string{"V9"}
		in.VisitID = "nope"
		assertFields(t, errOnly(e.svc.CreateEcg(t.Context(), doctor, patKen, in)), "rate_bpm", "inverted_t_leads[0]", "visit_id")
	})
	t.Run("file rules", func(t *testing.T) {
		for name, id := range map[string]string{
			"wrong purpose":  e.file(doctor, "sketch", "application/pdf"),
			"wrong type":     e.file(doctor, "medical_document", "text/html"),
			"someone else's": e.file(doctor2, "medical_document", "application/pdf"),
			"not a uuid":     "x",
			"unknown file":   "f9999999-0000-4000-8000-000000000000",
		} {
			in := ecgInput()
			in.SourceFileID = id
			assertFields(t, errOnly(e.svc.CreateEcg(t.Context(), doctor, patKen, in)), "source_file_id")
			_ = name
		}
		ok := e.file(doctor, "medical_document", "image/png")
		in := ecgInput()
		in.SourceFileID = ok
		if _, err := e.svc.CreateEcg(t.Context(), doctor, patKen, in); err != nil {
			t.Fatal(err)
		}
		assertFields(t, errOnly(e.svc.CreateEcg(t.Context(), doctor, patKen, in)), "source_file_id") // reuse
	})
	t.Run("lost race for the file discards the row", func(t *testing.T) {
		in := ecgInput()
		in.SourceFileID = e.file(doctor, "medical_document", "application/pdf")
		before, _ := e.svc.EcgOfPatient(t.Context(), doctor, patKen, 100, nil)
		e.files.AttachErr = domain.ErrNotFound
		defer func() { e.files.AttachErr = nil }()
		assertFields(t, errOnly(e.svc.CreateEcg(t.Context(), doctor, patKen, in)), "source_file_id")
		after, _ := e.svc.EcgOfPatient(t.Context(), doctor, patKen, 100, nil)
		if len(after.Rows) != len(before.Rows) {
			t.Errorf("row left behind: %d -> %d", len(before.Rows), len(after.Rows))
		}
	})
	t.Run("file without files module", func(t *testing.T) {
		svc := service.New(e.store, e.au, e.visits, e.patient)
		in := ecgInput()
		in.SourceFileID = "f9999999-0000-4000-8000-000000000000"
		if _, err := svc.CreateEcg(t.Context(), doctor, patKen, in); !errors.Is(err, domain.ErrFilesUnavailable) {
			t.Errorf("got %v", err)
		}
		if _, err := svc.CreateEcg(t.Context(), doctor, patKen, ecgInput()); err != nil {
			t.Errorf("a recording without a file needs no files module: %v", err)
		}
	})
	t.Run("who may download the file", func(t *testing.T) {
		in := ecgInput()
		in.SourceFileID = e.file(doctor, "medical_document", "application/pdf")
		v, _ := e.svc.CreateEcg(t.Context(), doctor, patKen, in)
		for p, want := range map[authctx.Principal]bool{doctor: true, doctor2: true, doctorB: false, nurse: false, admin: false} {
			if got, err := e.svc.CanReadEcgFile(t.Context(), p, v.ID); err != nil || got != want {
				t.Errorf("%s: %v %v", p.Role, got, err)
			}
		}
		if ok, _ := e.svc.CanReadEcgFile(t.Context(), doctor, "nope"); ok {
			t.Error("bad id")
		}
	})
	t.Run("paging newest first", func(t *testing.T) {
		e := newEcgEnv(t)
		for i := range 3 {
			in := ecgInput()
			at := now.Add(-time.Duration(i) * time.Hour)
			in.RecordedAt = &at
			if _, err := e.svc.CreateEcg(t.Context(), doctor, patKen, in); err != nil {
				t.Fatal(err)
			}
		}
		p1, err := e.svc.EcgOfPatient(t.Context(), doctor, patKen, 2, nil)
		if err != nil || len(p1.Rows) != 2 || p1.Next == nil || !p1.Rows[0].RecordedAt.After(p1.Rows[1].RecordedAt) {
			t.Fatalf("%+v %v", p1, err)
		}
		p2, err := e.svc.EcgOfPatient(t.Context(), doctor, patKen, 2, p1.Next)
		if err != nil || len(p2.Rows) != 1 || p2.Next != nil {
			t.Fatalf("%+v %v", p2, err)
		}
		if _, err := e.svc.EcgOfPatient(t.Context(), doctor, patKen, 101, nil); !isValidation(err, "limit") {
			t.Errorf("limit: %v", err)
		}
	})
}

func errOnly[T any](_ T, err error) error { return err }

func TestEcgUpdateAndReviewOnce(t *testing.T) {
	e := newEcgEnv(t)
	v, _ := e.svc.CreateEcg(t.Context(), doctor, patKen, ecgInput())
	txt := "Compare with ECG of 12 Mar 2026."

	u, err := e.svc.UpdateEcg(t.Context(), doctor, v.ID, &txt)
	if err != nil || u.Interpretation != txt || u.Reviewed() {
		t.Fatalf("%+v %v", u, err)
	}
	if err := errOnly(e.svc.UpdateEcg(t.Context(), doctor, v.ID, nil)); !isValidation(err, "interpretation") {
		t.Errorf("missing interpretation: %v", err)
	}
	long := strings.Repeat("x", 2001)
	if err := errOnly(e.svc.UpdateEcg(t.Context(), doctor, v.ID, &long)); !isValidation(err, "interpretation") {
		t.Errorf("long interpretation: %v", err)
	}

	r, err := e.svc.ReviewEcg(t.Context(), doctor2, v.ID)
	if err != nil || !r.Reviewed() || r.ReviewedBy == nil || r.ReviewedBy.ID != doctor2.UserID || !r.ReviewedAt.Equal(*e.clock) {
		t.Fatalf("review: %+v %v", r, err)
	}
	if _, err := e.svc.ReviewEcg(t.Context(), doctor, v.ID); !errors.Is(err, domain.ErrAlreadyReviewed) {
		t.Errorf("second review: %v", err)
	}
	if _, err := e.svc.ReviewEcg(t.Context(), doctor2, v.ID); !errors.Is(err, domain.ErrAlreadyReviewed) {
		t.Errorf("second review by the same doctor: %v", err)
	}
	if _, err := e.svc.ReviewEcg(t.Context(), doctor, "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown id: %v", err)
	}

	// after the review the interpretation may change; the flag and reviewer stay, an audit row says so
	again := "Revised after review."
	u, err = e.svc.UpdateEcg(t.Context(), doctor, v.ID, &again)
	if err != nil || !u.Reviewed() || u.ReviewedBy.ID != doctor2.UserID || u.Interpretation != again {
		t.Fatalf("update after review: %+v %v", u, err)
	}
	var updates []audit.Entry
	for _, en := range e.au.Entries {
		if en.Action == "ecg.update" {
			updates = append(updates, en)
		}
	}
	if len(updates) != 2 || updates[1].Metadata["reviewed"] != true || updates[0].Metadata["reviewed"] != false {
		t.Errorf("update audit: %+v", updates)
	}
	if got := e.au.Actions(); !contains(got, "ecg.review") {
		t.Errorf("no ecg.review audit: %v", got)
	}
}

// --- trends ---

func (e *ecgEnv) vitals(visit, date string, in domain.VitalsInput, at time.Time) {
	v, f := domain.ValidateVitals(in)
	if f != nil {
		panic(fmt.Sprint(f))
	}
	e.store.VisitDates[visit] = date
	if _, _, err := e.store.SaveVitals(nil, facA, visit, patKen, nurse.UserID, v, at); err != nil { //nolint:staticcheck // the fake ignores ctx
		panic(err)
	}
}

func pts(s domain.Series) string {
	var parts []string
	for _, p := range s.Points {
		parts = append(parts, fmt.Sprintf("%s=%g", p.Date, p.Value))
	}
	return strings.Join(parts, " ")
}

func fl(x float64) *float64 { return &x }

func TestTrendBloodPressure(t *testing.T) {
	e := newEcgEnv(t)
	ctx := t.Context()
	for i, d := range []string{"2026-06-14", "2026-10-07", "2026-12-02"} {
		visit := fmt.Sprintf("d0000000-0000-4000-8000-0000000001%02d", i)
		e.visits.Add(facA, domain.VisitRef{ID: visit, PatientID: patKen, Status: "done", Date: d})
		e.vitals(visit, d, domain.VitalsInput{WeightKg: fl(70), BPSys: fl(float64(142 + 3*i)), BPDia: fl(float64(88 + 2*i))}, time.Date(2026, 6, 14+i*100, 2, 0, 0, 0, time.UTC).AddDate(0, 0, 0))
	}
	// an older visit without blood pressure and a newer one that is outside the default window
	e.visits.Add(facA, domain.VisitRef{ID: visKen2, PatientID: patKen, Status: "done", Date: "2025-01-02"})
	e.vitals(visKen2, "2025-01-02", domain.VitalsInput{WeightKg: fl(68)}, time.Date(2025, 1, 2, 2, 0, 0, 0, time.UTC))

	e.visits.Today = "2026-12-05"
	tr, err := e.svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: "bp"})
	if err != nil {
		t.Fatal(err)
	}
	if tr.Metric != "bp" || tr.Unit != "mmHg" || len(tr.Series) != 2 || len(tr.Reference) != 2 || tr.Reference[0].Series != "systolic" || tr.Reference[0].Value != 140 {
		t.Fatalf("trend: %+v", tr)
	}
	if got := pts(tr.Series[0]); tr.Series[0].Name != "systolic" || got != "2026-06-14=142 2026-10-07=145 2026-12-02=148" {
		t.Errorf("systolic (oldest first, default window excludes 2025): %s", got)
	}
	if got := pts(tr.Series[1]); tr.Series[1].Name != "diastolic" || got != "2026-06-14=88 2026-10-07=90 2026-12-02=92" {
		t.Errorf("diastolic: %s", got)
	}
	if last := e.au.Entries[len(e.au.Entries)-1]; last.Action != "record.trend_read" || last.PatientID != patKen || last.Metadata["metric"] != "bp" {
		t.Errorf("audit: %+v", last)
	}

	t.Run("only systolic missing", func(t *testing.T) {
		// the database keeps both or none; the port may still deliver half a set, and the lines are built separately
		e := newEcgEnv(t)
		e.visits.Today = "2026-12-05"
		e.visits.Add(facA, domain.VisitRef{ID: visKen2, PatientID: patKen, Status: "done", Date: "2026-11-01"})
		dia := 80
		e.store.VisitDates[visKen2] = "2026-11-01"
		if _, _, err := e.store.SaveVitals(ctx, facA, visKen2, patKen, nurse.UserID, domain.Vitals{WeightKg: 70, BPDia: &dia}, time.Date(2026, 11, 1, 2, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		tr, err := e.svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: "bp"})
		if err != nil || len(tr.Series[0].Points) != 0 || pts(tr.Series[1]) != "2026-11-01=80" {
			t.Fatalf("%+v %v", tr, err)
		}
	})
	t.Run("explicit range and limit", func(t *testing.T) {
		tr, err := e.svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: "weight", From: "2025-01-01", To: "2026-12-31", Limit: 2})
		if err != nil || tr.Unit != "kg" || len(tr.Reference) != 0 || len(tr.Series) != 1 || pts(tr.Series[0]) != "2026-10-07=70 2026-12-02=70" {
			t.Fatalf("%+v %v", tr, err)
		}
	})
	t.Run("nurse reads vitals", func(t *testing.T) {
		if _, err := e.svc.Trend(ctx, nurse, patKen, service.TrendQuery{Metric: "hr"}); err != nil {
			t.Errorf("nurse hr: %v", err)
		}
	})
	t.Run("empty series is an empty list", func(t *testing.T) {
		tr, err := e.svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: "spo2"})
		if err != nil || len(tr.Series) != 1 || tr.Series[0].Points == nil || len(tr.Series[0].Points) != 0 {
			t.Fatalf("%+v %v", tr, err)
		}
	})
}

func TestTrendRulesAndIsolation(t *testing.T) {
	e := newEcgEnv(t)
	ctx := t.Context()
	e.visits.Add(facA, domain.VisitRef{ID: visKen2, PatientID: patKen, Status: "done", Date: "2026-12-01"})
	e.vitals(visKen2, "2026-12-01", domain.VitalsInput{WeightKg: fl(70)}, now)

	for _, p := range []authctx.Principal{admin, front, adminB} {
		if _, err := e.svc.Trend(ctx, p, patKen, service.TrendQuery{Metric: "bp"}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", p.Role, err)
		}
	}
	for _, m := range []string{"lab:hba1c", "iop"} {
		if _, err := e.svc.Trend(ctx, nurse, patKen, service.TrendQuery{Metric: m}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("nurse %s: %v", m, err)
		}
	}
	for _, m := range []string{"", "bmi", "lab:", "lab:HBA1C", "BP"} {
		if _, err := e.svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: m}); !errors.Is(err, domain.ErrUnknownMetric) {
			t.Errorf("metric %q: %v", m, err)
		}
	}
	if _, err := e.svc.Trend(ctx, doctorB, patKen, service.TrendQuery{Metric: "weight"}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("facility B: %v", err)
	}
	tr, err := e.svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: "weight"})
	if err != nil || len(tr.Series[0].Points) != 1 {
		t.Fatalf("%+v %v", tr, err)
	}
	for name, q := range map[string]service.TrendQuery{
		"bad from":       {Metric: "bp", From: "2026-13-01"},
		"bad to":         {Metric: "bp", To: "x"},
		"from after to":  {Metric: "bp", From: "2026-12-02", To: "2026-12-01"},
		"limit too high": {Metric: "bp", Limit: 201},
		"negative limit": {Metric: "bp", Limit: -1},
	} {
		var ve *domain.ValidationError
		if _, err := e.svc.Trend(ctx, doctor, patKen, q); !errors.As(err, &ve) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTrendLabs(t *testing.T) {
	e := newEcgEnv(t)
	ctx := t.Context()
	add := func(date string, v float64, unit string) {
		e.labs.Add(facA, patKen, "hba1c", domain.LabPoint{Date: date, Value: v, Unit: unit})
	}
	add("2026-10-01", 8.1, "%")
	add("2026-06-01", 8.9, "%")
	add("2026-12-01", 7.6, "%")
	e.labs.Add(facB, patBob, "hba1c", domain.LabPoint{Date: "2026-12-01", Value: 5, Unit: "%"})

	tr, err := e.svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: "lab:hba1c"})
	if err != nil || tr.Metric != "lab:hba1c" || tr.Unit != "%" || len(tr.Reference) != 1 || tr.Reference[0].Value != 7.0 || tr.Reference[0].Label != "Target 7.0" ||
		tr.Series[0].Name != "HbA1c" || pts(tr.Series[0]) != "2026-06-01=8.9 2026-10-01=8.1 2026-12-01=7.6" {
		t.Fatalf("%+v %v", tr, err)
	}

	t.Run("unit mismatch is rejected", func(t *testing.T) {
		add("2026-11-01", 62, "mmol/mol")
		if _, err := e.svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: "lab:hba1c"}); !errors.Is(err, domain.ErrUnitMismatch) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("unknown analyte takes the unit of its results", func(t *testing.T) {
		e.labs.Add(facA, patKen, "ldl", domain.LabPoint{Date: "2026-11-01", Value: 130, Unit: "mg/dL"})
		tr, err := e.svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: "lab:ldl"})
		if err != nil || tr.Unit != "mg/dL" || tr.Series[0].Name != "LDL" || len(tr.Reference) != 0 {
			t.Fatalf("%+v %v", tr, err)
		}
		e.labs.Add(facA, patKen, "ldl", domain.LabPoint{Date: "2026-12-01", Value: 3.3, Unit: "mmol/L"})
		if _, err := e.svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: "lab:ldl"}); !errors.Is(err, domain.ErrUnitMismatch) {
			t.Errorf("mixed units: %v", err)
		}
	})
	t.Run("no labs module", func(t *testing.T) {
		svc := service.New(e.store, e.au, e.visits, e.patient)
		tr, err := svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: "lab:hba1c"})
		if err != nil || tr.Unit != "%" || len(tr.Series[0].Points) != 0 {
			t.Fatalf("%+v %v", tr, err)
		}
	})
}

func TestTrendEyePressure(t *testing.T) {
	e := newEcgEnv(t)
	ctx := t.Context()
	e.visits.DayOf = func(at time.Time) string { return at.Add(7 * time.Hour).Format("2006-01-02") } // WIB
	e.visits.Today = "2026-12-05"
	exam := func(day time.Time, od, os float64) {
		e.clock = &day
		raw := fmt.Sprintf(`{"od":{"iop_mmhg":%g},"os":{"iop_mmhg":%g,"cup_disc":0.5}}`, od, os)
		if _, err := e.svc.CreateSpecialty(ctx, doctor, patKen, service.SpecialtyInput{Kind: "eye_exam", Data: json.RawMessage(raw)}); err != nil {
			t.Fatal(err)
		}
	}
	// 2026-12-01 18:00 UTC is already 2 December in Jakarta
	exam(time.Date(2026, 6, 14, 3, 0, 0, 0, time.UTC), 26, 24)
	exam(time.Date(2026, 10, 7, 3, 0, 0, 0, time.UTC), 24, 22)
	exam(time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC), 22, 20)
	late := time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC)
	e.clock = &late
	if _, err := e.svc.CreateSpecialty(ctx, doctor, patKen, service.SpecialtyInput{Kind: "eye_exam", Data: json.RawMessage(`{"os":{"va_with":"6/9"}}`)}); err != nil {
		t.Fatal(err)
	}
	tr, err := e.svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: "iop"})
	if err != nil || tr.Unit != "mmHg" || len(tr.Series) != 2 || tr.Reference[0].Value != 21 {
		t.Fatalf("%+v %v", tr, err)
	}
	if got := pts(tr.Series[0]); tr.Series[0].Name != "od" || got != "2026-06-14=26 2026-10-07=24 2026-12-02=22" {
		t.Errorf("od: %s", got)
	}
	if got := pts(tr.Series[1]); tr.Series[1].Name != "os" || got != "2026-06-14=24 2026-10-07=22 2026-12-02=20" {
		t.Errorf("os (the exam without pressure adds no point): %s", got)
	}
	tr, err = e.svc.Trend(ctx, doctor, patKen, service.TrendQuery{Metric: "iop", From: "2026-12-02", To: "2026-12-02"})
	if err != nil || pts(tr.Series[0]) != "2026-12-02=22" {
		t.Errorf("day range (local day, not UTC day): %+v %v", tr, err)
	}
	if got := e.au.Actions(); got[len(got)-1] != "record.trend_read" {
		t.Errorf("audit: %v", got)
	}
}

// --- specialty data ---

func TestSpecialtyData(t *testing.T) {
	e := newEcgEnv(t)
	ctx := t.Context()
	lesion := func(iga int) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"lesions":[{"n":1,"site":"Forehead","type":"Papules","count":14,"severity":"moderate"}],"iga_score":%d}`, iga))
	}
	a, err := e.svc.CreateSpecialty(ctx, doctor, patKen, service.SpecialtyInput{Kind: "lesion_map", VisitID: visKen, Data: lesion(3)})
	if err != nil {
		t.Fatal(err)
	}
	if a.Kind != "lesion_map" || a.PatientID != patKen || a.VisitID != visKen || a.CreatedBy.ID != doctor.UserID || !json.Valid(a.Data) {
		t.Fatalf("entry: %+v", a)
	}
	last := e.au.Entries[len(e.au.Entries)-1]
	if last.Action != "specialty_data.create" || last.ResourceID != a.ID || last.PatientID != patKen || last.Metadata["kind"] != "lesion_map" {
		t.Errorf("audit: %+v", last)
	}
	for k, v := range last.Metadata {
		if s, _ := v.(string); strings.Contains(s, "Forehead") || k == "data" || k == "iga_score" {
			t.Errorf("audit leaks data: %s=%v", k, v)
		}
	}
	*e.clock = e.clock.Add(time.Hour)
	b, _ := e.svc.CreateSpecialty(ctx, doctor2, patKen, service.SpecialtyInput{Kind: "lesion_map", Data: lesion(2)}) // append, never overwrite
	if _, err := e.svc.CreateSpecialty(ctx, doctor, patKen, service.SpecialtyInput{Kind: "care_plan", Data: json.RawMessage(`{"items":[{"title":"Foot exam","status":"do_today"}]}`)}); err != nil {
		t.Fatal(err)
	}

	t.Run("list is newest first, per kind, paged", func(t *testing.T) {
		p, err := e.svc.SpecialtyOfPatient(ctx, doctor, patKen, "lesion_map", 1, nil)
		if err != nil || len(p.Rows) != 1 || p.Rows[0].ID != b.ID || p.Next == nil {
			t.Fatalf("%+v %v", p, err)
		}
		p, err = e.svc.SpecialtyOfPatient(ctx, doctor, patKen, "lesion_map", 1, p.Next)
		if err != nil || len(p.Rows) != 1 || p.Rows[0].ID != a.ID || p.Next != nil {
			t.Fatalf("%+v %v", p, err)
		}
		p, _ = e.svc.SpecialtyOfPatient(ctx, doctor, patKen, "care_plan", 0, nil)
		if len(p.Rows) != 1 {
			t.Errorf("care plan: %d", len(p.Rows))
		}
		if got := e.au.Entries[len(e.au.Entries)-1]; got.Action != "specialty_data.read" || got.Metadata["kind"] != "care_plan" {
			t.Errorf("audit: %+v", got)
		}
	})
	t.Run("rules", func(t *testing.T) {
		for _, p := range []authctx.Principal{nurse, admin, front} {
			if _, err := e.svc.CreateSpecialty(ctx, p, patKen, service.SpecialtyInput{Kind: "lesion_map", Data: lesion(1)}); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("create as %s: %v", p.Role, err)
			}
			if _, err := e.svc.SpecialtyOfPatient(ctx, p, patKen, "lesion_map", 0, nil); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("list as %s: %v", p.Role, err)
			}
		}
		if _, err := e.svc.CreateSpecialty(ctx, doctorB, patKen, service.SpecialtyInput{Kind: "lesion_map", Data: lesion(1)}); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("facility B create: %v", err)
		}
		if _, err := e.svc.SpecialtyOfPatient(ctx, doctorB, patKen, "lesion_map", 0, nil); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("facility B list: %v", err)
		}
		if _, err := e.svc.CreateSpecialty(ctx, doctor, patKen, service.SpecialtyInput{Kind: "lesion_map", VisitID: visBob, Data: lesion(1)}); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("visit of facility B: %v", err)
		}
		assertFields(t, errOnly(e.svc.CreateSpecialty(ctx, doctor, patKen, service.SpecialtyInput{Kind: "nope", Data: lesion(1)})), "kind")
		assertFields(t, errOnly(e.svc.CreateSpecialty(ctx, doctor, patKen, service.SpecialtyInput{Kind: "lesion_map", VisitID: "x", Data: lesion(9)})), "visit_id", "data.iga_score")
		assertFields(t, errOnly(e.svc.SpecialtyOfPatient(ctx, doctor, patKen, "", 0, nil)), "kind")
		assertFields(t, errOnly(e.svc.SpecialtyOfPatient(ctx, doctor, patKen, "nope", 0, nil)), "kind")
		assertFields(t, errOnly(e.svc.SpecialtyOfPatient(ctx, doctor, patKen, "lesion_map", 101, nil)), "limit")
	})
	t.Run("a GP may record any kind", func(t *testing.T) {
		e.doctors.Set(doctor.UserID, "general")
		if _, err := e.svc.CreateSpecialty(ctx, doctor, patKen, service.SpecialtyInput{Kind: "treatment_plan", Data: json.RawMessage(`{"items":[{"tooth":"24","treatment":"x","visit_label":"Today","cost_idr":350000}]}`)}); err != nil {
			t.Error(err)
		}
	})
}
