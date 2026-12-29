package service_test

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
	"github.com/sangmul/medikmu-backend/internal/labs/labstest"
	"github.com/sangmul/medikmu-backend/internal/labs/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	fileOK  = "f0000000-0000-4000-8000-0000000000f1"
	filePNG = "f0000000-0000-4000-8000-0000000000f2"
	fileBig = "f0000000-0000-4000-8000-0000000000f3"
	fileTxt = "f0000000-0000-4000-8000-0000000000f4"
	fileSk  = "f0000000-0000-4000-8000-0000000000f5"
	fileOth = "f0000000-0000-4000-8000-0000000000f6"
)

type renv struct {
	*env
	files *labstest.Files
}

func newResultsEnv(t *testing.T) *renv {
	t.Helper()
	st := labstest.NewStore(
		domain.Test{Code: "CBC", Name: "Complete blood count", Sample: "blood", TATMinutes: 120, PriceIDR: 75000,
			Analytes: []domain.Analyte{{Code: "HGB", Name: "Hemoglobin", Unit: "g/dL", RefLow: 11, RefHigh: 14}, {Code: "WBC", Name: "White blood cells", Unit: "x10^3/uL", RefLow: 6, RefHigh: 14}}},
		domain.Test{Code: "DENGUE_NS1", Name: "Dengue NS1", Sample: "blood", TATMinutes: 120, PriceIDR: 180000},
		domain.Test{Code: "CRP", Name: "CRP", Sample: "blood", TATMinutes: 180, PriceIDR: 90000,
			Analytes: []domain.Analyte{{Code: "CRP", Name: "C-reactive protein", Unit: "mg/L", RefLow: 0, RefHigh: 5}}},
	)
	st.People[doctor.UserID] = "dr. Anindya"
	st.People[nurse.UserID] = "Nurse Dewi"
	st.People[patKen] = "Salsabila"
	visits, patients := labstest.NewVisits(), labstest.NewPatients()
	patients.Add(facA, patKen, "private")
	patients.Add(facB, patBob, "private")
	visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, DoctorID: doctor.UserID, Status: "in_room"})
	visits.Add(facB, domain.VisitRef{ID: visBob, PatientID: patBob, DoctorID: doctorB.UserID, Status: "in_room"})
	files := labstest.NewFiles()
	files.Add(nurse.UserID, "prodia-ns1.pdf", domain.FileInfo{ID: fileOK, Purpose: "lab_result", ContentType: "application/pdf", SizeBytes: 183204})
	files.Add(nurse.UserID, "scan.png", domain.FileInfo{ID: filePNG, Purpose: "lab_result", ContentType: "image/png; charset=binary", SizeBytes: 5 << 20})
	files.Add(nurse.UserID, "big.pdf", domain.FileInfo{ID: fileBig, Purpose: "lab_result", ContentType: "application/pdf", SizeBytes: 5<<20 + 1})
	files.Add(nurse.UserID, "notes.txt", domain.FileInfo{ID: fileTxt, Purpose: "lab_result", ContentType: "text/plain", SizeBytes: 10})
	files.Add(nurse.UserID, "sketch.png", domain.FileInfo{ID: fileSk, Purpose: "sketch", ContentType: "image/png", SizeBytes: 10})
	files.Add(doctor.UserID, "theirs.pdf", domain.FileInfo{ID: fileOth, Purpose: "lab_result", ContentType: "application/pdf", SizeBytes: 10})
	e := &env{store: st, visits: visits, billing: &labstest.Billing{}, notifier: &labstest.Notifier{}, au: &audit.Memory{}}
	e.svc = service.New(st, e.au, visits, patients, service.WithNotifier(e.notifier), service.WithFiles(files),
		service.WithClock(func() time.Time { return time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC) }))
	return &renv{env: e, files: files}
}

// order places an order as the doctor and returns the result ids by test code.
func (e *renv) order(t *testing.T, in domain.OrderInput) (domain.Order, map[string]string) {
	t.Helper()
	c, err := e.svc.CreateOrder(t.Context(), doctor, in)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, it := range c.Order.Items {
		ids[it.TestCode] = it.ResultID
	}
	return c.Order, ids
}

func (e *renv) held(t *testing.T, tests ...string) (domain.Order, map[string]string) {
	return e.order(t, domain.OrderInput{PatientID: patKen, VisitID: visKen, Tests: tests, Priority: "routine", Destination: "internal", WaitForVisit: true, Reason: "Mild anemia"})
}

func (e *renv) external(t *testing.T, tests ...string) (domain.Order, map[string]string) {
	return e.order(t, domain.OrderInput{PatientID: patKen, Tests: tests, Priority: "routine", Destination: "external", ExternalLabName: "Prodia", Reason: "Dengue"})
}

func vals(pairs ...any) []service.ValueInput {
	var out []service.ValueInput
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, service.ValueInput{AnalyteCode: pairs[i].(string), Value: pairs[i+1].(float64)})
	}
	return out
}

func inputErr(t *testing.T, err error, code string) map[string]string {
	t.Helper()
	var ie *domain.InputError
	if !errors.As(err, &ie) || ie.Code != code {
		t.Fatalf("want input error %s, got %v", code, err)
	}
	return ie.Fields
}

func TestEnterResultFlagsHoldsAndCompletes(t *testing.T) {
	e := newResultsEnv(t)
	order, ids := e.held(t, "CBC", "DENGUE_NS1")
	if e.visits.Status(visKen) != "at_lab" {
		t.Fatal("the order must hold the visit")
	}

	// Typed numbers are flagged by the server; the limit itself is normal. The visit stays at the lab: another test is out.
	got, err := e.svc.EnterResult(t.Context(), nurse, ids["CBC"], service.EntryInput{Values: vals("hgb", 10.1, "WBC", 14.0), Comment: "  Mild anemia  "})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "resulted" || got.Flag != "abnormal" || got.Comment != "Mild anemia" || len(got.Values) != 2 {
		t.Fatalf("result: %+v", got.Result)
	}
	if v := got.Values[0]; v.AnalyteCode != "HGB" || v.Flag != "low" || v.RefLow != 11 || v.RefHigh != 14 || v.Unit != "g/dL" || v.Name != "Hemoglobin" {
		t.Errorf("hgb: %+v", v)
	}
	if v := got.Values[1]; v.Flag != "normal" {
		t.Errorf("wbc at the limit: %+v", v)
	}
	if got.EnteredBy == nil || got.EnteredBy.ID != nurse.UserID || got.ResultedAt == nil || got.CollectedAt == nil || got.EnteredAt == nil {
		t.Errorf("who and when: %+v", got.Result)
	}
	if e.visits.Status(visKen) != "at_lab" {
		t.Errorf("visit moved with a test still pending: %s", e.visits.Status(visKen))
	}
	if o, _ := e.store.GetOrder(t.Context(), facA, order.ID); o.Status != "open" {
		t.Errorf("order %s while a test is pending", o.Status)
	}
	if len(e.notifier.Abnormal) != 1 || e.notifier.Abnormal[0] != doctor.UserID+":"+ids["CBC"] {
		t.Errorf("abnormal notification: %v", e.notifier.Abnormal)
	}
	if a := lastAudit(e.env); a.Action != "lab.result.enter" || a.ResourceID != ids["CBC"] || a.PatientID != patKen || a.ActorID != nurse.UserID || a.FacilityID != facA {
		t.Errorf("audit: %+v", a)
	} else if strings.Contains(strings.ToLower(strings.Join(metaStrings(a.Metadata), " ")), "anemia") || a.Metadata["values"] != nil {
		t.Errorf("audit leaks the result: %v", a.Metadata)
	}

	// The last held result brings the visit back and completes the order.
	if _, err := e.svc.EnterResult(t.Context(), nurse, ids["DENGUE_NS1"], service.EntryInput{Assessment: "normal"}); err != nil {
		t.Fatal(err)
	}
	if e.visits.Status(visKen) != "back_from_lab" {
		t.Errorf("visit %s, want back_from_lab", e.visits.Status(visKen))
	}
	if o, _ := e.store.GetOrder(t.Context(), facA, order.ID); o.Status != "completed" {
		t.Errorf("order %s, want completed", o.Status)
	}

	// Correcting a typing slip is allowed until review; a corrected normal result does not notify again.
	fixed, err := e.svc.EnterResult(t.Context(), nurse, ids["CBC"], service.EntryInput{Values: vals("HGB", 12.0, "WBC", 7.0)})
	if err != nil || fixed.Flag != "normal" || len(e.notifier.Abnormal) != 1 {
		t.Fatalf("correction: %+v %v %v", fixed.Result, err, e.notifier.Abnormal)
	}
	if got := fixed.Values[0].Value; got != 12 {
		t.Errorf("snapshot not replaced: %v", got)
	}
	// An abnormal re-save of a normal result notifies.
	if _, err := e.svc.EnterResult(t.Context(), nurse, ids["CBC"], service.EntryInput{Values: vals("HGB", 9.0, "WBC", 7.0)}); err != nil || len(e.notifier.Abnormal) != 2 {
		t.Fatalf("second abnormal: %v %v", err, e.notifier.Abnormal)
	}
}

func metaStrings(m map[string]any) []string {
	var out []string
	for k, v := range m {
		out = append(out, k)
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestVisitReturnsOnlyWhenTheLastHeldResultArrives(t *testing.T) {
	e := newResultsEnv(t)
	// Two held orders of one visit: the visit is at the lab once and returns after the last of the three tests.
	_, a := e.held(t, "CBC", "CRP")
	e.visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, DoctorID: doctor.UserID, Status: "in_room"}) // back in the room
	_, b := e.held(t, "DENGUE_NS1")
	if e.visits.Status(visKen) != "at_lab" {
		t.Fatal("not held")
	}
	enter := func(id string, in service.EntryInput) {
		t.Helper()
		if _, err := e.svc.EnterResult(t.Context(), nurse, id, in); err != nil {
			t.Fatal(err)
		}
	}
	enter(a["CBC"], service.EntryInput{Values: vals("HGB", 12.0, "WBC", 7.0)})
	enter(b["DENGUE_NS1"], service.EntryInput{Assessment: "abnormal"})
	if got := e.visits.Status(visKen); got != "at_lab" {
		t.Fatalf("returned too early: %s", got)
	}
	enter(a["CRP"], service.EntryInput{Values: vals("CRP", 3.0)})
	if got := e.visits.Status(visKen); got != "back_from_lab" {
		t.Fatalf("not returned after the last result: %s", got)
	}

	// An order that does not hold the visit never moves it.
	e2 := newResultsEnv(t)
	_, c := e2.order(t, domain.OrderInput{PatientID: patKen, VisitID: visKen, Tests: []string{"CRP"}, Priority: "routine", Destination: "internal"})
	if _, err := e2.svc.EnterResult(t.Context(), nurse, c["CRP"], service.EntryInput{Values: vals("CRP", 3.0)}); err != nil {
		t.Fatal(err)
	}
	if got := e2.visits.Status(visKen); got != "in_room" {
		t.Errorf("a non-holding order moved the visit: %s", got)
	}
	// A failing move is reported (saving again repeats it).
	e3 := newResultsEnv(t)
	_, d := e3.held(t, "CRP")
	e3.visits.Err = errors.New("appointments down")
	if _, err := e3.svc.EnterResult(t.Context(), nurse, d["CRP"], service.EntryInput{Values: vals("CRP", 3.0)}); err == nil {
		t.Fatal("the failed visit move must be reported")
	}
	e3.visits.Err = nil
	if _, err := e3.svc.EnterResult(t.Context(), nurse, d["CRP"], service.EntryInput{Values: vals("CRP", 3.0)}); err != nil || e3.visits.Status(visKen) != "back_from_lab" {
		t.Fatalf("retry: %v %s", err, e3.visits.Status(visKen))
	}
}

func TestEnterResultRoles(t *testing.T) {
	e := newResultsEnv(t)
	_, in := e.held(t, "CRP")
	_, out := e.external(t, "DENGUE_NS1")
	pharmacist := authctx.Principal{UserID: "10000000-0000-4000-8000-000000000009", FacilityID: facA, Role: "pharmacist"}
	for _, tc := range []struct {
		name string
		who  authctx.Principal
		id   string
		in   service.EntryInput
		ok   bool
	}{
		{"doctor cannot enter internal", doctor, in["CRP"], service.EntryInput{Values: vals("CRP", 3.0)}, false},
		{"doctor cannot upload", doctor, out["DENGUE_NS1"], service.EntryInput{FileID: fileOth}, false},
		{"staff cannot enter internal", staff, in["CRP"], service.EntryInput{Values: vals("CRP", 3.0)}, false},
		{"pharmacist cannot", pharmacist, in["CRP"], service.EntryInput{Values: vals("CRP", 3.0)}, false},
		{"nurse enters internal", nurse, in["CRP"], service.EntryInput{Values: vals("CRP", 3.0)}, true},
		{"admin enters internal", admin, in["CRP"], service.EntryInput{Values: vals("CRP", 4.0)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.svc.EnterResult(t.Context(), tc.who, tc.id, tc.in)
			if tc.ok != (err == nil) || (!tc.ok && !errors.Is(err, domain.ErrForbidden)) {
				t.Errorf("err = %v", err)
			}
		})
	}
	// The front desk records what an outside lab returned.
	e.files.Add(staff.UserID, "ns1.pdf", domain.FileInfo{ID: fileOth, Purpose: "lab_result", ContentType: "application/pdf", SizeBytes: 10})
	if _, err := e.svc.EnterResult(t.Context(), staff, out["DENGUE_NS1"], service.EntryInput{FileID: fileOth}); err != nil {
		t.Errorf("staff upload: %v", err)
	}
}

func TestEnterResultValidation(t *testing.T) {
	e := newResultsEnv(t)
	_, ids := e.held(t, "CBC", "DENGUE_NS1")
	inf := math.Inf(1)
	for _, tc := range []struct {
		name   string
		id     string
		in     service.EntryInput
		code   string // input error code, "" for invalid_request
		fields map[string]string
	}{
		{"missing analyte", ids["CBC"], service.EntryInput{Values: vals("HGB", 12.0)}, "values_incomplete", map[string]string{"WBC": "required"}},
		{"nothing typed", ids["CBC"], service.EntryInput{}, "values_incomplete", map[string]string{"HGB": "required", "WBC": "required"}},
		{"unknown analyte", ids["CBC"], service.EntryInput{Values: vals("HGB", 12.0, "WBC", 7.0, "XYZ", 1.0)}, "", map[string]string{"values[2].analyte_code": "unknown analyte"}},
		{"duplicate analyte", ids["CBC"], service.EntryInput{Values: vals("HGB", 12.0, "HGB", 11.0, "WBC", 7.0)}, "", map[string]string{"values[1].analyte_code": "duplicate analyte"}},
		{"negative", ids["CBC"], service.EntryInput{Values: vals("HGB", -1.0, "WBC", 7.0)}, "", map[string]string{"values[0].value": "must be a number of at least 0"}},
		{"infinite", ids["CBC"], service.EntryInput{Values: []service.ValueInput{{AnalyteCode: "HGB", Value: inf}, {AnalyteCode: "WBC", Value: 7}}}, "", map[string]string{"values[0].value": "must be a number of at least 0"}},
		{"nan", ids["CBC"], service.EntryInput{Values: []service.ValueInput{{AnalyteCode: "HGB", Value: math.NaN()}, {AnalyteCode: "WBC", Value: 7}}}, "", map[string]string{"values[0].value": "must be a number of at least 0"}},
		{"values on a test read by eye", ids["DENGUE_NS1"], service.EntryInput{Values: vals("HGB", 12.0), Assessment: "normal"}, "", map[string]string{"values[0].analyte_code": "unknown analyte"}},
		{"assessment required", ids["DENGUE_NS1"], service.EntryInput{Comment: "looks fine"}, "assessment_required", map[string]string{"assessment": "required"}},
		{"bad assessment", ids["DENGUE_NS1"], service.EntryInput{Assessment: "maybe"}, "", map[string]string{"assessment": "must be normal or abnormal"}},
		{"comment too long", ids["DENGUE_NS1"], service.EntryInput{Assessment: "normal", Comment: strings.Repeat("x", 2001)}, "", map[string]string{"comment": "must be at most 2000 characters"}},
		{"file on an internal result", ids["DENGUE_NS1"], service.EntryInput{Assessment: "normal", FileID: fileOK}, "", map[string]string{"result_file_id": "only for an outside lab"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.svc.EnterResult(t.Context(), nurse, tc.id, tc.in)
			var got map[string]string
			if tc.code != "" {
				got = inputErr(t, err, tc.code)
			} else {
				got = fields(t, err)
			}
			if len(got) != len(tc.fields) {
				t.Fatalf("fields %v, want %v", got, tc.fields)
			}
			for k, v := range tc.fields {
				if got[k] != v {
					t.Errorf("fields %v, want %v", got, tc.fields)
				}
			}
		})
	}
	// Nothing was stored by the refused entries.
	if r, _ := e.store.GetResult(t.Context(), facA, ids["CBC"]); r.Status != "waiting_for_sample" || len(r.Values) != 0 {
		t.Errorf("refused entry stored: %+v", r)
	}
	if e.visits.Status(visKen) != "at_lab" {
		t.Error("refused entries moved the visit")
	}
}

func TestOutsideLabUpload(t *testing.T) {
	e := newResultsEnv(t)
	_, ids := e.external(t, "DENGUE_NS1", "CBC")
	ns1, cbc := ids["DENGUE_NS1"], ids["CBC"]

	t.Run("a document is required", func(t *testing.T) {
		_, err := e.svc.EnterResult(t.Context(), nurse, ns1, service.EntryInput{Assessment: "abnormal"})
		inputErr(t, err, "file_required")
	})
	for _, tc := range []struct{ name, id string }{
		{"another purpose", fileSk}, {"not a PDF or image", fileTxt}, {"over 5 MB", fileBig}, {"somebody else's file", fileOth}, {"unknown", "f0000000-0000-4000-8000-0000000000ff"},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			_, err := e.svc.EnterResult(t.Context(), nurse, ns1, service.EntryInput{FileID: tc.id})
			if f := fields(t, err); f["result_file_id"] == "" {
				t.Errorf("fields: %v", f)
			}
			if e.files.AttachedTo(tc.id) != "" {
				t.Error("a refused file was claimed")
			}
		})
	}
	t.Run("not a uuid", func(t *testing.T) {
		_, err := e.svc.EnterResult(t.Context(), nurse, ns1, service.EntryInput{FileID: "nope"})
		if f := fields(t, err); f["result_file_id"] == "" {
			t.Errorf("fields: %v", f)
		}
	})
	t.Run("a document alone is a result without a reading", func(t *testing.T) {
		v, err := e.svc.EnterResult(t.Context(), nurse, ns1, service.EntryInput{FileID: fileOK})
		if err != nil {
			t.Fatal(err)
		}
		if v.Status != "resulted" || v.Flag != "" || v.FileID != fileOK || v.File == nil || v.File.Name != "prodia-ns1.pdf" || v.File.URL == "" || v.File.Size != 183204 {
			t.Fatalf("result: %+v file %+v", v.Result, v.File)
		}
		if v.CollectedAt != nil {
			t.Error("an outside result must not invent a collection time")
		}
		if e.files.AttachedTo(fileOK) != ns1 {
			t.Error("the document was not claimed by the result")
		}
	})
	t.Run("assessment and the same document again", func(t *testing.T) {
		v, err := e.svc.EnterResult(t.Context(), nurse, ns1, service.EntryInput{FileID: fileOK, Assessment: "abnormal", Comment: "Positive for NS1 antigen"})
		if err != nil || v.Flag != "abnormal" || v.File == nil {
			t.Fatalf("resave: %+v %v", v.Result, err)
		}
		// Re-saving without sending the file keeps the earlier one.
		v, err = e.svc.EnterResult(t.Context(), nurse, ns1, service.EntryInput{Assessment: "normal"})
		if err != nil || v.FileID != fileOK || v.Flag != "normal" {
			t.Fatalf("keep file: %+v %v", v.Result, err)
		}
	})
	t.Run("a subset of values is flagged; image of exactly 5 MB is accepted", func(t *testing.T) {
		v, err := e.svc.EnterResult(t.Context(), nurse, cbc, service.EntryInput{FileID: filePNG, Values: vals("HGB", 10.0)})
		if err != nil || v.Flag != "abnormal" || len(v.Values) != 1 || v.Values[0].Flag != "low" {
			t.Fatalf("subset: %+v %v", v.Result, err)
		}
	})
	t.Run("an outside order never moves a visit", func(t *testing.T) {
		if e.visits.Status(visKen) != "in_room" {
			t.Error("visit moved")
		}
	})
	t.Run("without a files module an upload is refused", func(t *testing.T) {
		patients := labstest.NewPatients()
		patients.Add(facA, patKen, "private")
		svc := service.New(e.store, e.au, e.visits, patients)
		c, err := svc.CreateOrder(t.Context(), doctor, domain.OrderInput{PatientID: patKen, Tests: []string{"CRP"}, Priority: "routine", Destination: "external", ExternalLabName: "Prodia"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.EnterResult(t.Context(), nurse, c.Order.Items[0].ResultID, service.EntryInput{FileID: fileOK}); !errors.Is(err, domain.ErrFilesUnavailable) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestReviewRules(t *testing.T) {
	e := newResultsEnv(t)
	_, ids := e.held(t, "CRP")
	id := ids["CRP"]

	if _, err := e.svc.ReviewResult(t.Context(), doctor, id, "early"); !errors.Is(err, domain.ErrResultPending) {
		t.Fatalf("pending: %v", err)
	}
	for _, who := range []authctx.Principal{nurse, admin, staff} {
		if _, err := e.svc.ReviewResult(t.Context(), who, id, ""); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s reviews: %v", who.Role, err)
		}
	}
	if _, err := e.svc.EnterResult(t.Context(), nurse, id, service.EntryInput{Values: vals("CRP", 12.0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ReviewResult(t.Context(), doctor, id, strings.Repeat("x", 2001)); fields(t, err)["interpretation"] == "" {
		t.Error("long interpretation accepted")
	}
	v, err := e.svc.ReviewResult(t.Context(), doctor2, id, "  Start treatment.  ") // any doctor of the facility
	if err != nil || !v.Reviewed() || v.ReviewedBy == nil || v.ReviewedBy.ID != doctor2.UserID || v.ReviewedAt == nil || v.Interpretation != "Start treatment." {
		t.Fatalf("review: %+v %v", v.Result, err)
	}
	if a := lastAudit(e.env); a.Action != "lab.result.review" || a.ResourceID != id || a.PatientID != patKen || a.ActorID != doctor2.UserID {
		t.Errorf("audit: %+v", a)
	} else if strings.Contains(strings.Join(metaStrings(a.Metadata), " "), "treatment") {
		t.Errorf("audit leaks the interpretation: %v", a.Metadata)
	}
	if _, err := e.svc.ReviewResult(t.Context(), doctor, id, ""); !errors.Is(err, domain.ErrAlreadyReviewed) {
		t.Errorf("review twice: %v", err)
	}
	// A reviewed result is final in the MVP.
	if _, err := e.svc.EnterResult(t.Context(), nurse, id, service.EntryInput{Values: vals("CRP", 1.0)}); !errors.Is(err, domain.ErrAlreadyReviewed) {
		t.Errorf("enter after review: %v", err)
	}
	// An optional interpretation.
	_, other := e.external(t, "DENGUE_NS1")
	if _, err := e.svc.EnterResult(t.Context(), nurse, other["DENGUE_NS1"], service.EntryInput{FileID: fileOK}); err != nil {
		t.Fatal(err)
	}
	if v, err := e.svc.ReviewResult(t.Context(), doctor, other["DENGUE_NS1"], ""); err != nil || !v.Reviewed() || v.Interpretation != "" {
		t.Errorf("empty interpretation: %+v %v", v.Result, err)
	}
}

func TestCancelledResultCannotBeEntered(t *testing.T) {
	e := newResultsEnv(t)
	o, ids := e.held(t, "CRP")
	if _, err := e.svc.CancelOrder(t.Context(), doctor, o.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.EnterResult(t.Context(), nurse, ids["CRP"], service.EntryInput{Values: vals("CRP", 3.0)}); !errors.Is(err, domain.ErrResultCancelled) {
		t.Errorf("enter: %v", err)
	}
	if _, err := e.svc.ReviewResult(t.Context(), doctor, ids["CRP"], ""); !errors.Is(err, domain.ErrResultCancelled) {
		t.Errorf("review: %v", err)
	}
	if page, err := e.svc.ListResults(t.Context(), nurse, domain.ResultFilter{}); err != nil || len(page.Results) != 0 || page.Counts.All != 0 {
		t.Errorf("cancelled listed: %+v %v", page, err)
	}
}

func TestListAndReadResults(t *testing.T) {
	e := newResultsEnv(t)
	_, held := e.held(t, "CBC", "DENGUE_NS1")
	_, ext := e.external(t, "DENGUE_NS1")
	enter := func(id string, in service.EntryInput) {
		t.Helper()
		if _, err := e.svc.EnterResult(t.Context(), nurse, id, in); err != nil {
			t.Fatal(err)
		}
	}
	enter(held["CBC"], service.EntryInput{Values: vals("HGB", 10.0, "WBC", 7.0)}) // abnormal
	enter(ext["DENGUE_NS1"], service.EntryInput{FileID: fileOK})                  // new document, no flag
	if _, err := e.svc.ReviewResult(t.Context(), doctor, ext["DENGUE_NS1"], "ok"); err != nil {
		t.Fatal(err)
	}
	// held DENGUE_NS1 stays pending.

	for _, tc := range []struct {
		status string
		want   int
	}{{"", 3}, {"all", 3}, {"pending", 1}, {"to_review", 1}, {"abnormal", 1}, {"reviewed", 1}} {
		page, err := e.svc.ListResults(t.Context(), doctor, domain.ResultFilter{Status: tc.status})
		if err != nil || len(page.Results) != tc.want {
			t.Fatalf("status %q: %d results, %v", tc.status, len(page.Results), err)
		}
		if c := page.Counts; c.All != 3 || c.Pending != 1 || c.ToReview != 1 || c.Abnormal != 1 || c.Reviewed != 1 {
			t.Errorf("counts under %q: %+v (they ignore the status filter)", tc.status, c)
		}
	}
	// Other filters narrow the counts; the status tab does not.
	page, _ := e.svc.ListResults(t.Context(), nurse, domain.ResultFilter{Destination: "external", Status: "pending"})
	if len(page.Results) != 0 || page.Counts.All != 1 || page.Counts.Reviewed != 1 || page.Counts.Pending != 0 {
		t.Errorf("destination filter: %+v", page)
	}
	if page, _ := e.svc.ListResults(t.Context(), nurse, domain.ResultFilter{TestCode: "cbc"}); len(page.Results) != 1 || page.Results[0].TestCode != "CBC" {
		t.Errorf("test code filter: %+v", page.Results)
	}
	if page, _ := e.svc.ListResults(t.Context(), nurse, domain.ResultFilter{PatientID: patBob}); len(page.Results) != 0 || page.Counts.All != 0 {
		t.Errorf("other patient: %+v", page)
	}
	// Pagination: a page of one, then the rest.
	p1, err := e.svc.ListResults(t.Context(), admin, domain.ResultFilter{Limit: 2})
	if err != nil || len(p1.Results) != 2 || p1.Next == nil {
		t.Fatalf("page 1: %+v %v", p1, err)
	}
	p2, err := e.svc.ListResults(t.Context(), admin, domain.ResultFilter{Limit: 2, Cursor: p1.Next})
	if err != nil || len(p2.Results) != 1 || p2.Next != nil || p2.Results[0].ID == p1.Results[0].ID || p2.Results[0].ID == p1.Results[1].ID {
		t.Fatalf("page 2: %+v %v", p2, err)
	}
	if a := lastAudit(e.env); a.Action != "lab.result.list" || a.Metadata["count"] != 1 && a.Metadata["count"] != 2 {
		t.Errorf("list audit: %+v", a)
	}
	for name, f := range map[string]domain.ResultFilter{
		"status": {Status: "done"}, "destination": {Destination: "x"}, "patient": {PatientID: "nope"}, "from": {From: "2026-13-01"},
		"to": {From: "2026-12-05", To: "2026-12-01"}, "limit": {Limit: 101},
	} {
		if _, err := e.svc.ListResults(t.Context(), doctor, f); len(fields(t, err)) == 0 {
			t.Errorf("%s accepted", name)
		}
	}

	// Reading: roles, facility, audit.
	if _, err := e.svc.ListResults(t.Context(), staff, domain.ResultFilter{}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff lists: %v", err)
	}
	if _, err := e.svc.GetResult(t.Context(), staff, held["CBC"]); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff reads: %v", err)
	}
	v, err := e.svc.GetResult(t.Context(), doctor, held["CBC"])
	if err != nil || len(v.Values) != 2 || v.Patient.FullName != "Salsabila" || v.Reason != "Mild anemia" || v.OrderedBy.FullName != "dr. Anindya" {
		t.Fatalf("get: %+v %v", v.Result, err)
	}
	if a := lastAudit(e.env); a.Action != "lab.result.read" || a.ResourceID != held["CBC"] || a.PatientID != patKen || len(a.Metadata) != 0 {
		t.Errorf("read audit: %+v", a)
	}
	if v, err := e.svc.GetResult(t.Context(), nurse, ext["DENGUE_NS1"]); err != nil || v.File == nil || v.Interpretation != "ok" {
		t.Errorf("get external: %+v %v", v, err)
	}
	if _, err := e.svc.GetResult(t.Context(), doctor, "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("bad id: %v", err)
	}
}

func TestResultsAreFacilityScoped(t *testing.T) {
	e := newResultsEnv(t)
	_, ids := e.held(t, "CRP")
	id := ids["CRP"]
	nurseB := authctx.Principal{UserID: "10000000-0000-4000-8000-0000000000b3", FacilityID: facB, Role: "nurse"}
	if _, err := e.svc.GetResult(t.Context(), doctorB, id); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("get: %v", err)
	}
	if _, err := e.svc.EnterResult(t.Context(), nurseB, id, service.EntryInput{Values: vals("CRP", 3.0)}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("enter: %v", err)
	}
	if _, err := e.svc.EnterResult(t.Context(), nurse, id, service.EntryInput{Values: vals("CRP", 3.0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ReviewResult(t.Context(), doctorB, id, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("review: %v", err)
	}
	if page, err := e.svc.ListResults(t.Context(), doctorB, domain.ResultFilter{}); err != nil || len(page.Results) != 0 || page.Counts.All != 0 {
		t.Errorf("list: %+v %v", page, err)
	}
	if _, err := e.svc.PatientValues(t.Context(), doctorB, patKen, domain.ValueQuery{Latest: true}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("values of another facility's patient: %v", err)
	}
	if ok, _ := e.svc.CanReadResultFile(t.Context(), doctorB, id); ok {
		t.Error("another facility may read the document")
	}
	if ok, _ := e.svc.CanReadResultFile(t.Context(), doctor, id); !ok {
		t.Error("the facility's doctor may not read the document")
	}
	if ok, _ := e.svc.CanReadResultFile(t.Context(), staff, id); ok {
		t.Error("staff may read the document")
	}
	// Nothing leaked into the other facility's counters.
	if n, _ := e.svc.PendingResults(t.Context(), facB, patKen); n != 0 {
		t.Errorf("pending of another facility: %d", n)
	}
}

func TestPatientValues(t *testing.T) {
	e := newResultsEnv(t)
	at := time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)
	// Three CBC results on three days, entered with a moving clock.
	var ids []string
	for i, hgb := range []float64{10.0, 11.5, 13.0} {
		patients := labstest.NewPatients()
		patients.Add(facA, patKen, "private")
		day := at.AddDate(0, 0, i)
		svc := service.New(e.store, e.au, e.visits, patients, service.WithClock(func() time.Time { return day }))
		c, err := svc.CreateOrder(t.Context(), doctor, domain.OrderInput{PatientID: patKen, Tests: []string{"CBC"}, Priority: "routine", Destination: "internal"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.EnterResult(t.Context(), nurse, c.Order.Items[0].ResultID, service.EntryInput{Values: vals("HGB", hgb, "WBC", 7.0)}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, c.Order.Items[0].ResultID)
		e.svc = svc
	}
	series, err := e.svc.PatientValues(t.Context(), doctor, patKen, domain.ValueQuery{Code: "hgb"})
	if err != nil || len(series) != 3 || series[0].Date != "2026-12-02" || series[2].Date != "2026-12-04" || series[0].Value != 10 || series[0].Flag != "low" ||
		series[1].Flag != "normal" || series[2].Flag != "normal" || series[2].ResultID != ids[2] || series[0].RefLow != 11 {
		t.Fatalf("series: %+v %v", series, err)
	}
	if lim, _ := e.svc.PatientValues(t.Context(), nurse, patKen, domain.ValueQuery{Code: "HGB", Limit: 2}); len(lim) != 2 || lim[0].Date != "2026-12-03" || lim[1].Date != "2026-12-04" {
		t.Errorf("the newest two, oldest first: %+v", lim)
	}
	if rng, _ := e.svc.PatientValues(t.Context(), nurse, patKen, domain.ValueQuery{Code: "HGB", From: "2026-12-03", To: "2026-12-03"}); len(rng) != 1 || rng[0].Value != 11.5 {
		t.Errorf("range: %+v", rng)
	}
	latest, err := e.svc.PatientValues(t.Context(), doctor, patKen, domain.ValueQuery{Latest: true})
	if err != nil || len(latest) != 2 || latest[0].AnalyteCode != "HGB" || latest[0].Value != 13 || latest[1].AnalyteCode != "WBC" || latest[1].Date != "2026-12-04" {
		t.Fatalf("latest: %+v %v", latest, err)
	}
	if a := lastAudit(e.env); a.Action != "lab.value.read" || a.PatientID != patKen || a.Metadata["analyte_code"] != "" {
		t.Errorf("audit: %+v", a)
	}
	if none, _ := e.svc.PatientValues(t.Context(), doctor, patKen, domain.ValueQuery{Code: "HBA1C"}); len(none) != 0 {
		t.Errorf("unknown analyte: %+v", none)
	}
	if _, err := e.svc.PatientValues(t.Context(), staff, patKen, domain.ValueQuery{Latest: true}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
	for name, q := range map[string]domain.ValueQuery{"neither": {}, "bad code": {Code: "no way"}, "bad from": {Code: "HGB", From: "x"}, "limit": {Code: "HGB", Limit: 201}} {
		if _, err := e.svc.PatientValues(t.Context(), doctor, patKen, q); len(fields(t, err)) == 0 {
			t.Errorf("%s accepted", name)
		}
	}
	// The records ports.
	pts, _ := e.svc.AnalyteSeries(t.Context(), facA, patKen, "hgb", "", "", 24)
	recent, _ := e.svc.RecentResults(t.Context(), facA, patKen, 2)
	if len(pts) != 3 || len(recent) != 2 || recent[0].ID != ids[2] || recent[0].Day != "2026-12-04" {
		t.Errorf("ports: %d points, %+v", len(pts), recent)
	}
}
