package service_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
	"github.com/sangmul/medikmu-backend/internal/records/recordstest"
	"github.com/sangmul/medikmu-backend/internal/records/service"
)

var (
	pharmacist = who("10000000-0000-4000-8000-000000000008", facA, "pharmacist")
	finance    = who("10000000-0000-4000-8000-000000000009", facA, "finance")
)

type notesEnv struct {
	svc     *service.Service
	store   *recordstest.Store
	au      *audit.Memory
	visits  *recordstest.Visits
	doctors *recordstest.Doctors
	patient *recordstest.Patients
	clock   *time.Time
}

func newNotesEnv(t *testing.T) *notesEnv {
	t.Helper()
	st := recordstest.NewStore()
	for _, p := range []authctx.Principal{doctor, doctor2, doctorB, nurse} {
		st.AddUser(p.UserID, "dr. "+p.UserID[len(p.UserID)-1:])
	}
	e := &notesEnv{store: st, au: &audit.Memory{}, visits: recordstest.NewVisits(), doctors: recordstest.NewDoctors(), patient: recordstest.NewPatients()}
	clock := now
	e.clock = &clock
	e.patient.Add(facA, patKen)
	e.patient.Add(facB, patBob)
	e.visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, Status: "in_room", Date: "2026-12-01"})
	e.visits.Add(facA, domain.VisitRef{ID: visKen2, PatientID: patKen, Status: "waiting", Date: "2026-12-01"})
	e.visits.Add(facB, domain.VisitRef{ID: visBob, PatientID: patBob, Status: "in_room", Date: "2026-12-01"})
	e.svc = service.New(st, e.au, e.visits, e.patient, service.WithDoctors(e.doctors), service.WithClock(func() time.Time { return *e.clock }))
	return e
}

func str(s string) *string { return &s }

func (e *notesEnv) create(t *testing.T, who authctx.Principal, visit string, sections map[string]string) domain.Record {
	t.Helper()
	r, err := e.svc.CreateRecord(t.Context(), who, patKen, service.RecordInput{VisitID: visit, Sections: sections})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return r
}

func TestCreateRecord(t *testing.T) {
	e := newNotesEnv(t)
	e.doctors.Set(doctor.UserID, "pediatrics")
	r := e.create(t, doctor, visKen, map[string]string{"s": "no fever", "o": "", "p": "observe"})
	if r.Specialty != "pediatrics" || r.Status != "draft" || r.Version != 1 || r.Doctor.ID != doctor.UserID || r.PatientID != patKen || r.VisitID != visKen {
		t.Fatalf("record: %+v", r)
	}
	if len(r.Sections) != 2 {
		t.Errorf("blank section stored: %v", r.Sections)
	}
	if got := e.au.Actions(); len(got) != 1 || got[0] != "record.create" {
		t.Fatalf("audit: %v", got)
	}
	entry := e.au.Entries[0]
	if entry.PatientID != patKen || entry.ResourceID != r.ID || entry.FacilityID != facA {
		t.Errorf("audit entry: %+v", entry)
	}
	for k, v := range entry.Metadata {
		if s, _ := v.(string); strings.Contains(s, "no fever") || strings.Contains(k, "section") {
			t.Errorf("audit leaks note text: %s=%v", k, v)
		}
	}

	t.Run("one record per visit", func(t *testing.T) {
		_, err := e.svc.CreateRecord(t.Context(), doctor2, patKen, service.RecordInput{VisitID: visKen, Specialty: "pediatrics"})
		var ex *domain.RecordExistsError
		if !errors.As(err, &ex) || ex.RecordID != r.ID {
			t.Fatalf("want record_exists with the id, got %v", err)
		}
	})
	t.Run("without a visit", func(t *testing.T) {
		r2, err := e.svc.CreateRecord(t.Context(), doctor, patKen, service.RecordInput{Sections: map[string]string{"s": "phone call"}})
		if err != nil || r2.VisitID != "" {
			t.Fatalf("%+v %v", r2, err)
		}
		if _, err := e.svc.CreateRecord(t.Context(), doctor, patKen, service.RecordInput{}); err != nil {
			t.Fatalf("a second visit-less record is allowed: %v", err)
		}
	})
	t.Run("validation", func(t *testing.T) {
		tests := []struct {
			name  string
			in    service.RecordInput
			field string
		}{
			{"unknown section", service.RecordInput{VisitID: visKen2, Sections: map[string]string{"xx": "a"}}, "sections.xx"},
			{"section of another specialty", service.RecordInput{VisitID: visKen2, Sections: map[string]string{"cc": "a"}}, "sections.cc"},
			{"too long", service.RecordInput{VisitID: visKen2, Sections: map[string]string{"s": strings.Repeat("a", 4001)}}, "sections.s"},
			{"unknown specialty", service.RecordInput{VisitID: visKen2, Specialty: "astrology"}, "specialty"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := e.svc.CreateRecord(t.Context(), doctor, patKen, tt.in)
				if !isValidation(err, tt.field) {
					t.Fatalf("want validation error on %s, got %v", tt.field, err)
				}
			})
		}
		// 4000 characters (runes) is allowed.
		if _, err := e.svc.CreateRecord(t.Context(), doctor, patKen, service.RecordInput{VisitID: visKen2, Sections: map[string]string{"s": strings.Repeat("é", 4000)}}); err != nil {
			t.Fatalf("4000 runes: %v", err)
		}
	})
	t.Run("not found", func(t *testing.T) {
		for name, tt := range map[string]struct {
			who     authctx.Principal
			patient string
			visit   string
		}{
			"patient of another facility": {doctor, patBob, ""},
			"visit of another facility":   {doctor, patKen, visBob},
			"visit of another patient":    {doctorB, patBob, visKen},
			"bad id":                      {doctor, "nope", ""},
			"visit not a uuid":            {doctor, patKen, "nope"},
		} {
			_, err := e.svc.CreateRecord(t.Context(), tt.who, tt.patient, service.RecordInput{VisitID: tt.visit, Specialty: "pediatrics"})
			if !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
}

func TestNotesRoles(t *testing.T) {
	e := newNotesEnv(t)
	rec := e.create(t, doctor, visKen, map[string]string{"cc": "cough"})
	signed := e.create(t, doctor, visKen2, map[string]string{"cc": "fever"})
	if _, err := e.svc.SignRecord(t.Context(), doctor, signed.ID, 1, false); err != nil {
		t.Fatal(err)
	}
	e.au.Entries = nil
	calls := map[string]func(p authctx.Principal) error{
		"create": func(p authctx.Principal) error {
			_, err := e.svc.CreateRecord(t.Context(), p, patKen, service.RecordInput{Specialty: "pediatrics"})
			return err
		},
		"get": func(p authctx.Principal) error { _, err := e.svc.GetRecord(t.Context(), p, rec.ID); return err },
		"patch": func(p authctx.Principal) error {
			_, err := e.svc.PatchRecord(t.Context(), p, rec.ID, 1, map[string]*string{"cc": str("x")})
			return err
		},
		"sign": func(p authctx.Principal) error {
			_, err := e.svc.SignRecord(t.Context(), p, rec.ID, 1, true)
			return err
		},
		"addendum": func(p authctx.Principal) error {
			_, err := e.svc.AddAddendum(t.Context(), p, signed.ID, "later")
			return err
		},
		"list": func(p authctx.Principal) error {
			_, err := e.svc.PatientRecords(t.Context(), p, patKen, service.RecordQuery{})
			return err
		},
		"drafts": func(p authctx.Principal) error { _, err := e.svc.DraftCount(t.Context(), p); return err },
		"chart":  func(p authctx.Principal) error { _, err := e.svc.ChartSummary(t.Context(), p, patKen); return err },
	}
	for _, p := range []authctx.Principal{nurse, front, admin, pharmacist, finance, {UserID: doctor.UserID}} {
		for name, call := range calls {
			if err := call(p); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("%s as %q: want forbidden, got %v", name, p.Role, err)
			}
		}
	}
	if len(e.au.Entries) != 0 {
		t.Errorf("forbidden calls were audited: %v", e.au.Actions())
	}
	// And the record is untouched.
	got, _ := e.store.GetRecord(t.Context(), facA, rec.ID)
	if got.Version != 1 || got.Status != "draft" {
		t.Errorf("record changed: %+v", got)
	}
}

func TestNotesFacilityIsolation(t *testing.T) {
	e := newNotesEnv(t)
	rec := e.create(t, doctor, visKen, map[string]string{"cc": "cough"})
	signed := e.create(t, doctor, visKen2, map[string]string{"cc": "fever"})
	if _, err := e.svc.SignRecord(t.Context(), doctor, signed.ID, 1, false); err != nil {
		t.Fatal(err)
	}
	other := doctorB // a doctor of facility B
	calls := map[string]func() error{
		"get": func() error { _, err := e.svc.GetRecord(t.Context(), other, rec.ID); return err },
		"patch": func() error {
			_, err := e.svc.PatchRecord(t.Context(), other, rec.ID, 1, map[string]*string{"cc": str("x")})
			return err
		},
		"sign": func() error { _, err := e.svc.SignRecord(t.Context(), other, rec.ID, 1, false); return err },
		"addendum": func() error {
			_, err := e.svc.AddAddendum(t.Context(), other, signed.ID, "x")
			return err
		},
		"list": func() error {
			_, err := e.svc.PatientRecords(t.Context(), other, patKen, service.RecordQuery{})
			return err
		},
		"chart": func() error { _, err := e.svc.ChartSummary(t.Context(), other, patKen); return err },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s across facilities: want not found, got %v", name, err)
		}
	}
	if c, _ := e.svc.DraftCount(t.Context(), other); c.Drafts != 0 {
		t.Errorf("draft count leaks across facilities: %+v", c)
	}
}

func TestGetRecordContext(t *testing.T) {
	e := newNotesEnv(t)
	rec := e.create(t, doctor, visKen, map[string]string{"cc": "cough"})
	// A doctor of the facility other than the author may read it (second opinion), audited as record.read.
	view, err := e.svc.GetRecord(t.Context(), doctor2, rec.ID)
	if err != nil || view.Vitals != nil || len(view.Diagnoses) != 0 || view.Diagnoses == nil {
		t.Fatalf("%+v %v", view, err)
	}
	if _, _, err := e.svc.PutVitals(t.Context(), nurse, visKen, weight(11.8)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, service.DiagnosisInput{VisitID: visKen, Code: "J06.9", Title: "Acute URI", Kind: "primary", Status: "active", Since: "2026-12-01"}); err != nil {
		// the catalog of this env is empty: use a working diagnosis without a code
		if _, err := e.svc.CreateDiagnosis(t.Context(), doctor, patKen, service.DiagnosisInput{VisitID: visKen, Title: "Acute URI", Kind: "primary", Status: "active", Since: "2026-12-01"}); err != nil {
			t.Fatal(err)
		}
	}
	view, err = e.svc.GetRecord(t.Context(), doctor, rec.ID)
	if err != nil || view.Vitals == nil || view.Vitals.WeightKg != 11.8 || len(view.Diagnoses) != 1 {
		t.Fatalf("%+v %v", view, err)
	}
	if got := e.au.Actions(); got[len(got)-1] != "record.read" {
		t.Errorf("audit: %v", got)
	}
	e.au.Err = errors.New("audit down")
	if _, err := e.svc.GetRecord(t.Context(), doctor, rec.ID); err == nil {
		t.Error("read succeeded although the audit failed")
	}
	if _, err := e.svc.GetRecord(t.Context(), doctor, "nope"); !errors.Is(err, domain.ErrForbidden) && !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("bad id: %v", err)
	}
}

func TestPatchRecord(t *testing.T) {
	e := newNotesEnv(t)
	e.doctors.Set(doctor.UserID, "pediatrics")
	rec := e.create(t, doctor, visKen, map[string]string{"s": "a", "o": "b"})
	ctx := t.Context()

	t.Run("partial update, null clears, version increments", func(t *testing.T) {
		got, err := e.svc.PatchRecord(ctx, doctor, rec.ID, 1, map[string]*string{"p": str("plan"), "o": nil})
		if err != nil {
			t.Fatal(err)
		}
		if got.Version != 2 || got.Sections["p"] != "plan" || got.Sections["s"] != "a" {
			t.Fatalf("%+v", got)
		}
		if _, ok := got.Sections["o"]; ok {
			t.Errorf("null did not clear: %v", got.Sections)
		}
	})
	t.Run("stale version", func(t *testing.T) {
		_, err := e.svc.PatchRecord(ctx, doctor, rec.ID, 1, map[string]*string{"p": str("x")})
		var vc *domain.VersionConflictError
		if !errors.As(err, &vc) || vc.Current != 2 {
			t.Fatalf("want version conflict at 2, got %v", err)
		}
	})
	t.Run("only the author", func(t *testing.T) {
		if _, err := e.svc.PatchRecord(ctx, doctor2, rec.ID, 2, map[string]*string{"p": str("x")}); !errors.Is(err, domain.ErrNotAuthor) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("validation", func(t *testing.T) {
		for name, tt := range map[string]struct {
			version  int
			sections map[string]*string
			field    string
		}{
			"unknown key":      {2, map[string]*string{"zz": str("x")}, "sections.zz"},
			"unknown null key": {2, map[string]*string{"zz": nil}, "sections.zz"},
			"too long":         {2, map[string]*string{"s": str(strings.Repeat("x", 4001))}, "sections.s"},
			"no sections":      {2, nil, "sections"},
			"no version":       {0, map[string]*string{"s": str("x")}, "version"},
		} {
			if _, err := e.svc.PatchRecord(ctx, doctor, rec.ID, tt.version, tt.sections); !isValidation(err, tt.field) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
	t.Run("signed is immutable", func(t *testing.T) {
		if _, err := e.svc.SignRecord(ctx, doctor, rec.ID, 2, false); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.PatchRecord(ctx, doctor, rec.ID, 3, map[string]*string{"s": str("changed")}); !errors.Is(err, domain.ErrRecordSigned) {
			t.Fatalf("got %v", err)
		}
		got, _ := e.store.GetRecord(ctx, facA, rec.ID)
		if got.Sections["s"] != "a" {
			t.Errorf("signed text changed: %v", got.Sections)
		}
	})
}

func TestAutosaveAuditThrottle(t *testing.T) {
	e := newNotesEnv(t)
	rec := e.create(t, doctor, visKen, map[string]string{"cc": "a"})
	count := func() int {
		n := 0
		for _, a := range e.au.Actions() {
			if a == "record.update" {
				n++
			}
		}
		return n
	}
	save := func(version int) {
		t.Helper()
		if _, err := e.svc.PatchRecord(t.Context(), doctor, rec.ID, version, map[string]*string{"cc": str(fmt.Sprint(version))}); err != nil {
			t.Fatal(err)
		}
	}
	save(1)
	*e.clock = e.clock.Add(20 * time.Second)
	save(2)
	save(3)
	if count() != 1 {
		t.Fatalf("three autosaves within a minute: %d audit rows, want 1", count())
	}
	*e.clock = e.clock.Add(61 * time.Second)
	save(4)
	if count() != 2 {
		t.Fatalf("autosave a minute later: %d audit rows, want 2", count())
	}
	// Signing is always audited, even right after an autosave.
	if _, err := e.svc.SignRecord(t.Context(), doctor, rec.ID, 5, false); err != nil {
		t.Fatal(err)
	}
	if got := e.au.Actions(); got[len(got)-1] != "record.sign" {
		t.Errorf("sign not audited: %v", got)
	}
}

func TestRevisionsEveryNthAutosaveAndOnSign(t *testing.T) {
	e := newNotesEnv(t)
	rec := e.create(t, doctor, visKen, map[string]string{"cc": "a"})
	v := 1
	for ; v < 12; v++ {
		if _, err := e.svc.PatchRecord(t.Context(), doctor, rec.ID, v, map[string]*string{"cc": str(fmt.Sprint(v))}); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.store.Revisions(facA, rec.ID); len(got) != 1 || got[0] != 10 {
		t.Fatalf("revisions after autosaves: %v", got)
	}
	if _, err := e.svc.SignRecord(t.Context(), doctor, rec.ID, v, false); err != nil {
		t.Fatal(err)
	}
	if got := e.store.Revisions(facA, rec.ID); len(got) != 2 || got[1] != v+1 {
		t.Fatalf("revisions after sign: %v", got)
	}
}

func TestSignRecord(t *testing.T) {
	ctx := t.Context()
	t.Run("signs and completes the visit", func(t *testing.T) {
		e := newNotesEnv(t)
		rec := e.create(t, doctor, visKen, map[string]string{"cc": "a"})
		got, err := e.svc.SignRecord(ctx, doctor, rec.ID, 1, true)
		if err != nil || got.Status != "signed" || got.SignedAt == nil || got.SignedBy == nil || got.SignedBy.ID != doctor.UserID || got.Version != 2 {
			t.Fatalf("%+v %v", got, err)
		}
		if len(e.visits.Completed) != 1 || e.visits.Completed[0] != visKen {
			t.Errorf("visit not completed: %v", e.visits.Completed)
		}
	})
	t.Run("complete_visit false leaves the visit", func(t *testing.T) {
		e := newNotesEnv(t)
		rec := e.create(t, doctor, visKen, map[string]string{"cc": "a"})
		if _, err := e.svc.SignRecord(ctx, doctor, rec.ID, 1, false); err != nil || len(e.visits.Completed) != 0 {
			t.Fatalf("%v %v", err, e.visits.Completed)
		}
	})
	t.Run("a note without a visit signs without touching visits", func(t *testing.T) {
		e := newNotesEnv(t)
		rec := e.create(t, doctor, "", map[string]string{"cc": "phone"})
		if _, err := e.svc.SignRecord(ctx, doctor, rec.ID, 1, true); err != nil || len(e.visits.Completed) != 0 {
			t.Fatalf("%v %v", err, e.visits.Completed)
		}
	})
	t.Run("empty record", func(t *testing.T) {
		e := newNotesEnv(t)
		rec := e.create(t, doctor, visKen, map[string]string{"cc": "   "})
		if _, err := e.svc.SignRecord(ctx, doctor, rec.ID, 1, true); !errors.Is(err, domain.ErrRecordEmpty) {
			t.Fatalf("got %v", err)
		}
		if len(e.visits.Completed) != 0 {
			t.Error("visit completed for an unsigned record")
		}
	})
	t.Run("stale version and other author", func(t *testing.T) {
		e := newNotesEnv(t)
		rec := e.create(t, doctor, visKen, map[string]string{"cc": "a"})
		var vc *domain.VersionConflictError
		if _, err := e.svc.SignRecord(ctx, doctor, rec.ID, 7, true); !errors.As(err, &vc) || vc.Current != 1 {
			t.Errorf("got %v", err)
		}
		if _, err := e.svc.SignRecord(ctx, doctor2, rec.ID, 1, true); !errors.Is(err, domain.ErrNotAuthor) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("repeat of the same request is idempotent", func(t *testing.T) {
		e := newNotesEnv(t)
		rec := e.create(t, doctor, visKen, map[string]string{"cc": "a"})
		first, err := e.svc.SignRecord(ctx, doctor, rec.ID, 1, true)
		if err != nil {
			t.Fatal(err)
		}
		again, err := e.svc.SignRecord(ctx, doctor, rec.ID, 1, true)
		if err != nil || again.Version != first.Version || !again.SignedAt.Equal(*first.SignedAt) {
			t.Fatalf("%+v %v", again, err)
		}
		signs := 0
		for _, a := range e.au.Actions() {
			if a == "record.sign" {
				signs++
			}
		}
		if signs != 1 {
			t.Errorf("sign audited %d times", signs)
		}
		// A different version after signing is record_signed.
		if _, err := e.svc.SignRecord(ctx, doctor, rec.ID, 2, true); !errors.Is(err, domain.ErrRecordSigned) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("visit that cannot be completed: signed anyway, retry finishes it", func(t *testing.T) {
		e := newNotesEnv(t)
		rec := e.create(t, doctor, visKen, map[string]string{"cc": "a"})
		e.visits.CompleteErr = errors.New("appointments down")
		got, err := e.svc.SignRecord(ctx, doctor, rec.ID, 1, true)
		if !errors.Is(err, domain.ErrVisitNotCompleted) || got.Status != "signed" {
			t.Fatalf("%+v %v", got, err)
		}
		stored, _ := e.store.GetRecord(ctx, facA, rec.ID)
		if stored.Status != "signed" {
			t.Fatal("the signature was rolled back")
		}
		e.visits.CompleteErr = nil
		if _, err := e.svc.SignRecord(ctx, doctor, rec.ID, 1, true); err != nil {
			t.Fatalf("retry: %v", err)
		}
		if len(e.visits.Completed) != 1 {
			t.Errorf("retry did not complete the visit: %v", e.visits.Completed)
		}
	})
	t.Run("audit failure", func(t *testing.T) {
		e := newNotesEnv(t)
		rec := e.create(t, doctor, visKen, map[string]string{"cc": "a"})
		e.au.Err = errors.New("audit down")
		if _, err := e.svc.SignRecord(ctx, doctor, rec.ID, 1, true); err == nil {
			t.Fatal("sign succeeded without an audit row")
		}
		if len(e.visits.Completed) != 0 {
			t.Error("visit completed although the sign was not audited")
		}
	})
}

func TestAddendum(t *testing.T) {
	e := newNotesEnv(t)
	ctx := t.Context()
	rec := e.create(t, doctor, visKen, map[string]string{"cc": "a"})
	if _, err := e.svc.AddAddendum(ctx, doctor, rec.ID, "too early"); !errors.Is(err, domain.ErrRecordNotSigned) {
		t.Fatalf("draft: %v", err)
	}
	if _, err := e.svc.SignRecord(ctx, doctor, rec.ID, 1, false); err != nil {
		t.Fatal(err)
	}
	// any doctor of the facility, not only the author
	a, err := e.svc.AddAddendum(ctx, doctor2, rec.ID, "Parent called: no reaction.")
	if err != nil || a.AddedBy.ID != doctor2.UserID || a.Text == "" {
		t.Fatalf("%+v %v", a, err)
	}
	for _, text := range []string{"", "   ", strings.Repeat("x", 4001)} {
		if _, err := e.svc.AddAddendum(ctx, doctor, rec.ID, text); !isValidation(err, "text") {
			t.Errorf("text %.10q: %v", text, err)
		}
	}
	got, _ := e.store.GetRecord(ctx, facA, rec.ID)
	if len(got.Addenda) != 1 || got.Version != 2 || got.Sections["cc"] != "a" {
		t.Errorf("record after addendum: %+v", got)
	}
	if acts := e.au.Actions(); acts[len(acts)-1] != "record.addendum" {
		t.Errorf("audit: %v", acts)
	}
	for k, v := range e.au.Entries[len(e.au.Entries)-1].Metadata {
		if s, _ := v.(string); strings.Contains(s, "no reaction") {
			t.Errorf("audit leaks addendum text in %s", k)
		}
	}
}

func TestPatientRecordsList(t *testing.T) {
	e := newNotesEnv(t)
	ctx := t.Context()
	e.doctors.Set(doctor.UserID, "pediatrics")
	e.store.VisitDates[visKen] = "2026-11-01"
	e.store.VisitDates[visKen2] = "2026-12-01"
	long := strings.Repeat("a", 100)
	r1 := e.create(t, doctor, visKen, map[string]string{"s": "Cough for two days\nsecond line"})
	*e.clock = e.clock.Add(time.Hour)
	r2 := e.create(t, doctor, visKen2, map[string]string{"s": long})
	if _, err := e.svc.SignRecord(ctx, doctor, r2.ID, 1, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.CreateDiagnosis(ctx, doctor, patKen, service.DiagnosisInput{VisitID: visKen, Title: "Common cold", Kind: "primary", Status: "active", Since: "2026-11-01"}); err != nil {
		t.Fatal(err)
	}

	page, err := e.svc.PatientRecords(ctx, doctor2, patKen, service.RecordQuery{})
	if err != nil || len(page.Rows) != 2 || page.Next != nil {
		t.Fatalf("%+v %v", page, err)
	}
	newest, oldest := page.Rows[0], page.Rows[1]
	if newest.ID != r2.ID || oldest.ID != r1.ID {
		t.Fatalf("order: %v %v", newest.ID, oldest.ID)
	}
	if oldest.Title != "Common cold" || oldest.PrimaryDiagnosis == nil || oldest.PrimaryDiagnosis.Title != "Common cold" {
		t.Errorf("title from the primary diagnosis: %+v", oldest)
	}
	if len([]rune(newest.Title)) != 80 || newest.PrimaryDiagnosis != nil {
		t.Errorf("title from the chief complaint cut to 80: %q", newest.Title)
	}
	if got := domain.TitleOf("", "First line\nSecond"); got != "First line" {
		t.Errorf("first line: %q", got)
	}

	// paging, filters
	p1, _ := e.svc.PatientRecords(ctx, doctor, patKen, service.RecordQuery{Limit: 1})
	if len(p1.Rows) != 1 || p1.Next == nil || p1.Rows[0].ID != r2.ID {
		t.Fatalf("page 1: %+v", p1)
	}
	p2, _ := e.svc.PatientRecords(ctx, doctor, patKen, service.RecordQuery{Limit: 1, Cursor: p1.Next})
	if len(p2.Rows) != 1 || p2.Next != nil || p2.Rows[0].ID != r1.ID {
		t.Fatalf("page 2: %+v", p2)
	}
	for name, tt := range map[string]struct {
		q    service.RecordQuery
		want []string
	}{
		"signed":   {service.RecordQuery{Status: "signed"}, []string{r2.ID}},
		"draft":    {service.RecordQuery{Status: "draft"}, []string{r1.ID}},
		"to":       {service.RecordQuery{To: "2026-11-30"}, []string{r1.ID}},
		"from":     {service.RecordQuery{From: "2026-12-01"}, []string{r2.ID}},
		"no match": {service.RecordQuery{From: "2027-01-01"}, nil},
	} {
		got, err := e.svc.PatientRecords(ctx, doctor, patKen, tt.q)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, r := range got.Rows {
			ids = append(ids, r.ID)
		}
		if fmt.Sprint(ids) != fmt.Sprint(tt.want) {
			t.Errorf("%s: %v, want %v", name, ids, tt.want)
		}
	}
	for name, q := range map[string]service.RecordQuery{
		"bad from": {From: "yesterday"}, "bad status": {Status: "open"}, "limit": {Limit: 101},
	} {
		if _, err := e.svc.PatientRecords(ctx, doctor, patKen, q); !isValidation(err, strings.Fields(strings.Replace(name, "bad ", "", 1))[0]) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if acts := e.au.Actions(); !contains(acts, "record.list") {
		t.Errorf("audit: %v", acts)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestDraftCount(t *testing.T) {
	e := newNotesEnv(t)
	ctx := t.Context()
	e.create(t, doctor, visKen, map[string]string{"cc": "a"})
	*e.clock = e.clock.Add(48 * time.Hour)
	r2 := e.create(t, doctor, visKen2, map[string]string{"cc": "b"})
	e.create(t, doctor2, "", map[string]string{"cc": "other doctor"})
	c, err := e.svc.DraftCount(ctx, doctor)
	if err != nil || c.Drafts != 2 || c.OlderThanToday != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := e.svc.SignRecord(ctx, doctor, r2.ID, 1, false); err != nil {
		t.Fatal(err)
	}
	if c, _ = e.svc.DraftCount(ctx, doctor); c.Drafts != 1 || c.OlderThanToday != 1 {
		t.Fatalf("after signing: %+v", c)
	}
}

func TestChartSummary(t *testing.T) {
	e := newNotesEnv(t)
	ctx := t.Context()
	e.patient.SetProfile(facA, domain.PatientProfile{ID: patKen, MRN: "RM-000009", FullName: "Salsabila Nur", Sex: "F", BirthDate: "2024-07-14",
		PaymentType: "bpjs", Allergies: []string{"Penicillin"}})
	e.visits.Open[patKen] = domain.OpenVisit{VisitID: visKen, Status: "in_room"}
	e.create(t, doctor, visKen, map[string]string{"cc": "cough"})
	if _, _, err := e.svc.PutVitals(ctx, nurse, visKen, weight(11.8)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.CreateDiagnosis(ctx, doctor, patKen, service.DiagnosisInput{VisitID: visKen, Title: "Otitis media", Kind: "primary", Status: "resolved", Since: "2026-08-12"}); err != nil {
		t.Fatal(err)
	}
	e.au.Entries = nil
	c, err := e.svc.ChartSummary(ctx, doctor, patKen)
	if err != nil {
		t.Fatal(err)
	}
	if c.Patient.MRN != "RM-000009" || len(c.Alerts) != 1 || c.Alerts[0].Kind != "allergy" || c.Alerts[0].Text != "Penicillin" {
		t.Errorf("patient/alerts: %+v %+v", c.Patient, c.Alerts)
	}
	if c.OpenVisit == nil || c.OpenVisit.VisitID != visKen || c.LatestVitals == nil || c.LatestVitals.WeightKg != 11.8 {
		t.Errorf("open visit/vitals: %+v %+v", c.OpenVisit, c.LatestVitals)
	}
	if len(c.Diagnoses) != 1 || c.Diagnoses[0].Status != "resolved" || len(c.RecentVisits) != 1 || c.RecentVisits[0].Title != "Otitis media" {
		t.Errorf("diagnoses/visits: %+v %+v", c.Diagnoses, c.RecentVisits)
	}
	if got := e.au.Actions(); len(got) != 1 || got[0] != "record.chart_read" {
		t.Fatalf("one audit row per call, got %v", got)
	}
	if en := e.au.Entries[0]; en.PatientID != patKen || len(en.Metadata) != 0 {
		t.Errorf("audit entry: %+v", en)
	}
	// only the last four visits
	for i := 0; i < 6; i++ {
		e.create(t, doctor, "", map[string]string{"cc": fmt.Sprint(i)})
		*e.clock = e.clock.Add(time.Minute)
	}
	if c, _ = e.svc.ChartSummary(ctx, doctor, patKen); len(c.RecentVisits) != domain.RecentVisits {
		t.Errorf("recent visits: %d", len(c.RecentVisits))
	}
	if _, err := e.svc.ChartSummary(ctx, doctor, patBob); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other facility's patient: %v", err)
	}
	e.au.Err = errors.New("audit down")
	if _, err := e.svc.ChartSummary(ctx, doctor, patKen); err == nil {
		t.Error("chart returned although the audit failed")
	}
}

// Two tabs saving the same version at once: exactly one wins, the other gets a version conflict.
func TestConcurrentPatchesOneWins(t *testing.T) {
	e := newNotesEnv(t)
	rec := e.create(t, doctor, visKen, map[string]string{"cc": "a"})
	const n = 16
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.svc.PatchRecord(t.Context(), doctor, rec.ID, 1, map[string]*string{"cc": str(fmt.Sprint(i))})
		}()
	}
	wg.Wait()
	wins := 0
	for _, err := range errs {
		var vc *domain.VersionConflictError
		switch {
		case err == nil:
			wins++
		case !errors.As(err, &vc):
			t.Errorf("unexpected error: %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d concurrent patches succeeded, want 1", wins)
	}
}
