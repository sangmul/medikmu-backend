package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
	"github.com/sangmul/medikmu-backend/internal/printing/domain"
)

// Prescription prints a prescription for its prescriber (doctor, admin). A void one is watermarked VOID, or refused
// with ErrRxVoid when strict. A draft is watermarked "DRAFT, not valid".
func (s *Service) Prescription(ctx context.Context, who authctx.Principal, id string, strict bool) (pdf.File, error) {
	if !allowed(who, domain.RxRoles) {
		return pdf.File{}, domain.ErrForbidden
	}
	rx, err := s.src.Rx(ctx, who, id)
	if err != nil {
		return pdf.File{}, err
	}
	return s.renderRx(ctx, who, rx, strict)
}

// PharmacyPrescription prints a prescription addressed to the caller's pharmacy. The source applies the pharmacy rules.
func (s *Service) PharmacyPrescription(ctx context.Context, who authctx.Principal, id string, strict bool) (pdf.File, error) {
	if !who.HasFacility() {
		return pdf.File{}, domain.ErrForbidden
	}
	rx, err := s.src.PharmacyRx(ctx, who, id)
	if err != nil {
		return pdf.File{}, err
	}
	rx.PharmacyCopy = true
	return s.renderRx(ctx, who, rx, strict)
}

func (s *Service) renderRx(ctx context.Context, who authctx.Principal, rx domain.Rx, strict bool) (pdf.File, error) {
	if rx.Status == domain.RxVoid && strict {
		return pdf.File{}, domain.ErrRxVoid
	}
	if err := s.record(ctx, who, domain.KindPrescription, "prescription", rx.ID, rx.PatientID, RxTemplate); err != nil {
		return pdf.File{}, err
	}
	title := "Prescription"
	if rx.Number != "" {
		title += " " + rx.Number
	}
	d := pdf.New(title, RxTemplate)
	switch rx.Status {
	case domain.RxDraft:
		d.Watermark = "DRAFT, not valid"
	case domain.RxVoid:
		d.Watermark = "VOID"
	}
	l := s.letterhead(ctx, who)
	d.Footer = l.Name
	w := d.NewWriter()
	pdf.Header(w, l, "Prescription")
	number := rx.Number
	if number == "" {
		number = "(not numbered, draft)"
	}
	w.Pair("Prescription No.:", number+"   "+s.stamp(rx.Date), pdf.Style{})
	if rx.PharmacyCopy && rx.PrescriberFacilityName != "" {
		w.Pair("Prescribed at:", rx.PrescriberFacilityName, pdf.Style{})
	}
	if rx.Status == domain.RxVoid && rx.VoidReason != "" {
		w.Pair("Void:", rx.VoidReason, pdf.Style{})
	}
	w.Gap(4)
	doctor := s.practitioner(ctx, rx.DoctorID)
	if doctor.FullName == "" {
		doctor.FullName = rx.DoctorName
	}
	w.Pair("Doctor:", joinNonEmpty("  ", doctor.FullName, prefixed("STR ", doctor.STR), prefixed("SIP ", doctor.SIP)), pdf.Style{})
	patient := rx.PatientName
	if a := ageOf(rx.BirthDate, s.now()); a != "" {
		patient += ", " + a
	}
	if rx.WeightKg != nil {
		patient += fmt.Sprintf(", %g kg", pdf.Round1(*rx.WeightKg))
	}
	w.Pair("Patient:", patient, pdf.Style{})
	if len(rx.Allergies) > 0 {
		w.Pair("Allergies:", strings.Join(rx.Allergies, ", "), pdf.Style{Bold: true})
	}
	w.Rule()
	for i, ln := range rx.Lines {
		name := ln.Name
		if ln.Strength != "" {
			name += " " + ln.Strength
		}
		w.Text(fmt.Sprintf("%d. %s", i+1, name), pdf.Style{Size: 11, Bold: true}, 0)
		if ln.Form != "" {
			w.Text("Compound: "+ln.Form, pdf.Style{}, 14)
		}
		detail := joinNonEmpty(", ", ln.Dose, ln.Frequency, ln.Duration, prefixed("quantity ", ln.Quantity))
		if detail != "" {
			w.Text(detail, pdf.Style{}, 14)
		}
		if ln.Instructions != "" {
			w.Text("Instructions: "+ln.Instructions, pdf.Style{}, 14)
		}
		if len(ln.Ingredients) > 0 {
			rows := make([][]string, len(ln.Ingredients))
			for j, g := range ln.Ingredients {
				rows[j] = []string{g.Name, g.Amount}
			}
			w.Gap(2)
			w.Table([]pdf.Col{{Title: "Ingredient", Width: 260}, {Title: "Amount", Width: 160}}, rows)
		}
		w.Gap(5)
	}
	w.Rule()
	dest := "Patient collects a paper copy"
	if rx.Destination != "" {
		dest = "Sent to " + rx.Destination
	}
	w.Pair("Destination:", dest, pdf.Style{})
	pdf.SignatureBlock(w, doctor, "Signed electronically by the prescriber")
	return pdf.File{Name: pdf.FileName("prescription", rx.Number, shortID(rx.ID)), Data: d.Bytes()}, nil
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func prefixed(p, v string) string {
	if v == "" {
		return ""
	}
	return p + v
}

func joinNonEmpty(sep string, parts ...string) string {
	out := parts[:0:0]
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}
