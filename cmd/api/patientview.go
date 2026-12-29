package main

import (
	"context"
	"errors"
	"time"

	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	familydomain "github.com/sangmul/medikmu-backend/internal/family/domain"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	labsdomain "github.com/sangmul/medikmu-backend/internal/labs/domain"
	labsservice "github.com/sangmul/medikmu-backend/internal/labs/service"
	linksdomain "github.com/sangmul/medikmu-backend/internal/links/domain"
	linksservice "github.com/sangmul/medikmu-backend/internal/links/service"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	viewdomain "github.com/sangmul/medikmu-backend/internal/patientview/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	rxdomain "github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	rxservice "github.com/sangmul/medikmu-backend/internal/prescriptions/service"
	recordsservice "github.com/sangmul/medikmu-backend/internal/records/service"
)

// viewMembers answers the patientview module's Members port: the family module owns the member, the links module the
// access rule (the active links).
type viewMembers struct {
	links  *linksservice.Service
	family *familyservice.Service
}

var _ viewdomain.Members = viewMembers{}

func (v viewMembers) build(ctx context.Context, userID string, m familydomain.Member) (viewdomain.Member, error) {
	views, err := v.links.List(ctx, authctx.Principal{UserID: userID}, m.ID)
	if errors.Is(err, linksdomain.ErrFamilyMemberNotFound) {
		return viewdomain.Member{}, viewdomain.ErrFamilyMemberNotFound
	}
	if err != nil {
		return viewdomain.Member{}, err
	}
	out := viewdomain.Member{ID: m.ID, Name: m.FullName, Links: make([]viewdomain.Link, len(views))}
	for i, l := range views {
		out.Links[i] = viewdomain.Link{PatientID: l.PatientID, FacilityID: l.FacilityID, FacilityName: l.FacilityName, Timezone: l.FacilityZone}
	}
	return out, nil
}

func (v viewMembers) Member(ctx context.Context, userID, memberID string) (viewdomain.Member, error) {
	m, err := v.family.Get(ctx, authctx.Principal{UserID: userID}, memberID)
	if errors.Is(err, familydomain.ErrNotFound) {
		return viewdomain.Member{}, viewdomain.ErrFamilyMemberNotFound // not the caller's: the same 404 as an unknown id
	}
	if err != nil {
		return viewdomain.Member{}, err
	}
	return v.build(ctx, userID, m)
}

func (v viewMembers) All(ctx context.Context, userID string) ([]viewdomain.Member, error) {
	ms, err := v.family.List(ctx, authctx.Principal{UserID: userID})
	if err != nil {
		return nil, err
	}
	out := make([]viewdomain.Member, 0, len(ms))
	for _, m := range ms {
		vm, err := v.build(ctx, userID, m)
		if err != nil {
			return nil, err
		}
		out = append(out, vm)
	}
	return out, nil
}

// viewChart answers the Chart port from the patients, records and appointments services. These are the ungated,
// facility-scoped ports; the patientview service resolved the link and audits the read.
type viewChart struct {
	patients     *patientsservice.Service
	records      *recordsservice.Service
	appointments *appointmentsservice.Service
}

var _ viewdomain.Chart = viewChart{}

func (c viewChart) Profile(ctx context.Context, facilityID, patientID string) (viewdomain.Profile, error) {
	p, err := c.patients.Profile(ctx, facilityID, patientID)
	if err != nil {
		return viewdomain.Profile{}, err
	}
	return viewdomain.Profile{Allergies: p.Allergies, Conditions: p.Conditions}, nil
}

func (c viewChart) Vitals(ctx context.Context, facilityID, patientID, from, to string, limit int) ([]viewdomain.VitalSet, error) {
	rows, err := c.records.PatientVitalsFeed(ctx, facilityID, patientID, from, to, limit)
	if err != nil {
		return nil, err
	}
	out := make([]viewdomain.VitalSet, len(rows))
	for i, r := range rows {
		out[i] = viewdomain.VitalSet{ID: r.VisitID, MeasuredAt: r.MeasuredAt, WeightKg: r.WeightKg, HeightCm: r.HeightCm, TempC: r.TempC,
			HRBpm: r.HRBpm, SpO2Pct: r.SpO2Pct, BPSys: r.BPSys, BPDia: r.BPDia}
	}
	return out, nil
}

func (c viewChart) Visits(ctx context.Context, facilityID, patientID string, from, to time.Time, limit int) ([]viewdomain.Visit, error) {
	rows, err := c.appointments.DoneVisits(ctx, facilityID, patientID, from, to, limit, 0)
	if err != nil {
		return nil, err
	}
	out := make([]viewdomain.Visit, len(rows))
	for i, a := range rows {
		out[i] = viewdomain.Visit{ID: a.ID, Reason: a.Reason, StartsAt: a.StartsAt, DoctorName: a.Doctor.FullName}
	}
	return out, nil
}

// viewLabs answers the Labs port from the labs service. Only reviewed results are listed; a single result is returned
// whatever its state so the service can tell "not released" from "not found".
type viewLabs struct{ svc *labsservice.Service }

var _ viewdomain.Labs = viewLabs{}

func (l viewLabs) Results(ctx context.Context, facilityID, patientID, from, to string, limit int) ([]viewdomain.LabResult, error) {
	rows, err := l.svc.PatientResults(ctx, facilityID, patientID, from, to, limit)
	if err != nil {
		return nil, err
	}
	out := make([]viewdomain.LabResult, len(rows))
	for i, r := range rows {
		out[i] = labResultOf(r)
	}
	return out, nil
}

func (l viewLabs) Result(ctx context.Context, facilityID, patientID, id string) (viewdomain.LabResult, error) {
	r, err := l.svc.PatientResult(ctx, facilityID, patientID, id)
	if errors.Is(err, labsdomain.ErrNotFound) {
		return viewdomain.LabResult{}, viewdomain.ErrLabResultNotFound
	}
	if err != nil {
		return viewdomain.LabResult{}, err
	}
	return labResultOf(r), nil
}

func labResultOf(r labsdomain.Result) viewdomain.LabResult {
	out := viewdomain.LabResult{ID: r.ID, Title: r.TestName, CollectedAt: r.CollectedAt, ReportedAt: r.ResultedAt, Laboratory: r.ExternalLabName,
		Cancelled: r.Status == labsdomain.ItemCancelled, Reviewed: r.Reviewed(), ReviewedAt: r.ReviewedAt, Interpretation: r.Interpretation, External: r.External()}
	if r.ReviewedBy != nil {
		out.ReviewerID, out.ReviewerName = r.ReviewedBy.ID, r.ReviewedBy.FullName
	}
	for _, v := range r.Values {
		out.Items = append(out.Items, viewdomain.LabItem{Code: v.AnalyteCode, Name: v.Name, Value: v.Value, Unit: v.Unit, RefMin: v.RefLow, RefMax: v.RefHigh, Decimal: decimals(v.Value)})
	}
	return out
}

// decimals is how many places a value needs to print exactly (at most 3).
func decimals(v float64) int {
	for d := 0; d < 3; d++ {
		scaled := v
		for i := 0; i < d; i++ {
			scaled *= 10
		}
		if scaled == float64(int64(scaled)) {
			return d
		}
	}
	return 3
}

// viewRx answers the Prescriptions port from the prescriptions service. The pharmacy of a prescription is looked up once
// per distinct pharmacy facility.
type viewRx struct{ svc *rxservice.Service }

var _ viewdomain.Prescriptions = viewRx{}

func (v viewRx) Prescriptions(ctx context.Context, facilityID, patientID string, limit int) ([]viewdomain.Rx, error) {
	rows, err := v.svc.PatientPrescriptions(ctx, facilityID, patientID, limit)
	if err != nil {
		return nil, err
	}
	contacts := map[string]*viewdomain.Pharmacy{}
	out := make([]viewdomain.Rx, 0, len(rows))
	for _, p := range rows {
		rx := viewdomain.Rx{ID: p.ID, Number: p.Number, Status: p.Status, DoctorName: p.Doctor.FullName}
		if p.SignedAt != nil {
			rx.SignedAt = *p.SignedAt
		}
		if d := p.Destination; d != nil && d.Kind == rxdomain.DestPharmacy {
			c, seen := contacts[d.PharmacyID]
			if !seen {
				if pc, err := v.svc.PharmacyContact(ctx, d.PharmacyID); err == nil {
					c = &viewdomain.Pharmacy{Name: pc.Name, Address: pc.Address, Phone: pc.Phone}
				} else {
					c = &viewdomain.Pharmacy{Name: d.PharmacyName}
				}
				contacts[d.PharmacyID] = c
			}
			rx.Pharmacy = c
		}
		for _, it := range p.Items {
			ri := viewdomain.RxItem{ID: it.ID, Name: it.Name, Strength: it.Strength, Dose: it.Dose, Frequency: it.Frequency, Instruction: it.Instructions,
				Quantity: it.Quantity, AsNeeded: rxdomain.AsNeeded(it.Frequency, it.Duration), Controlled: it.Controlled, IsCompound: it.Compound != nil}
			if it.DosesPerDay != nil {
				ri.DosesPerDay = *it.DosesPerDay
			}
			if days, ok := rxdomain.DurationDays(it.Duration); ok {
				ri.DurationDays = days
			}
			if it.Compound != nil {
				for _, g := range it.Compound.Ingredients {
					ri.Compound = append(ri.Compound, viewdomain.Ingredient{Name: g.Name, Amount: g.Amount})
				}
			}
			rx.Items = append(rx.Items, ri)
		}
		out = append(out, rx)
	}
	return out, nil
}
