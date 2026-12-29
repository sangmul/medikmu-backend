package main

import (
	"context"
	"errors"
	"strings"

	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	labsdomain "github.com/sangmul/medikmu-backend/internal/labs/domain"
	labsservice "github.com/sangmul/medikmu-backend/internal/labs/service"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
	rxdomain "github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	rxservice "github.com/sangmul/medikmu-backend/internal/prescriptions/service"
	printdomain "github.com/sangmul/medikmu-backend/internal/printing/domain"
	recordsdomain "github.com/sangmul/medikmu-backend/internal/records/domain"
	recordsservice "github.com/sangmul/medikmu-backend/internal/records/service"
	settingsservice "github.com/sangmul/medikmu-backend/internal/settings/service"
)

// printIdentity answers the printing modules' pdf.Identity port: the letterhead from the facilities module and the
// doctor's registration numbers from the settings module. main sets both; until then documents print without them.
type printIdentity struct {
	facilities *facilitiesservice.Service
	settings   *settingsservice.Service
}

var _ pdf.Identity = (*printIdentity)(nil)

func (p *printIdentity) Letterhead(ctx context.Context, facilityID string) (pdf.Letterhead, error) {
	if p.facilities == nil {
		return pdf.Letterhead{}, nil
	}
	// The facility's own name, address and phone: the call asks as an admin of that facility.
	f, err := p.facilities.Current(ctx, authctx.Principal{FacilityID: facilityID, Role: "admin"})
	if err != nil {
		return pdf.Letterhead{}, err
	}
	return pdf.Letterhead{Name: f.Name, Address: f.Address, Phone: f.Phone}, nil
}

func (p *printIdentity) Practitioner(ctx context.Context, userID string) (pdf.Practitioner, error) {
	if p.settings == nil {
		return pdf.Practitioner{}, nil
	}
	pr, name, err := p.settings.PractitionerOf(ctx, userID)
	if err != nil {
		return pdf.Practitioner{}, err
	}
	return pdf.Practitioner{FullName: name, STR: pr.Credentials.STRNumber, SIP: pr.Credentials.SIPNumber}, nil
}

// printSource answers the printing module's domain.Source from the services that own the data. Each call goes through
// the owner's own role, facility and read-audit rules; the printing service adds the pdf audit row.
type printSource struct {
	rx       *rxservice.Service
	labs     *labsservice.Service
	records  *recordsservice.Service
	patients *patientsservice.Service
}

var _ printdomain.Source = printSource{}

func mapPrintErr(err error) error {
	switch {
	case errors.Is(err, rxdomain.ErrNotFound), errors.Is(err, labsdomain.ErrNotFound), errors.Is(err, recordsdomain.ErrNotFound), errors.Is(err, patientsdomain.ErrNotFound):
		return printdomain.ErrNotFound
	case errors.Is(err, rxdomain.ErrForbidden), errors.Is(err, labsdomain.ErrForbidden), errors.Is(err, recordsdomain.ErrForbidden), errors.Is(err, patientsdomain.ErrForbidden):
		return printdomain.ErrForbidden
	case errors.Is(err, labsdomain.ErrResultPending):
		return printdomain.ErrResultPending
	}
	return err
}

func rxLines(items []rxdomain.Item) []printdomain.RxLine {
	out := make([]printdomain.RxLine, len(items))
	for i, it := range items {
		ln := printdomain.RxLine{Name: it.Name, Strength: it.Strength, Dose: it.Dose, Frequency: it.Frequency, Duration: it.Duration, Quantity: it.Quantity, Instructions: it.Instructions}
		if it.Compound != nil {
			ln.Form = it.Compound.Form
			for _, g := range it.Compound.Ingredients {
				ln.Ingredients = append(ln.Ingredients, printdomain.RxIngredient{Name: g.Name, Amount: g.Amount})
			}
		}
		out[i] = ln
	}
	return out
}

func (p printSource) Rx(ctx context.Context, who authctx.Principal, id string) (printdomain.Rx, error) {
	r, err := p.rx.Get(ctx, who, id)
	if err != nil {
		return printdomain.Rx{}, mapPrintErr(err)
	}
	date := r.CreatedAt
	if r.SignedAt != nil {
		date = *r.SignedAt
	}
	out := printdomain.Rx{ID: r.ID, Number: r.Number, Status: r.Status, Date: date, DoctorID: r.Doctor.ID, DoctorName: r.Doctor.FullName,
		PatientID: r.Patient.ID, PatientName: r.Patient.FullName, BirthDate: r.Patient.BirthDate, WeightKg: r.WeightKg, Lines: rxLines(r.Items), VoidReason: r.VoidReason}
	if r.Destination != nil && r.Destination.Kind == "pharmacy" {
		out.Destination = r.Destination.PharmacyName
	}
	if p.patients != nil {
		if pt, err := p.patients.Profile(ctx, who.FacilityID, r.Patient.ID); err == nil {
			out.Allergies = pt.Allergies
		}
	}
	return out, nil
}

func (p printSource) PharmacyRx(ctx context.Context, who authctx.Principal, id string) (printdomain.Rx, error) {
	r, err := p.rx.PharmacyGet(ctx, who, id)
	if err != nil {
		return printdomain.Rx{}, mapPrintErr(err)
	}
	return printdomain.Rx{ID: r.ID, Number: r.Number, Status: r.Status, Date: r.SentAt, DoctorID: r.PrescriberID, DoctorName: r.PrescriberName,
		PatientID: r.PatientID, PatientName: r.Patient.FullName, BirthDate: r.Patient.BirthDate, WeightKg: r.WeightKg, Allergies: r.Patient.Allergies,
		Lines: rxLines(r.Items), PrescriberFacilityName: r.PrescriberFacility}, nil
}

func (p printSource) LabResult(ctx context.Context, who authctx.Principal, id string) (printdomain.LabResult, error) {
	v, err := p.labs.GetResult(ctx, who, id)
	if err != nil {
		return printdomain.LabResult{}, mapPrintErr(err)
	}
	r := v.Result
	out := printdomain.LabResult{ID: r.ID, Accession: r.Accession, TestName: r.TestName, Status: r.Status, External: r.External(),
		PatientID: r.Patient.ID, PatientName: r.Patient.FullName, MRN: r.Patient.MRN, BirthDate: r.Patient.BirthDate, Sex: r.Patient.Sex,
		OrderedBy: r.OrderedBy.FullName, CollectedAt: r.CollectedAt, ResultedAt: r.ResultedAt, Comment: r.Comment, Interpretation: r.Interpretation}
	if r.EnteredBy != nil {
		out.EnteredBy = r.EnteredBy.FullName
	}
	if r.ReviewedBy != nil {
		out.ReviewedBy = r.ReviewedBy.FullName
	}
	for _, x := range r.Values {
		out.Values = append(out.Values, printdomain.LabValue{Name: x.Name, Unit: x.Unit, Flag: x.Flag, Value: x.Value, RefLow: x.RefLow, RefHigh: x.RefHigh})
	}
	return out, nil
}

func (p printSource) Requisition(ctx context.Context, who authctx.Principal, id string) (printdomain.Requisition, error) {
	o, err := p.labs.GetOrder(ctx, who, id)
	if err != nil {
		return printdomain.Requisition{}, mapPrintErr(err)
	}
	out := printdomain.Requisition{ID: o.ID, OrderNumber: o.OrderNumber, Destination: o.Destination, External: o.Destination == labsdomain.DestExternal,
		ExternalLab: o.ExternalLabName, PatientID: o.Patient.ID, PatientName: o.Patient.FullName, MRN: o.Patient.MRN,
		OrderedBy: o.OrderedBy.FullName, Priority: o.Priority, Reason: o.Reason, OrderedAt: o.OrderedAt}
	for _, it := range o.Items {
		out.Tests = append(out.Tests, printdomain.RequisitionTest{Name: it.TestName, Fasting: it.Fasting, BPJSCovered: it.BPJSCovered})
	}
	return out, nil
}

func (p printSource) Summary(ctx context.Context, who authctx.Principal, patientID string) (printdomain.Summary, error) {
	c, err := p.records.ChartSummary(ctx, who, patientID)
	if err != nil {
		return printdomain.Summary{}, mapPrintErr(err)
	}
	pt := c.Patient
	out := printdomain.Summary{PatientID: pt.ID, Name: pt.FullName, MRN: pt.MRN, BirthDate: pt.BirthDate, Sex: pt.Sex, Phone: pt.Phone,
		PaymentType: pt.PaymentType, BPJSNumber: pt.BPJSNumber, Allergies: pt.Allergies}
	if v := c.LatestVitals; v != nil {
		out.Vitals = &printdomain.SummaryVitals{Date: v.Date, MeasuredBy: v.MeasuredBy.FullName, WeightKg: v.WeightKg, HeightCm: v.HeightCm,
			TempC: v.TempC, HRBpm: v.HRBpm, SpO2Pct: v.SpO2Pct, BPSys: v.BPSys, BPDia: v.BPDia}
	}
	for _, d := range c.Diagnoses {
		if d.Status != recordsdomain.StatusResolved {
			out.Problems = append(out.Problems, strings.TrimSpace(d.Code+" "+d.Title))
		}
	}
	for _, m := range c.Medicines {
		out.Medicines = append(out.Medicines, strings.TrimSpace(m.Name+" "+m.Strength+" "+m.Detail))
	}
	for i, v := range c.RecentVisits {
		if i == 4 {
			break
		}
		line := v.Date + " " + v.Doctor.FullName
		if v.PrimaryDiagnosis != nil {
			line += ", " + v.PrimaryDiagnosis.Title
		}
		out.Visits = append(out.Visits, line)
	}
	for _, l := range c.RecentLabs {
		line := l.Date + " " + l.TestName
		if l.Flag == "abnormal" {
			line += " (abnormal)"
		}
		out.Labs = append(out.Labs, line)
	}
	return out, nil
}

func (p printSource) Ecg(ctx context.Context, who authctx.Principal, id string) (printdomain.Ecg, error) {
	v, err := p.records.GetEcg(ctx, who, id)
	if err != nil {
		return printdomain.Ecg{}, mapPrintErr(err)
	}
	e := v.Ecg
	out := printdomain.Ecg{ID: e.ID, PatientID: e.PatientID, RecordedAt: e.RecordedAt, RateBpm: e.RateBpm, PRMs: e.PRMs, QRSMs: e.QRSMs, QTcMs: e.QTcMs,
		Rhythm: e.Rhythm, Interpretation: e.Interpretation, InvertedTLeads: e.InvertedTLeads, ReviewedAt: e.ReviewedAt, HasDeviceFile: e.SourceFileID != ""}
	if e.ReviewedBy != nil {
		out.ReviewedBy = e.ReviewedBy.FullName
	}
	if p.patients != nil {
		if pt, err := p.patients.Profile(ctx, who.FacilityID, e.PatientID); err == nil {
			out.PatientName, out.MRN = pt.FullName, pt.MRN
		}
	}
	return out, nil
}
