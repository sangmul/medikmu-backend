package main

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	patientsstore "github.com/sangmul/medikmu-backend/internal/patients/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	recordsdomain "github.com/sangmul/medikmu-backend/internal/records/domain"
	recordsservice "github.com/sangmul/medikmu-backend/internal/records/service"
	recordsstore "github.com/sangmul/medikmu-backend/internal/records/store"
)

// The records module reads visits from appointments and patients from patients, and the appointments queue shows a
// vitals badge read from records. Neither module imports the other: these adapters implement each side's port.

// clinicalStack is the set of modules that call each other: schedule, appointments, patients and records.
type clinicalStack struct {
	scheduling
	patients *patientsservice.Service
	records  *recordsservice.Service
}

// newClinicalStack builds the modules on pool and connects them. main and the wiring tests both use it, so a test
// exercises the connections production runs with. appointmentOpts lets tests inject a clock.
func newClinicalStack(pool *pgxpool.Pool, rec audit.Recorder, appointmentOpts ...appointmentsservice.Option) clinicalStack {
	extras := &visitExtras{}
	sch := newScheduling(pool, rec, nil, append([]appointmentsservice.Option{appointmentsservice.WithVisitExtras(extras)}, appointmentOpts...))
	patients := patientsservice.New(patientsstore.New(pool), rec, patientsservice.WithVisits(patientVisits{sch.appointments}))
	records := recordsservice.New(recordsstore.New(pool), rec, recordsVisits{sch.appointments}, recordsPatients{patients})
	extras.records = records
	return clinicalStack{scheduling: sch, patients: patients, records: records}
}

// recordsVisits adapts the appointments service to the records module's Visits port.
type recordsVisits struct{ svc *appointmentsservice.Service }

var _ recordsdomain.Visits = recordsVisits{}

func (v recordsVisits) Visit(ctx context.Context, facilityID, id string) (recordsdomain.VisitRef, error) {
	a, err := v.svc.Visit(ctx, facilityID, id)
	if err != nil {
		if errors.Is(err, appointmentsdomain.ErrNotFound) {
			return recordsdomain.VisitRef{}, recordsdomain.ErrNotFound
		}
		return recordsdomain.VisitRef{}, err
	}
	if a.Kind == appointmentsdomain.KindOpen {
		return recordsdomain.VisitRef{}, recordsdomain.ErrNotFound // an open walk-in block is not a visit
	}
	ref := recordsdomain.VisitRef{ID: a.ID, Status: a.Status, Date: a.Date}
	if a.Patient != nil {
		ref.PatientID = a.Patient.ID
	}
	return ref, nil
}

func (v recordsVisits) LocalDate(ctx context.Context, facilityID string, t time.Time) (string, error) {
	return v.svc.LocalDate(ctx, facilityID, t)
}

// recordsPatients adapts the patients service to the records module's Patients port.
type recordsPatients struct{ svc *patientsservice.Service }

var _ recordsdomain.Patients = recordsPatients{}

func (p recordsPatients) Exists(ctx context.Context, facilityID, id string) (bool, error) {
	return p.svc.Exists(ctx, facilityID, id)
}

// visitExtras adapts the records service to the appointments module's VisitExtras port: the vitals badge of the
// queue. Lab counts stay 0/0 until the labs module (#20) is built. records is set after construction because the
// records service itself needs the appointments service (recordsVisits).
type visitExtras struct{ records *recordsservice.Service }

var _ appointmentsdomain.VisitExtras = (*visitExtras)(nil)

func (e *visitExtras) VisitExtras(ctx context.Context, facilityID string, appointmentIDs []string) (map[string]appointmentsdomain.VisitExtra, error) {
	if e.records == nil {
		return nil, nil
	}
	sets, err := e.records.VitalsForVisits(ctx, facilityID, appointmentIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]appointmentsdomain.VisitExtra, len(sets))
	for id, v := range sets {
		w, at := v.WeightKg, v.MeasuredAt
		out[id] = appointmentsdomain.VisitExtra{Vitals: appointmentsdomain.VisitVitals{Recorded: true, WeightKg: &w, MeasuredAt: &at, MeasuredBy: v.MeasuredBy.FullName}}
	}
	return out, nil
}
