package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/reporting/domain"
	"github.com/sangmul/medikmu-backend/internal/reporting/service"
)

const fac = "11111111-1111-4111-8111-111111111111"

type fakeStore struct {
	tz        string
	data      domain.FHIRData
	err       error
	gotFrom   time.Time
	gotTo     time.Time
	readiness domain.Readiness
	today     time.Time
	rows      []domain.VisitRow
	imm       domain.FHIRImmunizationData
	gotDates  [2]string
}

func (f *fakeStore) Timezone(context.Context, string) (string, error) { return f.tz, nil }
func (f *fakeStore) Readiness(_ context.Context, _ string, today time.Time, _ int, _ string) (domain.Readiness, error) {
	f.today = today
	return f.readiness, f.err
}
func (f *fakeStore) FHIR(_ context.Context, _ string, from, to time.Time) (domain.FHIRData, error) {
	f.gotFrom, f.gotTo = from, to
	return f.data, f.err
}
func (f *fakeStore) FHIRImmunizations(_ context.Context, _, from, to string) (domain.FHIRImmunizationData, error) {
	f.gotDates = [2]string{from, to}
	return f.imm, f.err
}
func (f *fakeStore) Visits(_ context.Context, _ string, from, to time.Time) ([]domain.VisitRow, error) {
	f.gotFrom, f.gotTo = from, to
	return f.rows, nil
}
func (f *fakeStore) Evidence(context.Context, string) (domain.Evidence, error) {
	return domain.Evidence{Patients: 412, PatientsWithNIK: 367}, nil
}

type rec struct {
	actions []string
	meta    []map[string]any
}

func (r *rec) Record(_ context.Context, e audit.Entry) error {
	r.actions = append(r.actions, e.Action)
	r.meta = append(r.meta, e.Metadata)
	return nil
}

func who(role string) authctx.Principal {
	return authctx.Principal{UserID: "u-" + role, FacilityID: fac, Role: role}
}

func newSvc(st *fakeStore) (*service.Service, *rec) {
	r := &rec{}
	return service.New(st, r, service.WithClock(func() time.Time { return time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC) })), r // 03:00 WIB on the 30th
}

func TestRolesAndAudit(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	svc, r := newSvc(st)
	for _, role := range []string{"nurse", "staff", "finance", "pharmacist"} {
		if _, err := svc.Readiness(ctx, who(role), 0, ""); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s readiness: %v", role, err)
		}
		if _, err := svc.Visits(ctx, who(role), "2026-11"); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s visits: %v", role, err)
		}
	}
	for _, role := range []string{"doctor", "nurse"} {
		if _, _, err := svc.FHIR(ctx, who(role), "2026-11-01", "2026-11-30"); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s fhir: %v", role, err)
		}
		if _, err := svc.Evidence(ctx, who(role)); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s evidence: %v", role, err)
		}
	}
	if _, err := svc.Readiness(ctx, authctx.Principal{UserID: "p"}, 0, ""); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("patient token: %v", err)
	}
	if len(r.actions) != 0 {
		t.Fatalf("a refused call must not audit: %v", r.actions)
	}
	if _, err := svc.Readiness(ctx, who("doctor"), 10, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Visits(ctx, who("admin"), "2026-11"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.FHIR(ctx, who("admin"), "2026-11-01", "2026-11-30"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Evidence(ctx, who("admin")); err != nil {
		t.Fatal(err)
	}
	want := []string{"satusehat.readiness.read", "report.visits.read", "satusehat.export", "report.evidence.read"}
	if strings.Join(r.actions, ",") != strings.Join(want, ",") {
		t.Fatalf("audit: %v", r.actions)
	}
	for _, m := range r.meta {
		for k, v := range m {
			if s, ok := v.(string); ok && (strings.Contains(s, "Siti") || len(s) > 20) {
				t.Errorf("audit metadata %s carries text %q", k, s)
			}
		}
	}
}

func TestFHIRRange(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		from, to string
		field    string
	}{
		{"missing from", "", "2026-11-30", "from"},
		{"missing to", "2026-11-01", "", "to"},
		{"unreal date", "2026-02-30", "2026-03-01", "from"},
		{"reversed", "2026-11-30", "2026-11-01", "to"},
		{"94 days", "2026-01-01", "2026-04-04", "to"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc, r := newSvc(&fakeStore{})
			_, _, err := svc.FHIR(ctx, who("admin"), c.from, c.to)
			var ve *domain.ValidationError
			if !errors.As(err, &ve) || ve.Fields[c.field] == "" {
				t.Fatalf("want validation error on %s, got %v", c.field, err)
			}
			if len(r.actions) != 0 {
				t.Fatal("a rejected export must not audit as an export")
			}
		})
	}
	st := &fakeStore{}
	svc, _ := newSvc(st)
	if _, _, err := svc.FHIR(ctx, who("admin"), "2026-01-01", "2026-04-03"); err != nil { // 93 days inclusive
		t.Fatalf("93 days: %v", err)
	}
	// The range is the facility's days: 2026-04-03 ends at midnight of the 4th, WIB.
	if st.gotFrom.UTC().Format(time.RFC3339) != "2025-12-31T17:00:00Z" || st.gotTo.UTC().Format(time.RFC3339) != "2026-04-03T17:00:00Z" {
		t.Fatalf("range in UTC: %s to %s", st.gotFrom.UTC(), st.gotTo.UTC())
	}
	st.err = domain.ErrTooMany
	if _, _, err := svc.FHIR(ctx, who("admin"), "2026-11-01", "2026-11-02"); err == nil {
		t.Fatal("too many visits must be a validation error")
	}
}

func TestBundleShape(t *testing.T) {
	ctx := context.Background()
	end := time.Date(2026, 11, 29, 2, 30, 0, 0, time.UTC)
	st := &fakeStore{data: domain.FHIRData{
		Patients: []domain.FHIRPatient{{ID: "p1", NIK: "3174010101200001", Name: "Rendra Wijaya", Sex: "M", BirthDate: "2020-09-14"}},
		Visits: []domain.FHIRVisit{
			{ID: "v1", PatientID: "p1", Start: time.Date(2026, 11, 29, 2, 0, 0, 0, time.UTC), End: &end, Diagnoses: []domain.FHIRDiagnosis{{ID: "d1", Code: "J06.9"}}},
			{ID: "v2", PatientID: "p1", Start: time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC)}, // no coded diagnosis: Encounter only
		},
		SkippedPatients: 3,
	}}
	svc, _ := newSvc(st)
	bundle, skipped, err := svc.FHIR(ctx, who("admin"), "2026-11-01", "2026-11-30")
	if err != nil || skipped != 3 {
		t.Fatalf("%v %d", err, skipped)
	}
	raw, _ := json.Marshal(bundle)
	var got struct {
		ResourceType string `json:"resourceType"`
		Type         string `json:"type"`
		Entry        []struct {
			Resource map[string]any `json:"resource"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.ResourceType != "Bundle" || got.Type != "collection" || len(got.Entry) != 4 {
		t.Fatalf("bundle: %s", raw)
	}
	kinds := []string{}
	for _, e := range got.Entry {
		kinds = append(kinds, e.Resource["resourceType"].(string))
	}
	if strings.Join(kinds, ",") != "Patient,Encounter,Condition,Encounter" {
		t.Fatalf("resources: %v", kinds)
	}
	enc := got.Entry[1].Resource
	if enc["period"].(map[string]any)["start"] != "2026-11-29T09:00:00+07:00" || enc["status"] != "finished" || enc["subject"].(map[string]any)["reference"] != "Patient/p1" {
		t.Fatalf("encounter: %v", enc)
	}
	cond := got.Entry[2].Resource
	if cond["encounter"].(map[string]any)["reference"] != "Encounter/v1" || !strings.Contains(string(raw), `"code":"J06.9"`) || got.Entry[0].Resource["gender"] != "male" {
		t.Fatalf("condition: %v", cond)
	}
	if !strings.Contains(string(raw), `"value":"3174010101200001"`) {
		t.Fatal("the NIK is part of the Patient identifier")
	}
}

func TestVisitsMonthWindowAndTotal(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{tz: "Asia/Makassar", rows: []domain.VisitRow{{DoctorID: "d", Doctor: "dr. A", Payer: "BPJS", Visits: 41}, {DoctorID: "d", Doctor: "dr. A", Payer: "Private", Visits: 63}}}
	svc, _ := newSvc(st)
	rep, err := svc.Visits(ctx, who("doctor"), "2026-11")
	if err != nil || rep.Total != 104 {
		t.Fatalf("%+v %v", rep, err)
	}
	if st.gotFrom.UTC().Format(time.RFC3339) != "2026-10-31T16:00:00Z" || st.gotTo.UTC().Format(time.RFC3339) != "2026-11-30T16:00:00Z" {
		t.Fatalf("the month follows the facility zone (WITA): %s to %s", st.gotFrom.UTC(), st.gotTo.UTC())
	}
	for _, m := range []string{"", "2026-13", "2026-1", "202611"} {
		if _, err := svc.Visits(ctx, who("doctor"), m); err == nil {
			t.Errorf("month %q must be rejected", m)
		}
	}
}

func TestNIKAndBabyRules(t *testing.T) {
	for nik, want := range map[string]bool{"3174010101200001": true, "317401010120000": false, "31740101012000012": false, "31740101012000a1": false, "": false} {
		if domain.ValidNIK(nik) != want {
			t.Errorf("ValidNIK(%q) != %v", nik, want)
		}
	}
	today := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		birth string
		baby  bool
		age   int
	}{{"2026-06-01", true, 0}, {"2025-11-30", true, 0}, {"2025-11-29", false, 1}, {"2020-09-14", false, 6}, {"1990-12-01", false, 35}} {
		b, _ := time.Parse("2006-01-02", tc.birth)
		if domain.IsBaby(b, today) != tc.baby || domain.AgeYears(b, today) != tc.age {
			t.Errorf("%s: baby %v age %d", tc.birth, domain.IsBaby(b, today), domain.AgeYears(b, today))
		}
	}
	st := &fakeStore{}
	svc, _ := newSvc(st)
	if _, err := svc.Readiness(context.Background(), who("admin"), 101, ""); err == nil {
		t.Fatal("limit above 100")
	}
	if _, err := svc.Readiness(context.Background(), who("admin"), 0, ""); err != nil || st.today.Format("2006-01-02") != "2026-11-30" {
		t.Fatalf("today is the facility's day: %v %v", st.today, err)
	}
}

func TestFHIRImmunizations(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{imm: domain.FHIRImmunizationData{
		Patients: []domain.FHIRPatient{{ID: "p1", NIK: "3174010101200001", Name: "Rendra Wijaya", Sex: "M", BirthDate: "2026-01-14"}},
		Doses: []domain.FHIRDose{
			{ID: "d1", PatientID: "p1", Code: "dpt1", Date: "2026-11-10", BatchNo: "B-77", Expiry: "2027-06-30", Site: "Left thigh"},
			{ID: "d2", PatientID: "p1", Code: "custom", Custom: "Rabies", Date: "2026-11-12", BatchNo: "R-1", Site: "Left upper arm"},
		},
		SkippedPatients: 2,
	}}
	svc, r := newSvc(st)
	bundle, skipped, err := svc.FHIRImmunizations(ctx, who("admin"), "2026-11-01", "2026-11-30")
	if err != nil || skipped != 2 {
		t.Fatalf("%v %d", err, skipped)
	}
	if st.gotDates != [2]string{"2026-11-01", "2026-11-30"} {
		t.Errorf("dates passed to the store: %v", st.gotDates)
	}
	raw, _ := json.Marshal(bundle)
	var got struct {
		ResourceType string `json:"resourceType"`
		Type         string `json:"type"`
		Entry        []struct {
			Resource map[string]any `json:"resource"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.ResourceType != "Bundle" || got.Type != "collection" || len(got.Entry) != 3 {
		t.Fatalf("bundle: %s", raw)
	}
	if got.Entry[0].Resource["resourceType"] != "Patient" || got.Entry[0].Resource["gender"] != "male" || !strings.Contains(string(raw), `"value":"3174010101200001"`) {
		t.Errorf("patient: %v", got.Entry[0].Resource)
	}
	imm := got.Entry[1].Resource
	vc := imm["vaccineCode"].(map[string]any)
	if imm["resourceType"] != "Immunization" || imm["status"] != "completed" || imm["occurrenceDateTime"] != "2026-11-10" || imm["lotNumber"] != "B-77" || imm["expirationDate"] != "2027-06-30" ||
		imm["patient"].(map[string]any)["reference"] != "Patient/p1" || imm["site"].(map[string]any)["text"] != "Left thigh" ||
		vc["text"] != "DPT-HB-Hib, dose 1" || vc["coding"].([]any)[0].(map[string]any)["code"] != "dpt1" {
		t.Errorf("immunization: %v", imm)
	}
	custom := got.Entry[2].Resource
	if custom["vaccineCode"].(map[string]any)["text"] != "Rabies" || custom["vaccineCode"].(map[string]any)["coding"] != nil {
		t.Errorf("custom vaccine: %v", custom)
	}
	if _, has := custom["expirationDate"]; has {
		t.Errorf("empty expiry must be left out: %v", custom)
	}
	if len(r.actions) != 1 || r.actions[0] != "satusehat.export.immunizations" || r.meta[0]["immunizations"] != 2 || r.meta[0]["skipped_patients"] != 2 {
		t.Errorf("audit = %v %v", r.actions, r.meta)
	}
	for k, v := range r.meta[0] {
		if s, ok := v.(string); ok && strings.Contains(s, "Rendra") {
			t.Errorf("audit metadata %s carries a name", k)
		}
	}

	for _, role := range []string{"doctor", "nurse", "staff", "pharmacist", "finance"} {
		if _, _, err := svc.FHIRImmunizations(ctx, who(role), "2026-11-01", "2026-11-30"); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", role, err)
		}
	}
	if _, _, err := svc.FHIRImmunizations(ctx, authctx.Principal{UserID: "u", Role: "admin"}, "2026-11-01", "2026-11-30"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("no facility: %v", err)
	}
	for _, c := range [][2]string{{"", "2026-11-30"}, {"2026-11-01", ""}, {"2026-11-30", "2026-11-01"}, {"2026-01-01", "2026-04-04"}} {
		var ve *domain.ValidationError
		if _, _, err := svc.FHIRImmunizations(ctx, who("admin"), c[0], c[1]); !errors.As(err, &ve) {
			t.Errorf("%v: %v", c, err)
		}
	}
	if len(r.actions) != 1 {
		t.Errorf("rejected exports were audited: %v", r.actions)
	}
	st.err = domain.ErrTooMany
	var ve *domain.ValidationError
	if _, _, err := svc.FHIRImmunizations(ctx, who("admin"), "2026-11-01", "2026-11-02"); !errors.As(err, &ve) {
		t.Errorf("too many doses: %v", err)
	}
}
