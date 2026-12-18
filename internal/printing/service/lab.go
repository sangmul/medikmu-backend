package service

import (
	"context"
	"fmt"
	"strconv"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
	"github.com/sangmul/medikmu-backend/internal/printing/domain"
)

func num(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func flagText(f string) string {
	switch f {
	case "low":
		return "LOW"
	case "high":
		return "HIGH"
	}
	return ""
}

// LabResult prints a laboratory report (doctor, admin). A pending result, or one without values, has no report.
func (s *Service) LabResult(ctx context.Context, who authctx.Principal, id string) (pdf.File, error) {
	if !allowed(who, domain.LabResultRoles) {
		return pdf.File{}, domain.ErrForbidden
	}
	r, err := s.src.LabResult(ctx, who, id)
	if err != nil {
		return pdf.File{}, err
	}
	if r.Status == "waiting_for_sample" || r.Status == "sent_external" {
		return pdf.File{}, domain.ErrResultPending
	}
	if len(r.Values) == 0 {
		if r.External {
			return pdf.File{}, domain.ErrNoValues
		}
		return pdf.File{}, domain.ErrResultPending
	}
	if err := s.record(ctx, who, domain.KindLabResult, "lab_result", r.ID, r.PatientID, LabResultTemplate); err != nil {
		return pdf.File{}, err
	}
	d := pdf.New("Laboratory report "+r.Accession, LabResultTemplate)
	l := s.letterhead(ctx, who)
	d.Footer = l.Name
	w := d.NewWriter()
	pdf.Header(w, l, "Laboratory report")
	w.Pair("Test:", r.TestName, pdf.Style{Bold: true})
	w.Pair("Accession:", r.Accession, pdf.Style{})
	w.Gap(3)
	w.Pair("Patient:", r.PatientName, pdf.Style{})
	w.Pair("MRN:", r.MRN, pdf.Style{})
	w.Pair("Date of birth / sex:", joinNonEmpty(" / ", r.BirthDate, r.Sex), pdf.Style{})
	w.Pair("Ordering doctor:", r.OrderedBy, pdf.Style{})
	w.Pair("Collected:", s.stampPtr(r.CollectedAt), pdf.Style{})
	w.Pair("Reported:", s.stampPtr(r.ResultedAt), pdf.Style{})
	w.Rule()
	var flagged []string
	rows := make([][]string, len(r.Values))
	for i, v := range r.Values {
		ft := flagText(v.Flag)
		if ft != "" {
			flagged = append(flagged, v.Name)
		}
		rows[i] = []string{v.Name, num(v.Value), v.Unit, num(v.RefLow) + " - " + num(v.RefHigh), ft}
	}
	if len(flagged) > 0 {
		w.Text(fmt.Sprintf("%d of %d results are outside the reference range: %s", len(flagged), len(r.Values), joinNonEmpty(", ", flagged...)),
			pdf.Style{Size: 10, Bold: true}, 0)
		w.Gap(4)
	}
	w.Table([]pdf.Col{{Title: "Test", Width: 170}, {Title: "Result", Width: 70, Align: pdf.Right}, {Title: "Unit", Width: 80},
		{Title: "Reference range", Width: 110}, {Title: "Flag", Width: 67}}, rows)
	if r.Comment != "" {
		w.Gap(6)
		w.Pair("Laboratory comment:", r.Comment, pdf.Style{})
	}
	if r.Interpretation != "" {
		w.Pair("Doctor's interpretation:", r.Interpretation, pdf.Style{})
	}
	w.Gap(10)
	w.Pair("Entered by:", dash(r.EnteredBy), pdf.Style{})
	w.Pair("Reviewed by:", dash(r.ReviewedBy), pdf.Style{})
	return pdf.File{Name: pdf.FileName("lab-report", r.Accession), Data: d.Bytes()}, nil
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// Requisition prints the requisition of an outside-lab order (doctor, nurse, admin, staff).
func (s *Service) Requisition(ctx context.Context, who authctx.Principal, id string) (pdf.File, error) {
	if !allowed(who, domain.RequisitionRoles) {
		return pdf.File{}, domain.ErrForbidden
	}
	o, err := s.src.Requisition(ctx, who, id)
	if err != nil {
		return pdf.File{}, err
	}
	if !o.External {
		return pdf.File{}, domain.ErrNotExternal
	}
	if err := s.record(ctx, who, domain.KindRequisition, "lab_order", o.ID, o.PatientID, RequisitionTemplate); err != nil {
		return pdf.File{}, err
	}
	d := pdf.New("Laboratory requisition "+o.OrderNumber, RequisitionTemplate)
	l := s.letterhead(ctx, who)
	d.Footer = l.Name
	w := d.NewWriter()
	pdf.Header(w, l, "Laboratory requisition")
	if o.ExternalLab != "" {
		w.Pair("To:", o.ExternalLab, pdf.Style{Bold: true})
	}
	w.Pair("Order No.:", o.OrderNumber+"   "+s.stamp(o.OrderedAt), pdf.Style{})
	w.Pair("Patient:", o.PatientName, pdf.Style{})
	w.Pair("MRN:", o.MRN, pdf.Style{})
	w.Pair("Requested by:", o.OrderedBy, pdf.Style{})
	w.Pair("Priority:", o.Priority, pdf.Style{})
	w.Rule()
	fasting := false
	rows := make([][]string, len(o.Tests))
	for i, t := range o.Tests {
		fasting = fasting || t.Fasting
		rows[i] = []string{t.Name, yesNo(t.Fasting), yesNo(t.BPJSCovered)}
	}
	w.Table([]pdf.Col{{Title: "Test", Width: 280}, {Title: "Fasting", Width: 80}, {Title: "Covered by BPJS", Width: 135}}, rows)
	if o.Reason != "" {
		w.Gap(6)
		w.Pair("Reason for the tests:", o.Reason, pdf.Style{})
	}
	w.Gap(8)
	w.Text("Before you go", pdf.Style{Size: 11, Bold: true}, 0)
	if fasting {
		w.Text("- Fast for 8 hours before the sample is taken (water is allowed).", pdf.Style{}, 8)
	}
	w.Text("- Bring your ID and your BPJS card.", pdf.Style{}, 8)
	w.Text("- Tests that BPJS does not cover are paid by you.", pdf.Style{}, 8)
	w.Text("- Bring the result back to the clinic.", pdf.Style{}, 8)
	return pdf.File{Name: pdf.FileName("lab-requisition", o.OrderNumber), Data: d.Bytes()}, nil
}

func yesNo(b bool) string {
	if b {
		return "Yes"
	}
	return "No"
}
