package service

import (
	"context"
	"fmt"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// PutVitals records the vitals of a visit, replacing an earlier set (the replaced set stays in the history table).
// created is true for the first set. The visit must be open and checked in to a registered patient.
func (s *Service) PutVitals(ctx context.Context, who authctx.Principal, visitID string, in domain.VitalsInput) (v domain.Vitals, created bool, err error) {
	if !who.HasFacility() || !domain.CanWriteVitals(who.Role) {
		return domain.Vitals{}, false, domain.ErrForbidden
	}
	visit, err := s.visit(ctx, who, visitID)
	if err != nil {
		return domain.Vitals{}, false, err
	}
	switch {
	case visit.Closed():
		return domain.Vitals{}, false, domain.ErrVisitClosed
	case visit.PatientID == "":
		return domain.Vitals{}, false, domain.ErrVisitNoPatient
	}
	set, fields := domain.ValidateVitals(in)
	if fields != nil {
		return domain.Vitals{}, false, invalid(fields)
	}
	saved, created, err := s.store.SaveVitals(ctx, who.FacilityID, visit.ID, visit.PatientID, who.UserID, set, s.now())
	if err != nil {
		return domain.Vitals{}, false, err
	}
	if err := s.record(ctx, who, "vitals.write", "vitals", visit.ID, visit.PatientID, map[string]any{"visit_id": visit.ID, "replaced": !created}); err != nil {
		return domain.Vitals{}, false, err
	}
	return saved, created, nil
}

// VisitVitals returns the vitals of a visit (ErrNotFound when none were recorded) and records the access.
func (s *Service) VisitVitals(ctx context.Context, who authctx.Principal, visitID string) (domain.Vitals, error) {
	if !who.HasFacility() || !domain.CanReadVisitVitals(who.Role) {
		return domain.Vitals{}, domain.ErrForbidden
	}
	visit, err := s.visit(ctx, who, visitID)
	if err != nil {
		return domain.Vitals{}, err
	}
	v, err := s.store.VisitVitals(ctx, who.FacilityID, visit.ID)
	if err != nil {
		return domain.Vitals{}, err
	}
	if err := s.record(ctx, who, "vitals.read", "vitals", visit.ID, v.PatientID, map[string]any{"visit_id": visit.ID}); err != nil {
		return domain.Vitals{}, err
	}
	return v, nil
}

// VitalsQuery filters PatientVitals. From and To are facility-local visit days (inclusive).
type VitalsQuery struct {
	From, To string
	Limit    int
	Cursor   *domain.Cursor
}

// VitalsPage is a page of a patient's vitals, newest first.
type VitalsPage struct {
	Rows []domain.Vitals
	Next *domain.Cursor
}

// PatientVitals returns a patient's vitals history, newest first, and records the access.
func (s *Service) PatientVitals(ctx context.Context, who authctx.Principal, patientID string, q VitalsQuery) (VitalsPage, error) {
	if !who.HasFacility() || !domain.CanReadPatientVitals(who.Role) {
		return VitalsPage{}, domain.ErrForbidden
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return VitalsPage{}, err
	}
	fields := map[string]string{}
	if q.From != "" && !validDate(q.From) {
		fields["from"] = "format YYYY-MM-DD"
	}
	if q.To != "" && !validDate(q.To) {
		fields["to"] = "format YYYY-MM-DD"
	}
	limit, lerr := pageLimit(q.Limit, domain.DefaultVitalsLimit, domain.MaxVitalsLimit)
	if lerr != nil {
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxVitalsLimit)
	}
	if len(fields) > 0 {
		return VitalsPage{}, invalid(fields)
	}
	rows, err := s.store.PatientVitals(ctx, who.FacilityID, patientID, domain.VitalsFilter{From: q.From, To: q.To, Cursor: q.Cursor, Limit: limit})
	if err != nil {
		return VitalsPage{}, err
	}
	page := VitalsPage{Rows: rows}
	if len(rows) > limit {
		page.Rows = rows[:limit]
		last := rows[limit-1]
		page.Next = &domain.Cursor{At: last.MeasuredAt, ID: last.VisitID}
	}
	if err := s.record(ctx, who, "vitals.read", "vitals", "", patientID, nil); err != nil {
		return VitalsPage{}, err
	}
	return page, nil
}

// VitalsForVisits is the port the appointments queue uses for its vitals badge: one call for a whole list, no audit of
// its own (the queue read is audited as visit.list). Visits without vitals are absent from the map.
func (s *Service) VitalsForVisits(ctx context.Context, facilityID string, visitIDs []string) (map[string]domain.Vitals, error) {
	if len(visitIDs) == 0 {
		return map[string]domain.Vitals{}, nil
	}
	return s.store.VitalsForVisits(ctx, facilityID, visitIDs)
}

// LatestWeightKg is the port the prescriptions module uses: the weight of the patient's newest vitals set. It writes no
// audit row (the prescription that carries the weight is audited by its own module). ok is false without vitals.
func (s *Service) LatestWeightKg(ctx context.Context, facilityID, patientID string) (kg float64, ok bool, err error) {
	if !uuidRe.MatchString(patientID) {
		return 0, false, nil
	}
	rows, err := s.store.PatientVitals(ctx, facilityID, patientID, domain.VitalsFilter{Limit: 1})
	if err != nil || len(rows) == 0 {
		return 0, false, err
	}
	return rows[0].WeightKg, true, nil
}

// PatientVitalsFeed returns a patient's vitals sets at the facility, newest first, for the patient app. Like
// LatestWeightKg it neither authorizes nor audits: the patientview module resolves the account's link and audits the
// read. From and To are facility-local visit days (inclusive, "" for open).
func (s *Service) PatientVitalsFeed(ctx context.Context, facilityID, patientID, from, to string, limit int) ([]domain.Vitals, error) {
	if !uuidRe.MatchString(patientID) {
		return nil, nil
	}
	rows, err := s.store.PatientVitals(ctx, facilityID, patientID, domain.VitalsFilter{From: from, To: to, Limit: limit})
	if err != nil {
		return nil, err
	}
	return rows[:min(len(rows), limit)], nil
}
