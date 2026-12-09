package service_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
	"github.com/sangmul/medikmu-backend/internal/records/recordstest"
	"github.com/sangmul/medikmu-backend/internal/records/service"
)

const (
	facA     = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB     = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	patKen   = "c0000000-0000-4000-8000-00000000000c"
	patBob   = "c0000000-0000-4000-8000-0000000000bb"
	visKen   = "d0000000-0000-4000-8000-00000000000d"
	visKen2  = "d0000000-0000-4000-8000-00000000002d"
	visDone  = "d0000000-0000-4000-8000-0000000000dd"
	visNoPat = "d0000000-0000-4000-8000-0000000000ee"
	visBob   = "d0000000-0000-4000-8000-0000000000bb"
)

var now = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

func who(user, facility, role string) authctx.Principal {
	return authctx.Principal{UserID: user, FacilityID: facility, Role: role}
}

var (
	doctor  = who("10000000-0000-4000-8000-000000000001", facA, "doctor")
	doctor2 = who("10000000-0000-4000-8000-000000000002", facA, "doctor")
	nurse   = who("10000000-0000-4000-8000-000000000003", facA, "nurse")
	front   = who("10000000-0000-4000-8000-000000000004", facA, "staff")
	admin   = who("10000000-0000-4000-8000-000000000005", facA, "admin")
	adminB  = who("10000000-0000-4000-8000-000000000006", facB, "admin")
	doctorB = who("10000000-0000-4000-8000-000000000007", facB, "doctor")
)

type env struct {
	svc   *service.Service
	store *recordstest.Store
	au    *audit.Memory
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st := recordstest.NewStore(
		domain.Icd10{Code: "J06.9", Name: "Acute upper respiratory infection, unspecified", NameID: "Infeksi saluran napas atas akut", Group: "Respiratory"},
		domain.Icd10{Code: "I10", Name: "Essential hypertension", NameID: "Hipertensi esensial", Group: "Circulatory"},
	)
	for _, p := range []authctx.Principal{doctor, doctor2, nurse, front, admin, adminB, doctorB} {
		st.AddUser(p.UserID, "User "+p.Role)
	}
	visits, patients := recordstest.NewVisits(), recordstest.NewPatients()
	patients.Add(facA, patKen)
	patients.Add(facB, patBob)
	open := func(id, fac, pat, status string) {
		visits.Add(fac, domain.VisitRef{ID: id, PatientID: pat, Status: status, Date: "2026-12-01"})
	}
	open(visKen, facA, patKen, "in_room")
	open(visKen2, facA, patKen, "waiting")
	open(visDone, facA, patKen, "done")
	open(visNoPat, facA, "", "booked")
	open(visBob, facB, patBob, "in_room")
	au := &audit.Memory{}
	return &env{svc: service.New(st, au, visits, patients, service.WithClock(func() time.Time { return now })), store: st, au: au}
}

func fp(x float64) *float64 { return &x }

func weight(kg float64) domain.VitalsInput { return domain.VitalsInput{WeightKg: fp(kg)} }

func isValidation(err error, field string) bool {
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		return false
	}
	_, ok := ve.Fields[field]
	return ok
}

func TestPutVitalsRolesAndVisitRules(t *testing.T) {
	tests := []struct {
		name    string
		who     authctx.Principal
		visit   string
		in      domain.VitalsInput
		wantErr error
	}{
		{"nurse", nurse, visKen, weight(11.8), nil},
		{"doctor", doctor, visKen, weight(11.8), nil},
		{"front desk cannot measure", front, visKen, weight(11.8), domain.ErrForbidden},
		{"admin cannot measure", admin, visKen, weight(11.8), domain.ErrForbidden},
		{"no facility", authctx.Principal{UserID: nurse.UserID}, visKen, weight(11.8), domain.ErrForbidden},
		{"visit of another facility", nurse, visBob, weight(11.8), domain.ErrNotFound},
		{"unknown visit", nurse, "d0000000-0000-4000-8000-000000000999", weight(11.8), domain.ErrNotFound},
		{"not a uuid", nurse, "x", weight(11.8), domain.ErrNotFound},
		{"done visit is closed", nurse, visDone, weight(11.8), domain.ErrVisitClosed},
		{"visit without registered patient", nurse, visNoPat, weight(11.8), domain.ErrVisitNoPatient},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			_, _, err := e.svc.PutVitals(t.Context(), tc.who, tc.visit, tc.in)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil && len(e.au.Entries) != 0 {
				t.Fatalf("failed write was audited: %v", e.au.Actions())
			}
		})
	}
}

func TestPutVitalsValidationAndReplace(t *testing.T) {
	e := newEnv(t)
	_, _, err := e.svc.PutVitals(t.Context(), nurse, visKen, domain.VitalsInput{WeightKg: fp(0)})
	if !isValidation(err, "weight_kg") {
		t.Fatalf("want weight_kg validation error, got %v", err)
	}

	v, created, err := e.svc.PutVitals(t.Context(), nurse, visKen, weight(11.8))
	if err != nil || !created || v.PatientID != patKen || v.MeasuredBy.ID != nurse.UserID || v.MeasuredBy.FullName != "User nurse" {
		t.Fatalf("first save: %+v created=%v err=%v", v, created, err)
	}
	v, created, err = e.svc.PutVitals(t.Context(), doctor, visKen, domain.VitalsInput{WeightKg: fp(12), TempC: fp(38.2)})
	if err != nil || created || v.WeightKg != 12 || v.MeasuredBy.ID != doctor.UserID {
		t.Fatalf("replace: %+v created=%v err=%v", v, created, err)
	}
	got, err := e.svc.VisitVitals(t.Context(), nurse, visKen)
	if err != nil || got.WeightKg != 12 || got.TempC == nil {
		t.Fatalf("read after replace: %+v %v", got, err)
	}
	if h := e.store.History(facA, visKen); len(h) != 1 || h[0].WeightKg != 11.8 {
		t.Fatalf("history keeps the replaced set: %+v", h)
	}
}

func TestVitalsReadRolesIsolationAndAudit(t *testing.T) {
	e := newEnv(t)
	if _, _, err := e.svc.PutVitals(t.Context(), nurse, visKen, weight(11.8)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []authctx.Principal{nurse, doctor, admin} {
		if _, err := e.svc.VisitVitals(t.Context(), p, visKen); err != nil {
			t.Errorf("%s read visit vitals: %v", p.Role, err)
		}
	}
	if _, err := e.svc.VisitVitals(t.Context(), front, visKen); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("front desk read: %v", err)
	}
	if _, err := e.svc.VisitVitals(t.Context(), adminB, visKen); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another facility read: %v", err)
	}
	if _, err := e.svc.VisitVitals(t.Context(), nurse, visKen2); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("no vitals yet: %v", err)
	}

	// Patient history: doctor and nurse only; a patient of another facility is not found.
	for _, p := range []authctx.Principal{nurse, doctor} {
		page, err := e.svc.PatientVitals(t.Context(), p, patKen, service.VitalsQuery{})
		if err != nil || len(page.Rows) != 1 {
			t.Errorf("%s history: %+v %v", p.Role, page, err)
		}
	}
	for _, p := range []authctx.Principal{admin, front} {
		if _, err := e.svc.PatientVitals(t.Context(), p, patKen, service.VitalsQuery{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s history: %v", p.Role, err)
		}
	}
	if _, err := e.svc.PatientVitals(t.Context(), doctorB, patKen, service.VitalsQuery{}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another facility's patient: %v", err)
	}
	if _, err := e.svc.PatientVitals(t.Context(), doctor, patBob, service.VitalsQuery{}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("patient of another facility: %v", err)
	}
	if _, err := e.svc.PatientVitals(t.Context(), doctor, patKen, service.VitalsQuery{From: "01-12-2026", Limit: 500}); !isValidation(err, "from") || !isValidation(err, "limit") {
		t.Errorf("bad query: %v", err)
	}

	// Audit: one write, then a read per successful read, ids only.
	wantActions := []string{"vitals.write", "vitals.read", "vitals.read", "vitals.read", "vitals.read", "vitals.read"}
	if got := e.au.Actions(); !slices.Equal(got, wantActions) {
		t.Fatalf("audit actions: %v", got)
	}
	for _, en := range e.au.Entries {
		if en.FacilityID != facA || en.PatientID != patKen || en.Resource != "vitals" {
			t.Errorf("audit entry: %+v", en)
		}
		for k, v := range en.Metadata {
			if s, ok := v.(string); ok && s != visKen {
				t.Errorf("audit metadata %s=%q is not an id", k, s)
			}
		}
	}
}

func TestVitalsFailClosedOnAuditFailure(t *testing.T) {
	e := newEnv(t)
	if _, _, err := e.svc.PutVitals(t.Context(), nurse, visKen, weight(11.8)); err != nil {
		t.Fatal(err)
	}
	e.au.Err = errors.New("audit down")
	if _, err := e.svc.VisitVitals(t.Context(), nurse, visKen); err == nil {
		t.Error("visit vitals returned data although the audit failed")
	}
	if _, err := e.svc.PatientVitals(t.Context(), nurse, patKen, service.VitalsQuery{}); err == nil {
		t.Error("patient vitals returned data although the audit failed")
	}
	if _, err := e.svc.ListDiagnoses(t.Context(), doctor, patKen, service.DiagnosisQuery{}); err == nil {
		t.Error("diagnoses returned data although the audit failed")
	}
}

func TestPatientVitalsPaging(t *testing.T) {
	e := newEnv(t)
	for i, v := range []string{visKen, visKen2} {
		e.store.VisitDates[v] = []string{"2026-11-01", "2026-12-01"}[i]
		e.svc2(t, v, i)
	}
	page, err := e.svc.PatientVitals(t.Context(), doctor, patKen, service.VitalsQuery{Limit: 1})
	if err != nil || len(page.Rows) != 1 || page.Next == nil || page.Rows[0].VisitID != visKen2 {
		t.Fatalf("page 1: %+v %v", page, err)
	}
	page, err = e.svc.PatientVitals(t.Context(), doctor, patKen, service.VitalsQuery{Limit: 1, Cursor: page.Next})
	if err != nil || len(page.Rows) != 1 || page.Next != nil || page.Rows[0].VisitID != visKen {
		t.Fatalf("page 2: %+v %v", page, err)
	}
	page, err = e.svc.PatientVitals(t.Context(), doctor, patKen, service.VitalsQuery{To: "2026-11-30"})
	if err != nil || len(page.Rows) != 1 || page.Rows[0].VisitID != visKen {
		t.Fatalf("date filter: %+v %v", page, err)
	}
}

// svc2 saves vitals for a visit at a distinct clock time so the ordering is deterministic.
func (e *env) svc2(t *testing.T, visit string, i int) {
	t.Helper()
	s := service.New(e.store, e.au, e.visits(), e.patients(), service.WithClock(func() time.Time { return now.Add(time.Duration(i) * time.Hour) }))
	if _, _, err := s.PutVitals(t.Context(), nurse, visit, weight(10+float64(i))); err != nil {
		t.Fatal(err)
	}
}

func (e *env) visits() *recordstest.Visits {
	v := recordstest.NewVisits()
	v.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, Status: "in_room", Date: "2026-11-01"})
	v.Add(facA, domain.VisitRef{ID: visKen2, PatientID: patKen, Status: "waiting", Date: "2026-12-01"})
	return v
}

func (e *env) patients() *recordstest.Patients {
	p := recordstest.NewPatients()
	p.Add(facA, patKen)
	return p
}

func TestCreateDiagnosis(t *testing.T) {
	in := func(mod func(*service.DiagnosisInput)) service.DiagnosisInput {
		d := service.DiagnosisInput{VisitID: visKen, Code: "J06.9", Title: "Acute URI", Kind: "primary", Status: "active", Note: "cough", Since: "2026-12-01"}
		if mod != nil {
			mod(&d)
		}
		return d
	}
	tests := []struct {
		name    string
		who     authctx.Principal
		patient string
		in      service.DiagnosisInput
		wantErr error
		field   string // validation field expected
	}{
		{"doctor", doctor, patKen, in(nil), nil, ""},
		{"nurse cannot", nurse, patKen, in(nil), domain.ErrForbidden, ""},
		{"admin cannot", admin, patKen, in(nil), domain.ErrForbidden, ""},
		{"front desk cannot", front, patKen, in(nil), domain.ErrForbidden, ""},
		{"patient of another facility", doctor, patBob, in(nil), domain.ErrNotFound, ""},
		{"patient of this facility, doctor of another", doctorB, patKen, in(nil), domain.ErrNotFound, ""},
		{"visit of another facility", doctorB, patBob, in(func(d *service.DiagnosisInput) { d.VisitID = visKen }), domain.ErrNotFound, ""},
		{"visit of another patient", doctor, patKen, in(func(d *service.DiagnosisInput) { d.VisitID = visBob }), domain.ErrNotFound, ""},
		{"working diagnosis without code", doctor, patKen, in(func(d *service.DiagnosisInput) { d.Code = ""; d.Kind = "secondary" }), nil, ""},
		{"without a visit", doctor, patKen, in(func(d *service.DiagnosisInput) { d.VisitID = "" }), nil, ""},
		{"lower case code with no dot is normalized", doctor, patKen, in(func(d *service.DiagnosisInput) { d.Code = "j069" }), nil, ""},
		{"title required", doctor, patKen, in(func(d *service.DiagnosisInput) { d.Title = "  " }), nil, "title"},
		{"title too long", doctor, patKen, in(func(d *service.DiagnosisInput) { d.Title = strings.Repeat("x", 201) }), nil, "title"},
		{"bad code shape", doctor, patKen, in(func(d *service.DiagnosisInput) { d.Code = "banana" }), nil, "code"},
		{"unknown code", doctor, patKen, in(func(d *service.DiagnosisInput) { d.Code = "Z99.9" }), domain.ErrUnknownIcd10, ""},
		{"bad kind", doctor, patKen, in(func(d *service.DiagnosisInput) { d.Kind = "main" }), nil, "kind"},
		{"bad status", doctor, patKen, in(func(d *service.DiagnosisInput) { d.Status = "gone" }), nil, "status"},
		{"bad since", doctor, patKen, in(func(d *service.DiagnosisInput) { d.Since = "yesterday" }), nil, "since"},
		{"since in the future", doctor, patKen, in(func(d *service.DiagnosisInput) { d.Since = "2026-12-02" }), nil, "since"},
		{"note too long", doctor, patKen, in(func(d *service.DiagnosisInput) { d.Note = strings.Repeat("n", 1001) }), nil, "note"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			d, err := e.svc.CreateDiagnosis(t.Context(), tc.who, tc.patient, tc.in)
			switch {
			case tc.field != "":
				if !isValidation(err, tc.field) {
					t.Fatalf("want validation error on %q, got %v", tc.field, err)
				}
			case !errors.Is(err, tc.wantErr):
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				if len(e.au.Entries) != 0 {
					t.Fatalf("failed create was audited: %v", e.au.Actions())
				}
				return
			}
			if got := e.au.Actions(); !slices.Equal(got, []string{"diagnosis.create"}) {
				t.Fatalf("audit: %v", got)
			}
			if en := e.au.Entries[0]; en.PatientID != patKen || en.ResourceID != d.ID || en.Resource != "diagnosis" {
				t.Fatalf("audit entry: %+v", en)
			}
		})
	}
}

func TestCreateDiagnosisDefaultsAndCode(t *testing.T) {
	e := newEnv(t)
	d, err := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, service.DiagnosisInput{Code: "j069", Title: "  URI  "})
	if err != nil {
		t.Fatal(err)
	}
	if d.Code != "J06.9" || !d.HasCode() || d.Title != "URI" || d.Kind != "secondary" || d.Status != "active" || d.Since != "2026-12-01" ||
		d.ResolvedOn != "" || d.AddedBy.ID != doctor.UserID || d.AddedBy.FullName != "User doctor" {
		t.Fatalf("defaults: %+v", d)
	}
	w, err := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, service.DiagnosisInput{Title: "Suspected allergy", Status: "workup"})
	if err != nil || w.HasCode() || w.Code != "" {
		t.Fatalf("working diagnosis: %+v %v", w, err)
	}
	r, err := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, service.DiagnosisInput{Title: "Old", Status: "resolved", Since: "2026-11-01"})
	if err != nil || r.ResolvedOn != "2026-12-01" {
		t.Fatalf("resolved at creation: %+v %v", r, err)
	}
}

func TestPrimaryExists(t *testing.T) {
	e := newEnv(t)
	primary := service.DiagnosisInput{VisitID: visKen, Title: "Acute URI", Kind: "primary"}
	first, err := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, primary)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.CreateDiagnosis(t.Context(), doctor2, patKen, primary); !errors.Is(err, domain.ErrPrimaryExists) {
		t.Fatalf("second primary: %v", err)
	}
	// Another visit and secondary diagnoses are fine.
	if _, err := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, service.DiagnosisInput{VisitID: visKen2, Title: "x", Kind: "primary"}); err != nil {
		t.Fatalf("primary on another visit: %v", err)
	}
	sec, err := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, service.DiagnosisInput{VisitID: visKen, Title: "Rhinitis", Kind: "secondary"})
	if err != nil {
		t.Fatal(err)
	}
	// Promoting a secondary to primary conflicts; once the primary is removed it works.
	primaryKind := "primary"
	if _, err := e.svc.UpdateDiagnosis(t.Context(), doctor, sec.ID, service.DiagnosisPatch{Kind: &primaryKind}); !errors.Is(err, domain.ErrPrimaryExists) {
		t.Fatalf("promote: %v", err)
	}
	if err := e.svc.RemoveDiagnosis(t.Context(), doctor, first.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.UpdateDiagnosis(t.Context(), doctor, sec.ID, service.DiagnosisPatch{Kind: &primaryKind}); err != nil {
		t.Fatalf("promote after removal: %v", err)
	}
}

func TestUpdateDiagnosis(t *testing.T) {
	str := func(s string) *string { return &s }
	tests := []struct {
		name    string
		who     authctx.Principal
		id      func(created string) string
		patch   service.DiagnosisPatch
		check   func(t *testing.T, d domain.Diagnosis)
		wantErr error
		field   string
	}{
		{"resolve with date and note", doctor2, same, service.DiagnosisPatch{Status: str("resolved"), ResolvedOn: str("2026-11-30"), Note: str("Resolved after 5 days")}, func(t *testing.T, d domain.Diagnosis) {
			if d.Status != "resolved" || d.ResolvedOn != "2026-11-30" || d.Note != "Resolved after 5 days" || d.AddedBy.ID != doctor.UserID {
				t.Fatalf("%+v", d)
			}
		}, nil, ""},
		{"resolve defaults to today", doctor, same, service.DiagnosisPatch{Status: str("resolved")}, func(t *testing.T, d domain.Diagnosis) {
			if d.ResolvedOn != "2026-12-01" {
				t.Fatalf("%+v", d)
			}
		}, nil, ""},
		{"set and clear the code", doctor, same, service.DiagnosisPatch{Code: str("")}, func(t *testing.T, d domain.Diagnosis) {
			if d.HasCode() {
				t.Fatalf("%+v", d)
			}
		}, nil, ""},
		{"change code", doctor, same, service.DiagnosisPatch{Code: str("i10")}, func(t *testing.T, d domain.Diagnosis) {
			if d.Code != "I10" {
				t.Fatalf("%+v", d)
			}
		}, nil, ""},
		{"unknown code", doctor, same, service.DiagnosisPatch{Code: str("Z99.9")}, nil, domain.ErrUnknownIcd10, ""},
		{"bad code", doctor, same, service.DiagnosisPatch{Code: str("zz")}, nil, nil, "code"},
		{"resolution date without resolved", doctor, same, service.DiagnosisPatch{ResolvedOn: str("2026-12-01")}, nil, nil, "resolved_on"},
		{"resolution date before since", doctor, same, service.DiagnosisPatch{Status: str("resolved"), ResolvedOn: str("2026-10-01")}, nil, nil, "resolved_on"},
		{"resolution date in the future", doctor, same, service.DiagnosisPatch{Status: str("resolved"), ResolvedOn: str("2026-12-25")}, nil, nil, "resolved_on"},
		{"empty title", doctor, same, service.DiagnosisPatch{Title: str(" ")}, nil, nil, "title"},
		{"empty patch", doctor, same, service.DiagnosisPatch{}, nil, nil, "body"},
		{"nurse cannot", nurse, same, service.DiagnosisPatch{Note: str("x")}, nil, domain.ErrForbidden, ""},
		{"other facility", doctorB, same, service.DiagnosisPatch{Note: str("x")}, nil, domain.ErrNotFound, ""},
		{"unknown id", doctor, func(string) string { return "e0000000-0000-4000-8000-000000000999" }, service.DiagnosisPatch{Note: str("x")}, nil, domain.ErrNotFound, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			created, err := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, service.DiagnosisInput{Code: "J06.9", Title: "Acute URI", Since: "2026-11-15"})
			if err != nil {
				t.Fatal(err)
			}
			before := len(e.au.Entries)
			d, err := e.svc.UpdateDiagnosis(t.Context(), tc.who, tc.id(created.ID), tc.patch)
			switch {
			case tc.field != "":
				if !isValidation(err, tc.field) {
					t.Fatalf("want validation error on %q, got %v", tc.field, err)
				}
			case !errors.Is(err, tc.wantErr):
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				if len(e.au.Entries) != before {
					t.Fatalf("failed update was audited: %v", e.au.Actions())
				}
				return
			}
			tc.check(t, d)
			if got := e.au.Actions(); got[len(got)-1] != "diagnosis.update" {
				t.Fatalf("audit: %v", got)
			}
		})
	}
}

func same(id string) string { return id }

func TestResolvedOnClearedWhenReopened(t *testing.T) {
	e := newEnv(t)
	created, _ := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, service.DiagnosisInput{Title: "x", Status: "resolved"})
	active := "active"
	d, err := e.svc.UpdateDiagnosis(t.Context(), doctor, created.ID, service.DiagnosisPatch{Status: &active})
	if err != nil || d.ResolvedOn != "" || d.Status != "active" {
		t.Fatalf("reopen: %+v %v", d, err)
	}
}

func TestSoftRemoveAndList(t *testing.T) {
	e := newEnv(t)
	a, _ := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, service.DiagnosisInput{VisitID: visKen, Code: "J06.9", Title: "A", Status: "active"})
	b, _ := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, service.DiagnosisInput{Title: "B (no code)", Status: "workup"})
	c, _ := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, service.DiagnosisInput{Title: "C", Status: "resolved"})

	ids := func(p service.DiagnosisPage) []string {
		var out []string
		for _, d := range p.Rows {
			out = append(out, d.ID)
		}
		return out
	}
	page, err := e.svc.ListDiagnoses(t.Context(), nurse, patKen, service.DiagnosisQuery{})
	if err != nil || !slices.Equal(ids(page), []string{c.ID, b.ID, a.ID}) {
		t.Fatalf("newest first: %v %v", ids(page), err)
	}
	if err := e.svc.RemoveDiagnosis(t.Context(), doctor2, b.ID, "entered by mistake"); err != nil {
		t.Fatal(err)
	}
	page, _ = e.svc.ListDiagnoses(t.Context(), admin, patKen, service.DiagnosisQuery{})
	if !slices.Equal(ids(page), []string{c.ID, a.ID}) {
		t.Fatalf("removed entries must be hidden: %v", ids(page))
	}
	page, _ = e.svc.ListDiagnoses(t.Context(), doctor, patKen, service.DiagnosisQuery{IncludeRemoved: true})
	if len(page.Rows) != 3 || page.Rows[1].RemovedAt == nil || page.Rows[1].RemovedReason != "entered by mistake" {
		t.Fatalf("include_removed: %+v", page.Rows)
	}
	// A removed diagnosis can be neither changed nor removed again.
	note := "x"
	if _, err := e.svc.UpdateDiagnosis(t.Context(), doctor, b.ID, service.DiagnosisPatch{Note: &note}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("update removed: %v", err)
	}
	if err := e.svc.RemoveDiagnosis(t.Context(), doctor, b.ID, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("remove twice: %v", err)
	}
	// Filters.
	page, _ = e.svc.ListDiagnoses(t.Context(), doctor, patKen, service.DiagnosisQuery{Statuses: []string{"resolved", "workup"}})
	if !slices.Equal(ids(page), []string{c.ID}) {
		t.Errorf("status filter: %v", ids(page))
	}
	page, _ = e.svc.ListDiagnoses(t.Context(), doctor, patKen, service.DiagnosisQuery{VisitID: visKen})
	if !slices.Equal(ids(page), []string{a.ID}) {
		t.Errorf("visit filter: %v", ids(page))
	}
	// Paging.
	page, _ = e.svc.ListDiagnoses(t.Context(), doctor, patKen, service.DiagnosisQuery{Limit: 1})
	if len(page.Rows) != 1 || page.Next == nil || page.Rows[0].ID != c.ID {
		t.Fatalf("page 1: %+v", page)
	}
	page, _ = e.svc.ListDiagnoses(t.Context(), doctor, patKen, service.DiagnosisQuery{Limit: 1, Cursor: page.Next})
	if len(page.Rows) != 1 || page.Rows[0].ID != a.ID || page.Next != nil {
		t.Fatalf("page 2: %+v", page)
	}
	// Validation, roles, isolation.
	if _, err := e.svc.ListDiagnoses(t.Context(), doctor, patKen, service.DiagnosisQuery{Statuses: []string{"nope"}, VisitID: "x", Limit: 101}); !isValidation(err, "status") || !isValidation(err, "visit_id") || !isValidation(err, "limit") {
		t.Errorf("validation: %v", err)
	}
	if _, err := e.svc.ListDiagnoses(t.Context(), front, patKen, service.DiagnosisQuery{}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("front desk: %v", err)
	}
	if _, err := e.svc.ListDiagnoses(t.Context(), doctorB, patKen, service.DiagnosisQuery{}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other facility: %v", err)
	}
	if err := e.svc.RemoveDiagnosis(t.Context(), nurse, a.ID, ""); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("nurse remove: %v", err)
	}
	if err := e.svc.RemoveDiagnosis(t.Context(), doctorB, a.ID, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other facility remove: %v", err)
	}
	if err := e.svc.RemoveDiagnosis(t.Context(), doctor, a.ID, strings.Repeat("r", 201)); !isValidation(err, "reason") {
		t.Errorf("long reason: %v", err)
	}

	// Audit: create x3, remove, read x4 (the filtered/paged reads), remove-denied ones write nothing.
	for _, action := range []string{"diagnosis.create", "diagnosis.remove", "diagnosis.read"} {
		if !slices.Contains(e.au.Actions(), action) {
			t.Errorf("missing audit action %s in %v", action, e.au.Actions())
		}
	}
	for _, en := range e.au.Entries {
		if en.Resource != "diagnosis" || en.PatientID != patKen || en.FacilityID != facA {
			t.Errorf("audit entry: %+v", en)
		}
		for k, v := range en.Metadata {
			if s, ok := v.(string); ok && s != visKen {
				t.Errorf("audit metadata %s=%q must be an id", k, s)
			}
		}
	}
}

func TestIcd10(t *testing.T) {
	e := newEnv(t)
	for _, p := range []authctx.Principal{doctor, nurse, admin, front} {
		hits, err := e.svc.SearchIcd10(t.Context(), p, "hypertension", "", 0)
		if err != nil || len(hits) != 1 || hits[0].Code != "I10" {
			t.Errorf("%s search: %v %v", p.Role, hits, err)
		}
		if _, err := e.svc.GetIcd10(t.Context(), p, "j069"); err != nil {
			t.Errorf("%s get: %v", p.Role, err)
		}
	}
	if _, err := e.svc.SearchIcd10(t.Context(), authctx.Principal{UserID: "u"}, "fever", "", 0); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("no facility: %v", err)
	}
	for name, tc := range map[string]struct {
		q, lang string
		limit   int
		field   string
	}{
		"short query": {"j", "", 0, "q"},
		"long query":  {strings.Repeat("a", 101), "", 0, "q"},
		"bad lang":    {"fever", "fr", 0, "lang"},
		"big limit":   {"fever", "", 51, "limit"},
		"negative":    {"fever", "", -1, "limit"},
	} {
		if _, err := e.svc.SearchIcd10(t.Context(), doctor, tc.q, tc.lang, tc.limit); !isValidation(err, tc.field) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, code := range []string{"Z99.9", "banana", ""} {
		if _, err := e.svc.GetIcd10(t.Context(), doctor, code); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("get %q: %v", code, err)
		}
	}
	if len(e.au.Entries) != 0 {
		t.Errorf("the public catalog must not write audit rows: %v", e.au.Actions())
	}
}

func TestVitalsForVisits(t *testing.T) {
	e := newEnv(t)
	if _, _, err := e.svc.PutVitals(t.Context(), nurse, visKen, weight(11.8)); err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.VitalsForVisits(t.Context(), facA, []string{visKen, visKen2})
	if err != nil || len(got) != 1 || got[visKen].WeightKg != 11.8 {
		t.Fatalf("%v %v", got, err)
	}
	if got, _ := e.svc.VitalsForVisits(t.Context(), facB, []string{visKen}); len(got) != 0 {
		t.Fatalf("facility B sees facility A vitals: %v", got)
	}
	if got, err := e.svc.VitalsForVisits(t.Context(), facA, nil); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v %v", got, err)
	}
}
