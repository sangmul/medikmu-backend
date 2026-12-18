// Package domain holds what the printable documents (#25) need: the documents' source data as plain structs and the
// ports through which the printing service reads them. The sources are other modules; cmd/api adapts their services.
package domain

import (
	"context"
	"errors"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Errors. Handlers map them to HTTP statuses.
var (
	ErrNotFound      = errors.New("not found")
	ErrForbidden     = errors.New("forbidden")
	ErrRxVoid        = errors.New("prescription is void")
	ErrResultPending = errors.New("result not entered yet")
	ErrNoValues      = errors.New("result has no values")
	ErrNotExternal   = errors.New("order is not external")
)

// Kinds of document; the audit action is "pdf.<kind>".
const (
	KindPrescription = "prescription"
	KindLabResult    = "lab_result"
	KindRequisition  = "lab_requisition"
	KindSummary      = "patient_summary"
	KindEcg          = "ecg"
)

// Roles that may print each document (the issue's table). The pharmacy copy of a prescription is checked by the
// prescriptions module's own pharmacy rules.
var (
	RxRoles          = []string{"doctor", "admin"}
	LabResultRoles   = []string{"doctor", "admin"}
	RequisitionRoles = []string{"doctor", "nurse", "admin", "staff"}
	SummaryRoles     = []string{"doctor"}
	EcgRoles         = []string{"doctor"}
)

// Prescription statuses the printout cares about.
const (
	RxDraft = "draft"
	RxVoid  = "void"
)

// Rx is a prescription as it is printed.
type Rx struct {
	ID, Number, Status     string
	Date                   time.Time
	DoctorID, DoctorName   string
	PatientID, PatientName string
	BirthDate              string // YYYY-MM-DD
	WeightKg               *float64
	Allergies              []string
	Lines                  []RxLine
	Destination            string // pharmacy name; empty means the patient collects a paper copy
	VoidReason             string
	PrescriberFacilityName string // the pharmacy copy names the clinic
	PharmacyCopy           bool
}

// RxLine is one medicine line.
type RxLine struct {
	Name, Strength, Dose, Frequency, Duration, Quantity, Instructions string
	Form                                                              string // compound lines only
	Ingredients                                                       []RxIngredient
}

// RxIngredient is one agent of a compound line.
type RxIngredient struct{ Name, Amount string }

// LabValue is one analyte of a result.
type LabValue struct {
	Name, Unit, Flag       string // Flag: low | high | normal
	Value, RefLow, RefHigh float64
}

// LabResult is a result as it is printed.
type LabResult struct {
	ID, Accession, TestName, Status string
	External                        bool
	PatientID, PatientName, MRN     string
	BirthDate, Sex                  string
	OrderedBy                       string
	CollectedAt, ResultedAt         *time.Time
	ReceivedAt                      *time.Time
	Values                          []LabValue
	Comment, Interpretation         string
	EnteredBy, ReviewedBy           string
}

// Requisition is an outside-lab order as it is printed.
type Requisition struct {
	ID, OrderNumber, Destination, ExternalLab string
	External                                  bool
	PatientID, PatientName, MRN               string
	OrderedBy, Priority, Reason               string
	OrderedAt                                 time.Time
	Tests                                     []RequisitionTest
}

// RequisitionTest is one ordered test.
type RequisitionTest struct {
	Name        string
	Fasting     bool
	BPJSCovered bool
}

// Summary is the chart of a patient as it is printed: measured values only.
type Summary struct {
	PatientID, Name, MRN, BirthDate, Sex string
	Phone, PaymentType, BPJSNumber       string
	Allergies                            []string
	Vitals                               *SummaryVitals
	Problems                             []string
	Medicines                            []string
	Visits                               []string
	Labs                                 []string
}

// SummaryVitals is the latest measured set.
type SummaryVitals struct {
	Date, MeasuredBy             string
	WeightKg                     float64
	HeightCm, TempC              *float64
	HRBpm, SpO2Pct, BPSys, BPDia *int
}

// Ecg is a recording as it is printed.
type Ecg struct {
	ID, PatientID, PatientName, MRN string
	RecordedAt                      time.Time
	RateBpm, PRMs, QRSMs, QTcMs     int
	Rhythm, Interpretation          string
	InvertedTLeads                  []string
	ReviewedBy                      string
	ReviewedAt                      *time.Time
	HasDeviceFile                   bool
}

// Source is the consumer-side port to the modules that own the data. Each method authorizes the caller itself (role and
// facility, as the owning module does) and answers ErrNotFound for a row of another facility. A source may write its own
// read audit row; the printing service writes the pdf row.
type Source interface {
	Rx(ctx context.Context, who authctx.Principal, id string) (Rx, error)
	PharmacyRx(ctx context.Context, who authctx.Principal, id string) (Rx, error)
	LabResult(ctx context.Context, who authctx.Principal, id string) (LabResult, error)
	Requisition(ctx context.Context, who authctx.Principal, id string) (Requisition, error)
	Summary(ctx context.Context, who authctx.Principal, patientID string) (Summary, error)
	Ecg(ctx context.Context, who authctx.Principal, id string) (Ecg, error)
}
