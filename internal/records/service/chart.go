package service

import (
	"context"
	"fmt"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// Alert is a safety banner on the chart header.
type Alert struct{ Kind, Text string }

// Chart is the aggregated read behind the chart header, the Summary and Medicines tabs and the printable summary.
//
// Parts owned by modules that are not built yet are empty: immunizations (the mobile immunization module). It is not a
// field here because it has no source; the HTTP layer answers null for it, and the module that adds a source extends
// this struct. Recent and pending lab results come from the optional labs port (WithLabChart), current medicines from
// the optional prescriptions port (WithMedicines).
type Chart struct {
	Patient      domain.PatientProfile
	Alerts       []Alert
	OpenVisit    *domain.OpenVisit
	LatestVitals *domain.Vitals
	Diagnoses    []domain.Diagnosis // every diagnosis on the chart that is not removed, resolved ones included
	RecentVisits []domain.RecordSummary
	RecentLabs   []domain.LabBrief // the newest resulted tests (labs port; empty without it)
	PendingLabs  int               // tests still waiting for a result (labs port; 0 without it)
	Medicines    []domain.Medicine // current medicines (prescriptions port; empty without it)
}

// ChartSummary assembles the chart of a patient: one call per source (patients, appointments, vitals, diagnoses,
// records), none per row, so the cost does not grow with the history. One audit row (`record.chart_read`).
func (s *Service) ChartSummary(ctx context.Context, who authctx.Principal, patientID string) (Chart, error) {
	if err := s.noteAccess(who); err != nil {
		return Chart{}, err
	}
	if !uuidRe.MatchString(patientID) {
		return Chart{}, domain.ErrNotFound
	}
	profile, err := s.patients.Profile(ctx, who.FacilityID, patientID)
	if err != nil {
		return Chart{}, err
	}
	c := Chart{Patient: profile, Alerts: []Alert{}, Diagnoses: []domain.Diagnosis{}, RecentVisits: []domain.RecordSummary{}}
	for _, a := range profile.Allergies {
		c.Alerts = append(c.Alerts, Alert{Kind: "allergy", Text: a})
	}
	if c.OpenVisit, err = s.visits.OpenVisit(ctx, who.FacilityID, patientID); err != nil {
		return Chart{}, fmt.Errorf("open visit: %w", err)
	}
	vit, err := s.store.PatientVitals(ctx, who.FacilityID, patientID, domain.VitalsFilter{Limit: 1})
	if err != nil {
		return Chart{}, err
	}
	if len(vit) > 0 {
		c.LatestVitals = &vit[0]
	}
	dx, err := s.store.ListDiagnoses(ctx, who.FacilityID, patientID, domain.DiagnosisFilter{Limit: domain.ChartDiagnoses})
	if err != nil {
		return Chart{}, err
	}
	c.Diagnoses = append(c.Diagnoses, dx[:min(len(dx), domain.ChartDiagnoses)]...)
	recent, err := s.store.ListRecords(ctx, who.FacilityID, patientID, domain.RecordFilter{Limit: domain.RecentVisits})
	if err != nil {
		return Chart{}, err
	}
	c.RecentVisits = append(c.RecentVisits, recent[:min(len(recent), domain.RecentVisits)]...)
	titled(c.RecentVisits)
	c.RecentLabs = []domain.LabBrief{}
	if s.labChart != nil {
		if c.RecentLabs, err = s.labChart.RecentLabs(ctx, who.FacilityID, patientID, domain.ChartRecentLabs); err != nil {
			return Chart{}, fmt.Errorf("recent labs: %w", err)
		}
		if c.PendingLabs, err = s.labChart.PendingLabs(ctx, who.FacilityID, patientID); err != nil {
			return Chart{}, fmt.Errorf("pending labs: %w", err)
		}
	}
	c.Medicines = []domain.Medicine{}
	if s.medicines != nil {
		if c.Medicines, err = s.medicines.CurrentMedicines(ctx, who.FacilityID, patientID); err != nil {
			return Chart{}, fmt.Errorf("current medicines: %w", err)
		}
		c.Medicines = c.Medicines[:min(len(c.Medicines), domain.ChartMedicines)]
	}
	if err := s.record(ctx, who, "record.chart_read", "patient", patientID, patientID, nil); err != nil {
		return Chart{}, err
	}
	return c, nil
}
