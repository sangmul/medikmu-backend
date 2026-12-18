package service

import (
	"context"
	"fmt"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
	"github.com/sangmul/medikmu-backend/internal/printing/domain"
)

// Summary prints the patient summary (doctor). Only measured vitals are printed.
func (s *Service) Summary(ctx context.Context, who authctx.Principal, patientID string) (pdf.File, error) {
	if !allowed(who, domain.SummaryRoles) {
		return pdf.File{}, domain.ErrForbidden
	}
	c, err := s.src.Summary(ctx, who, patientID)
	if err != nil {
		return pdf.File{}, err
	}
	if err := s.record(ctx, who, domain.KindSummary, "patient", c.PatientID, c.PatientID, SummaryTemplate); err != nil {
		return pdf.File{}, err
	}
	d := pdf.New("Patient summary "+c.MRN, SummaryTemplate)
	l := s.letterhead(ctx, who)
	d.Footer = l.Name
	w := d.NewWriter()
	pdf.Header(w, l, "Patient summary")
	w.Pair("Printed:", s.stamp(s.now())+"   MRN "+c.MRN, pdf.Style{})
	w.Pair("Name:", c.Name, pdf.Style{Bold: true})
	w.Pair("Date of birth / sex:", joinNonEmpty(" / ", c.BirthDate, c.Sex), pdf.Style{})
	w.Pair("Payment:", joinNonEmpty(", ", c.PaymentType, prefixed("BPJS ", c.BPJSNumber)), pdf.Style{})
	w.Gap(3)
	if len(c.Allergies) > 0 {
		w.Pair("ALLERGIES:", joinNonEmpty(", ", c.Allergies...), pdf.Style{Bold: true})
	} else {
		w.Pair("Allergies:", "No known allergies", pdf.Style{})
	}
	w.Rule()
	section := func(title string, lines []string) {
		w.Text(title, pdf.Style{Size: 11, Bold: true}, 0)
		if len(lines) == 0 {
			w.Text("None recorded", pdf.Style{Gray: 0.4}, 8)
		}
		for _, ln := range lines {
			w.Text("- "+ln, pdf.Style{}, 8)
		}
		w.Gap(4)
	}
	var vit []string
	if v := c.Vitals; v != nil {
		vit = append(vit, fmt.Sprintf("%s: weight %s kg%s (measured by %s)", v.Date, num(pdf.Round1(v.WeightKg)), vitalText(v), v.MeasuredBy))
	}
	section("Latest vital signs", vit)
	section("Active problems", c.Problems)
	section("Current medicines", c.Medicines)
	section("Last visits", c.Visits)
	section("Recent laboratory results", c.Labs)
	w.Gap(6)
	w.Text("This summary was printed from the patient's record at the clinic. Handle it as confidential medical information.", pdf.Style{Size: 8, Gray: 0.4}, 0)
	pdf.SignatureBlock(w, s.practitioner(ctx, who.UserID), "Printed by")
	return pdf.File{Name: pdf.FileName("patient-summary", c.MRN), Data: d.Bytes()}, nil
}

func vitalText(v *domain.SummaryVitals) string {
	out := ""
	if v.HeightCm != nil {
		out += ", height " + num(pdf.Round1(*v.HeightCm)) + " cm"
	}
	if v.TempC != nil {
		out += ", temp " + num(pdf.Round1(*v.TempC)) + " C"
	}
	if v.HRBpm != nil {
		out += fmt.Sprintf(", HR %d bpm", *v.HRBpm)
	}
	if v.SpO2Pct != nil {
		out += fmt.Sprintf(", SpO2 %d%%", *v.SpO2Pct)
	}
	if v.BPSys != nil && v.BPDia != nil {
		out += fmt.Sprintf(", BP %d/%d mmHg", *v.BPSys, *v.BPDia)
	}
	return out
}

// Ecg prints an ECG recording (doctor): the measures and the interpretation. The trace of a stored device file is not
// redrawn; the printout says a device file exists.
func (s *Service) Ecg(ctx context.Context, who authctx.Principal, id string) (pdf.File, error) {
	if !allowed(who, domain.EcgRoles) {
		return pdf.File{}, domain.ErrForbidden
	}
	e, err := s.src.Ecg(ctx, who, id)
	if err != nil {
		return pdf.File{}, err
	}
	if err := s.record(ctx, who, domain.KindEcg, "ecg", e.ID, e.PatientID, EcgTemplate); err != nil {
		return pdf.File{}, err
	}
	d := pdf.New("ECG "+e.MRN, EcgTemplate)
	l := s.letterhead(ctx, who)
	d.Footer = l.Name
	w := d.NewWriter()
	pdf.Header(w, l, "Electrocardiogram (ECG)")
	w.Pair("Patient:", e.PatientName+"   MRN "+e.MRN, pdf.Style{})
	w.Pair("Recorded:", s.stamp(e.RecordedAt), pdf.Style{})
	w.Rule()
	w.Table([]pdf.Col{{Title: "Rate", Width: 90}, {Title: "PR", Width: 90}, {Title: "QRS", Width: 90}, {Title: "QTc", Width: 90}, {Title: "Rhythm", Width: 135}},
		[][]string{{fmt.Sprintf("%d bpm", e.RateBpm), fmt.Sprintf("%d ms", e.PRMs), fmt.Sprintf("%d ms", e.QRSMs), fmt.Sprintf("%d ms", e.QTcMs), e.Rhythm}})
	if len(e.InvertedTLeads) > 0 {
		w.Pair("Inverted T waves:", joinNonEmpty(", ", e.InvertedTLeads...), pdf.Style{})
	}
	w.Gap(6)
	w.Pair("Interpretation:", dash(e.Interpretation), pdf.Style{})
	if e.HasDeviceFile {
		w.Text("The recorded trace is stored as a file in the patient's record.", pdf.Style{Size: 9, Gray: 0.4}, 0)
	}
	reviewed := "Not reviewed yet"
	if e.ReviewedAt != nil {
		reviewed = "Reviewed by " + e.ReviewedBy + ", " + s.stamp(*e.ReviewedAt)
	}
	w.Pair("Status:", reviewed, pdf.Style{})
	pdf.SignatureBlock(w, s.practitioner(ctx, who.UserID), "Printed by")
	return pdf.File{Name: pdf.FileName("ecg", e.MRN, shortID(e.ID)), Data: d.Bytes()}, nil
}
