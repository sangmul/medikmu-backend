package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
	"github.com/sangmul/medikmu-backend/internal/printing/domain"
	"github.com/sangmul/medikmu-backend/internal/printing/service"
)

type recorder struct {
	rows []audit.Entry
	err  error
}

func (r *recorder) Record(_ context.Context, e audit.Entry) error {
	if r.err != nil {
		return r.err
	}
	r.rows = append(r.rows, e)
	return nil
}

type ident struct{}

func (ident) Letterhead(context.Context, string) (pdf.Letterhead, error) {
	return pdf.Letterhead{Name: "Klinik Sehat Bersama", Address: "Jl. Kemang Raya No. 18", Phone: "+622171912399"}, nil
}
func (ident) Practitioner(context.Context, string) (pdf.Practitioner, error) {
	return pdf.Practitioner{FullName: "dr. Anindya Prameswari, Sp.A", STR: "1234567890123456", SIP: "503/123/SIP/2026"}, nil
}

type source struct {
	rx   domain.Rx
	lab  domain.LabResult
	req  domain.Requisition
	sum  domain.Summary
	ecg  domain.Ecg
	err  error
	seen int
}

func (s *source) Rx(context.Context, authctx.Principal, string) (domain.Rx, error) {
	s.seen++
	return s.rx, s.err
}
func (s *source) PharmacyRx(context.Context, authctx.Principal, string) (domain.Rx, error) {
	return s.rx, s.err
}
func (s *source) LabResult(context.Context, authctx.Principal, string) (domain.LabResult, error) {
	return s.lab, s.err
}
func (s *source) Requisition(context.Context, authctx.Principal, string) (domain.Requisition, error) {
	return s.req, s.err
}
func (s *source) Summary(context.Context, authctx.Principal, string) (domain.Summary, error) {
	return s.sum, s.err
}
func (s *source) Ecg(context.Context, authctx.Principal, string) (domain.Ecg, error) {
	return s.ecg, s.err
}

var now = time.Date(2026, 12, 18, 3, 0, 0, 0, time.UTC)

func doctor() authctx.Principal {
	return authctx.Principal{UserID: "u1", FacilityID: "f1", Role: "doctor"}
}

func setup() (*service.Service, *source, *recorder) {
	w := 17.5
	reviewed := now
	src := &source{
		rx: domain.Rx{ID: "11111111-aaaa", Number: "RX-26-004517", Status: "signed", Date: now, DoctorID: "u1", PatientID: "p1", PatientName: "Salsabila Nur Aísyah",
			BirthDate: "2020-12-19", WeightKg: &w, Allergies: []string{"Penicillin"}, Destination: "Apotek Sehat",
			Lines: []domain.RxLine{
				{Name: "Paracetamol", Strength: "500 mg", Dose: "1 tablet", Frequency: "3x sehari", Duration: "3 hari", Quantity: "9", Instructions: "Setelah makan"},
				{Name: "Racikan batuk", Form: "Mix well and divide into 10 packets", Dose: "1 bungkus", Ingredients: []domain.RxIngredient{{Name: "Ambroxol", Amount: "15 mg"}, {Name: "CTM", Amount: "1 mg"}}},
			}},
		lab: domain.LabResult{ID: "r1", Accession: "ACC-0001", TestName: "Complete blood count", Status: "resulted", PatientID: "p1", PatientName: "Siti Nurhaliza", MRN: "MRN-1",
			BirthDate: "1990-02-01", Sex: "female", OrderedBy: "dr. Anindya", CollectedAt: &now, ResultedAt: &now, EnteredBy: "Nurse Ayu", ReviewedBy: "dr. Anindya", Interpretation: "Mild leukocytosis",
			Values: []domain.LabValue{
				{Name: "Leukocytes", Value: 12.1, Unit: "x10^3/uL", RefLow: 4, RefHigh: 10, Flag: "high"},
				{Name: "Hemoglobin", Value: 13, Unit: "g/dL", RefLow: 12, RefHigh: 16, Flag: "normal"}}},
		req: domain.Requisition{ID: "o1", OrderNumber: "LAB-26-0001", External: true, ExternalLab: "Prodia", PatientID: "p1", PatientName: "Siti Nurhaliza", MRN: "MRN-1",
			OrderedBy: "dr. Anindya", Priority: "routine", Reason: "Check cholesterol", OrderedAt: now,
			Tests: []domain.RequisitionTest{{Name: "Lipid profile", Fasting: true}, {Name: "HbA1c", BPJSCovered: true}}},
		sum: domain.Summary{PatientID: "p1", Name: "Siti Nurhaliza", MRN: "MRN-1", BirthDate: "1990-02-01", Sex: "female", Allergies: nil,
			Vitals:   &domain.SummaryVitals{Date: "2026-12-10", MeasuredBy: "Nurse Ayu", WeightKg: 60},
			Problems: []string{"J06.9 Acute URI"}, Medicines: []string{"Paracetamol 500 mg"}, Visits: []string{"2026-12-10 dr. Anindya"}},
		ecg: domain.Ecg{ID: "e1", PatientID: "p1", PatientName: "Siti Nurhaliza", MRN: "MRN-1", RecordedAt: now, RateBpm: 72, PRMs: 160, QRSMs: 90, QTcMs: 410, Rhythm: "Sinus", Interpretation: "Normal ECG", ReviewedBy: "dr. Anindya", ReviewedAt: &reviewed},
	}
	rec := &recorder{}
	return service.New(src, rec, service.WithIdentity(ident{}), service.WithClock(func() time.Time { return now })), src, rec
}

func text(t *testing.T, f pdf.File) string {
	t.Helper()
	if !strings.HasSuffix(f.Name, ".pdf") || strings.ContainsAny(f.Name, ` /\"`) {
		t.Errorf("file name %q", f.Name)
	}
	s, err := pdf.ExtractText(f.Data)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func wantAll(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}

func TestPrescriptionGolden(t *testing.T) {
	svc, _, rec := setup()
	f, err := svc.Prescription(context.Background(), doctor(), "x", false)
	if err != nil {
		t.Fatal(err)
	}
	s := text(t, f)
	wantAll(t, s, "Klinik Sehat Bersama", "Jl. Kemang Raya No. 18", "RX-26-004517", "18-12-2026", "dr. Anindya Prameswari, Sp.A", "STR 1234567890123456", "SIP 503/123/SIP/2026",
		"Salsabila Nur Aísyah", "5 years", "17.5 kg", "Penicillin", "Paracetamol 500 mg", "Setelah makan", "Compound: Mix well and divide into 10 packets",
		"Ambroxol", "15 mg", "Sent to Apotek Sehat")
	if strings.Contains(s, "DRAFT") || strings.Contains(s, "VOID") {
		t.Error("a signed prescription has no watermark")
	}
	if pdf.Metadata(f.Data, "TemplateVersion") != service.RxTemplate {
		t.Error("template version not stamped")
	}
	if len(rec.rows) != 1 || rec.rows[0].Action != "pdf.prescription" || rec.rows[0].ResourceID != "11111111-aaaa" || rec.rows[0].PatientID != "p1" {
		t.Errorf("audit: %+v", rec.rows)
	}
	for _, v := range rec.rows[0].Metadata {
		if str, ok := v.(string); ok && strings.Contains(str, "Paracetamol") {
			t.Error("audit holds content")
		}
	}
}

func TestPrescriptionPaperCopyAndWatermarks(t *testing.T) {
	svc, src, _ := setup()
	src.rx.Destination = ""
	f, _ := svc.Prescription(context.Background(), doctor(), "x", false)
	wantAll(t, text(t, f), "Patient collects a paper copy")

	src.rx.Status, src.rx.Number = "draft", ""
	f, _ = svc.Prescription(context.Background(), doctor(), "x", false)
	wantAll(t, text(t, f), "DRAFT, not valid", "(not numbered, draft)")

	src.rx.Status, src.rx.VoidReason = "void", "Wrong dose"
	f, err := svc.Prescription(context.Background(), doctor(), "x", false)
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, text(t, f), "VOID", "Wrong dose")
	if _, err := svc.Prescription(context.Background(), doctor(), "x", true); !errors.Is(err, domain.ErrRxVoid) {
		t.Errorf("strict void: %v", err)
	}
}

func TestLabResultGolden(t *testing.T) {
	svc, src, rec := setup()
	f, err := svc.LabResult(context.Background(), doctor(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, text(t, f), "Laboratory report", "ACC-0001", "Siti Nurhaliza", "MRN-1", "1 of 2 results are outside the reference range: Leukocytes",
		"12.1", "x10^3/uL", "4 - 10", "HIGH", "Mild leukocytosis", "Nurse Ayu")
	if rec.rows[0].Action != "pdf.lab_result" {
		t.Errorf("audit: %+v", rec.rows)
	}
	src.lab.Status = "sent_external"
	if _, err := svc.LabResult(context.Background(), doctor(), "r1"); !errors.Is(err, domain.ErrResultPending) {
		t.Errorf("pending: %v", err)
	}
	src.lab.Status, src.lab.Values, src.lab.External = "resulted", nil, true
	if _, err := svc.LabResult(context.Background(), doctor(), "r1"); !errors.Is(err, domain.ErrNoValues) {
		t.Errorf("no values: %v", err)
	}
	if n := len(rec.rows); n != 1 {
		t.Errorf("refused documents write no pdf audit row, got %d rows", n)
	}
}

func TestRequisitionGolden(t *testing.T) {
	svc, src, _ := setup()
	nurse := authctx.Principal{UserID: "u2", FacilityID: "f1", Role: "staff"}
	f, err := svc.Requisition(context.Background(), nurse, "o1")
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, text(t, f), "Laboratory requisition", "To:", "Prodia", "LAB-26-0001", "Lipid profile", "Fast for 8 hours", "Bring your ID and your BPJS card")
	src.req.Tests[0].Fasting = false
	f, _ = svc.Requisition(context.Background(), nurse, "o1")
	if strings.Contains(text(t, f), "Fast for 8 hours") {
		t.Error("fasting line printed without a fasting test")
	}
	src.req.External = false
	if _, err := svc.Requisition(context.Background(), nurse, "o1"); !errors.Is(err, domain.ErrNotExternal) {
		t.Errorf("internal: %v", err)
	}
}

func TestSummaryAndEcg(t *testing.T) {
	svc, src, _ := setup()
	f, err := svc.Summary(context.Background(), doctor(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, text(t, f), "Patient summary", "No known allergies", "weight 60 kg", "measured by Nurse Ayu", "J06.9 Acute URI", "Paracetamol 500 mg", "Last visits")
	if s := text(t, f); strings.Contains(s, "estimated") {
		t.Error("estimated values are never printed")
	}
	src.sum.Vitals = nil
	f, _ = svc.Summary(context.Background(), doctor(), "p1")
	wantAll(t, text(t, f), "None recorded")

	f, err = svc.Ecg(context.Background(), doctor(), "e1")
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, text(t, f), "Electrocardiogram", "72 bpm", "160 ms", "410 ms", "Sinus", "Normal ECG", "Reviewed by dr. Anindya")
}

func TestRolesAndErrors(t *testing.T) {
	svc, src, rec := setup()
	ctx := context.Background()
	role := func(r string) authctx.Principal { return authctx.Principal{UserID: "u", FacilityID: "f1", Role: r} }
	cases := []struct {
		name string
		call func(authctx.Principal) error
		ok   []string
	}{
		{"rx", func(p authctx.Principal) error { _, err := svc.Prescription(ctx, p, "x", false); return err }, []string{"doctor", "admin"}},
		{"lab result", func(p authctx.Principal) error { _, err := svc.LabResult(ctx, p, "x"); return err }, []string{"doctor", "admin"}},
		{"requisition", func(p authctx.Principal) error { _, err := svc.Requisition(ctx, p, "x"); return err }, []string{"doctor", "nurse", "admin", "staff"}},
		{"summary", func(p authctx.Principal) error { _, err := svc.Summary(ctx, p, "x"); return err }, []string{"doctor"}},
		{"ecg", func(p authctx.Principal) error { _, err := svc.Ecg(ctx, p, "x"); return err }, []string{"doctor"}},
	}
	for _, c := range cases {
		for _, r := range []string{"doctor", "nurse", "admin", "staff", "pharmacist"} {
			err := c.call(role(r))
			allowed := false
			for _, o := range c.ok {
				allowed = allowed || o == r
			}
			if allowed && err != nil || !allowed && !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("%s as %s: %v", c.name, r, err)
			}
		}
		if err := c.call(authctx.Principal{UserID: "u", Role: "doctor"}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s without facility: %v", c.name, err)
		}
	}
	before := len(rec.rows)
	src.err = domain.ErrNotFound
	if _, err := svc.Prescription(ctx, doctor(), "x", false); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("not found: %v", err)
	}
	if len(rec.rows) != before {
		t.Error("a missing document must not be audited as printed")
	}
	src.err = nil
	rec.err = errors.New("audit down")
	if _, err := svc.Prescription(ctx, doctor(), "x", false); err == nil {
		t.Error("no audit, no data")
	}
}

func TestPharmacyCopy(t *testing.T) {
	svc, src, rec := setup()
	src.rx.PrescriberFacilityName = "Klinik Sehat Bersama"
	pharmacist := authctx.Principal{UserID: "u9", FacilityID: "f9", Role: "pharmacist"}
	f, err := svc.PharmacyPrescription(context.Background(), pharmacist, "x", false)
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, text(t, f), "Prescribed at:", "Penicillin")
	if rec.rows[0].FacilityID != "f9" {
		t.Errorf("the pharmacy's own audit log: %+v", rec.rows[0])
	}
	if _, err := svc.PharmacyPrescription(context.Background(), authctx.Principal{UserID: "u"}, "x", false); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("no facility: %v", err)
	}
}
