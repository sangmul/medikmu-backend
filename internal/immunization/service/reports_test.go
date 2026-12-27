package service_test

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/immunization/domain"
	"github.com/sangmul/medikmu-backend/internal/immunization/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

func dose(code, date string) domain.Record { return domain.Record{Code: code, Date: date} }

func coverageChildren() []domain.Candidate {
	voided := dose("dpt2", "2026-12-12")
	voided.Void = &domain.Void{At: time.Time{}, Reason: "wrong vial"}
	return []domain.Candidate{
		// Born 2026-10-20: dpt1, polio2, pcv1, rota1 fall due on 2026-12-20, inside the window; hb0, bcg and polio1 fell due before it.
		{PatientID: uid(1), Name: "Ayu", SortKey: "ayu", BirthDate: "2026-10-20", Records: []domain.Record{dose("dpt1", "2026-12-21"), dose("rota1", "2026-12-20"), dose("hb0", "2026-10-20")}},
		{PatientID: uid(2), Name: "Bima", SortKey: "bima", BirthDate: "2026-10-20", Records: []domain.Record{dose("pcv1", "2027-01-05")}}, // given after the window ends
		{PatientID: uid(3), Name: "Citra", SortKey: "citra", BirthDate: "2026-10-20"},
		// Born 2026-09-10: dpt2, polio3, pcv2, rota2 fall due on 2026-12-10; the only dpt2 dose is voided.
		{PatientID: uid(4), Name: "Dewi", SortKey: "dewi", BirthDate: "2026-09-10", Records: []domain.Record{voided}},
		// Born a year earlier: nothing falls due in the window.
		{PatientID: uid(5), Name: "Eko", SortKey: "eko", BirthDate: "2025-10-20"},
	}
}

func TestCoverage(t *testing.T) {
	st := &fakeStore{children: coverageChildren()}
	svc, au := newSvc(st)
	got, err := svc.Coverage(context.Background(), doctor(), "2026-12-01", "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]service.CoverageRow{}
	for _, r := range got.Rows {
		by[r.Code] = r
	}
	if len(got.Rows) != len(domain.Schedule()) {
		t.Fatalf("rows = %d", len(got.Rows))
	}
	pct := func(v float64) *float64 { return &v }
	for _, c := range []struct {
		code            string
		eligible, given int
		percent         *float64
	}{
		{"dpt1", 3, 1, pct(33.3)},
		{"rota1", 3, 1, pct(33.3)},
		{"pcv1", 3, 0, pct(0)}, // a dose given after the period does not count
		{"polio2", 3, 0, pct(0)},
		{"dpt2", 1, 0, pct(0)}, // a voided dose does not count
		{"hb0", 0, 0, nil},     // given, but it fell due before the period: not in this cohort
		{"mr1", 0, 0, nil},
	} {
		r := by[c.code]
		if r.Eligible != c.eligible || r.Given != c.given || (r.Percent == nil) != (c.percent == nil) || (c.percent != nil && *r.Percent != *c.percent) {
			t.Errorf("%s = %+v, want eligible %d given %d percent %v", c.code, r, c.eligible, c.given, c.percent)
		}
	}
	if st.facility != fac {
		t.Errorf("facility %q", st.facility)
	}
	if len(au.Entries) != 1 || au.Entries[0].Action != "immunization.report.coverage" {
		t.Errorf("audit = %+v", au.Entries)
	}
	for _, e := range au.Entries {
		if e.PatientID != "" {
			t.Errorf("an aggregate report names a patient: %+v", e)
		}
	}
}

func TestCoverageBatches(t *testing.T) {
	// More children than one store batch: every child is counted once.
	var kids []domain.Candidate
	for i := 1; i <= 250; i++ {
		kids = append(kids, domain.Candidate{PatientID: uid(i), Name: "n", SortKey: fmt.Sprintf("k%04d", i), BirthDate: "2026-10-20"})
	}
	svc, _ := newSvc(&fakeStore{children: kids})
	got, err := svc.Coverage(context.Background(), doctor(), "2026-12-01", "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range got.Rows {
		if r.Code == "dpt1" && r.Eligible != 250 {
			t.Fatalf("dpt1 eligible = %d, want 250", r.Eligible)
		}
	}
}

func TestCoverageCSV(t *testing.T) {
	svc, _ := newSvc(&fakeStore{children: coverageChildren()})
	b, err := svc.CoverageCSV(context.Background(), doctor(), "2026-12-01", "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	recs, err := csv.NewReader(strings.NewReader(string(b))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(recs[0], ",") != "Code,Vaccine,Dose,Eligible,Given,Coverage %" || len(recs) != 1+len(domain.Schedule()) {
		t.Fatalf("csv = %q", b)
	}
	var dpt1, mr1 []string
	for _, r := range recs {
		switch r[0] {
		case "dpt1":
			dpt1 = r
		case "mr1":
			mr1 = r
		}
	}
	if strings.Join(dpt1, ",") != "dpt1,DPT-HB-Hib,Dose 1,3,1,33.3" || strings.Join(mr1, ",") != "mr1,Measles-rubella (MR),Dose 1,0,0," {
		t.Errorf("dpt1 = %v, mr1 = %v", dpt1, mr1)
	}
}

func TestKIPIExport(t *testing.T) {
	rows := []domain.RegisterRow{
		{Record: domain.Record{Date: "2026-12-01", Code: "mr1", BatchNo: "B1", Expiry: "2027-12-01", Site: "Left thigh", Vaccinator: "Bidan Sari", Reaction: &domain.Reaction{Severity: "Severe", Note: "demam tinggi, kejang"}},
			MRN: "RM-1", PatientName: "=HYPERLINK(\"x\")", BirthDate: "2026-01-02", Sex: "F"},
		{Record: domain.Record{Date: "2026-12-02", Code: "dpt1", BatchNo: "B2", Expiry: "2027-12-01", Site: "Left thigh", Vaccinator: "dr. A"}, MRN: "RM-2", PatientName: "Dewi", BirthDate: "2025-01-02", Sex: "M"},
	}
	st := &fakeStore{register: rows}
	svc, au := newSvc(st)
	ctx := context.Background()
	b, err := svc.ExportKIPI(ctx, doctor(), "2026-12-01", "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if lines[0] != "Date given,MRN,Patient,Birth date,Sex,Vaccine,Dose,Batch no,Expiry,Site,Severity" || len(lines) != 2 {
		t.Fatalf("csv = %q", b)
	}
	if !strings.Contains(lines[1], `"'=HYPERLINK(""x"")"`) || !strings.HasSuffix(lines[1], ",Severe") || !strings.Contains(lines[1], "Measles-rubella (MR)") {
		t.Errorf("row = %q", lines[1])
	}
	for _, leaked := range []string{"kejang", "Bidan Sari", "Dewi"} {
		if strings.Contains(string(b), leaked) {
			t.Errorf("the export leaks %q", leaked)
		}
	}
	if len(au.Entries) != 1 || au.Entries[0].Action != "immunization.export.kipi" || au.Entries[0].Metadata["rows"] != 1 {
		t.Errorf("audit = %+v", au.Entries)
	}
}

func TestReportsAccessAndRange(t *testing.T) {
	svc, au := newSvc(&fakeStore{})
	ctx := context.Background()
	calls := map[string]func(who authctx.Principal, from, to string) error{
		"coverage": func(w authctx.Principal, f, t string) error { _, err := svc.Coverage(ctx, w, f, t); return err },
		"csv":      func(w authctx.Principal, f, t string) error { _, err := svc.CoverageCSV(ctx, w, f, t); return err },
		"kipi":     func(w authctx.Principal, f, t string) error { _, err := svc.ExportKIPI(ctx, w, f, t); return err },
	}
	for name, call := range calls {
		for _, c := range []struct {
			who          authctx.Principal
			from, to     string
			forbidden    bool
			invalidField string
		}{
			{nurse(), "2026-12-01", "2026-12-31", true, ""},
			{authctx.Principal{UserID: uid(1), Role: "doctor"}, "2026-12-01", "2026-12-31", true, ""},
			{doctor(), "", "2026-12-31", false, "from"},
			{doctor(), "2026-12-31", "2026-12-01", false, "to"},
			{doctor(), "2025-01-01", "2026-12-31", false, "to"},
		} {
			err := call(c.who, c.from, c.to)
			var ve *domain.ValidationError
			switch {
			case c.forbidden && !errors.Is(err, domain.ErrForbidden):
				t.Errorf("%s: err = %v, want forbidden", name, err)
			case c.invalidField != "" && (!errors.As(err, &ve) || ve.Fields[c.invalidField] == ""):
				t.Errorf("%s: err = %v, want invalid %s", name, err, c.invalidField)
			}
		}
		if err := call(authctx.Principal{UserID: uid(2), FacilityID: fac, Role: "admin"}, "2026-12-01", "2026-12-31"); err != nil {
			t.Errorf("%s: admin: %v", name, err)
		}
	}
	if len(au.Entries) != len(calls) { // one per admin call
		t.Errorf("rejected requests were audited: %d entries", len(au.Entries))
	}
}
