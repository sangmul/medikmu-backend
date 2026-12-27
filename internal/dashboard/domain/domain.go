// Package domain holds the types of the dashboard module: read-only statistics per role. It owns no tables; the store reads the
// indexed tables of the clinical modules and the service shapes the numbers into one view per role.
package domain

import (
	"context"
	"errors"
	"time"
)

// Views.
const (
	ViewDoctor   = "doctor"
	ViewQueue    = "queue"
	ViewClinic   = "clinic"
	ViewPharmacy = "pharmacy"
	ViewHospital = "hospital"
)

// Facility kinds the view selection cares about.
const (
	KindHospital = "hospital"
	KindPharmacy = "pharmacy"
	KindSolo     = "solo_doctor"
)

// Errors.
var (
	ErrForbidden      = errors.New("dashboard: forbidden")
	ErrFacilityNotSet = errors.New("dashboard: no active facility")
	ErrDoctorNotFound = errors.New("dashboard: doctor not found")
)

// ValidationError lists the fields of a bad query.
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "dashboard: invalid request" }

// Window is the local calendar day the numbers are about, as instants.
type Window struct {
	Date     string // YYYY-MM-DD in the facility's time zone
	From, To time.Time
	Loc      *time.Location
	Now      time.Time
}

// Shift moves the window by whole calendar days of the facility's zone.
func (w Window) Shift(days int) Window {
	f, t := w.From.In(w.Loc).AddDate(0, 0, days), w.To.In(w.Loc).AddDate(0, 0, days)
	return Window{Date: f.Format("2006-01-02"), From: f, To: t, Loc: w.Loc, Now: w.Now.In(w.Loc).AddDate(0, 0, days)}
}

// Facility is what the service needs to know about the caller's facility.
type Facility struct {
	Name, Kind, Timezone string
}

// NextPatient is the next visit of a doctor.
type NextPatient struct {
	VisitID     string
	PatientName string
	StartsAt    time.Time
	Status      string
}

// DayCount is a count on a local date.
type DayCount struct {
	Date  string
	Count int
}

// DiagnosisCount is one row of the top diagnoses.
type DiagnosisCount struct {
	Code, Title string
	Count       int
}

// DoctorStats are the raw numbers of the doctor view.
type DoctorStats struct {
	PatientsToday, Seen         int
	Next                        *NextPatient
	LabTotal, LabAbnormal       int
	NotesTotal, NotesOlderToday int
	InRoomVisitID               string
	Week                        []DayCount
	TopDiagnoses                []DiagnosisCount
}

// QueueStats are the raw numbers of the nurse and front desk view.
type QueueStats struct {
	StillToArrive, Waiting, AtLab, VitalsNeeded, SeenToday int
	LabPending, LabUrgent, LabPatientWaiting               int
}

// DoctorDay is a doctor's working state today.
type DoctorDay struct {
	UserID, FullName, Specialty string
	HasHours, OnLeave           bool
	InHours, InGap              bool // inside an hour range now; between two ranges now
	InRoom                      bool
	WorkMinutes, BookedMinutes  int
}

// WaitingGroup is a count of waiting visits for a specialty.
type WaitingGroup struct {
	Specialty string
	Waiting   int
}

// ClinicStats are the raw numbers of the manager view.
type ClinicStats struct {
	Visits, WaitingNow int
	AvgWait            *int
	ByHour             []DayCount // Date holds the hour
	WaitingBySpecialty []WaitingGroup
	Doctors            []DoctorDay
}

// PharmacyStats are the raw numbers of the pharmacy view.
type PharmacyStats struct{ ToVerify, Preparing, Ready, CollectedToday int }

// LabDay is the laboratory line of the hospital view.
type LabDay struct {
	Patients int
	AvgWait  *int
}

// Store reads the numbers. Every query filters by the facility; nothing writes.
type Store interface {
	Facility(ctx context.Context, id string) (Facility, error)
	IsDoctor(ctx context.Context, facilityID, userID string) (bool, error)
	Doctor(ctx context.Context, facilityID, doctorID string, w Window) (DoctorStats, error)
	Queue(ctx context.Context, facilityID string, w Window, lab bool) (QueueStats, error)
	Visits(ctx context.Context, facilityID string, w Window) (int, error)
	Clinic(ctx context.Context, facilityID string, w Window) (ClinicStats, error)
	Pharmacy(ctx context.Context, facilityID string, w Window) (PharmacyStats, error)
	Lab(ctx context.Context, facilityID string, w Window) (LabDay, error)
}

// Revenue is the consumer-side port to billing: money collected in a window, in rupiah.
type Revenue interface {
	Collected(ctx context.Context, facilityID string, from, to time.Time) (int64, error)
}

// FlowDay is the number of admissions and discharges on one local date.
type FlowDay struct {
	Date                 string
	Admitted, Discharged int
}

// Inpatient is the consumer-side port to the inpatient module: admissions and discharges per local date in [from, to), oldest
// first, zeros included. The hospital view's chart.
type Inpatient interface {
	Flow(ctx context.Context, facilityID string, from, to time.Time, loc *time.Location) ([]FlowDay, error)
}
