// Package domain holds the billing module (#39): one bill per visit, its lines and its payment. Money is integer rupiah
// everywhere (int64); there is no floating point in this module. Other modules add their lines through the service's AddLines.
package domain

import (
	"context"
	"errors"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Errors. Handlers map them to HTTP statuses.
var (
	ErrForbidden        = errors.New("forbidden")
	ErrBillNotFound     = errors.New("bill not found")
	ErrLineNotFound     = errors.New("line not found")
	ErrVisitNotFound    = errors.New("visit not found")
	ErrNotBillable      = errors.New("visit not billable")
	ErrAlreadyPaid      = errors.New("bill already paid")
	ErrNotPaid          = errors.New("bill not paid")
	ErrNoLines          = errors.New("bill has no lines")
	ErrLineNotRemovable = errors.New("line not removable")
	ErrKindNotAllowed   = errors.New("kind not allowed")
	ErrUserNotFound     = errors.New("user not found")
	ErrUnknownTest      = errors.New("unknown test")
	ErrInvalidCursor    = errors.New("invalid cursor")
)

// ValidationError lists invalid fields. Code overrides the API code (default validation_failed).
type ValidationError struct {
	Fields map[string]string
	Code   string
}

func (e *ValidationError) Error() string { return "validation failed" }

// Kinds of line.
const (
	KindConsultation = "consultation"
	KindLab          = "lab"
	KindMedicine     = "medicine"
	KindDocument     = "document"
	KindOther        = "other"
)

// Statuses.
const (
	StatusOpen = "open"
	StatusPaid = "paid"
)

// Payment methods. bpjs is only ever set by the server when nothing is payable.
const (
	MethodCash      = "cash"
	MethodQRIS      = "qris"
	MethodDebitCard = "debit_card"
	MethodBPJS      = "bpjs"
)

// Limits.
const (
	MaxAmount      = 100_000_000
	MinLabel       = 2
	MaxLabel       = 120
	MaxNote        = 200
	DefaultLimit   = 20
	MaxLimit       = 100
	PharmacyNote   = "Obat dibayar terpisah di apotek."
	BillDateLayout = "2006-01-02"
)

// What a bill is for (Bill.RefType).
const (
	RefVisit     = "visit"
	RefAdmission = "admission"
	RefERCase    = "er_case"
)

// Line is one charge.
type Line struct {
	ID           string
	Kind         string
	Label        string
	Amount       int64
	Covered      bool
	Ref          string
	Note         string
	Date         string
	SourceModule string
	SourceID     string
	CreatedAt    time.Time
}

// Payment is what the cashier took.
type Payment struct {
	ID         string
	Method     string
	Due        int64
	Received   int64
	Change     int64
	PaidAt     time.Time
	PaidByID   string
	PaidByName string
}

// Bill is a bill with its lines and payment (nil while open).
type Bill struct {
	ID          string
	FacilityID  string
	Number      string
	VisitID     string
	RefType     string // visit, admission or er_case: what VisitID is the id of
	PatientID   string
	PatientName string
	AgeLabel    string
	DoctorID    string
	DoctorName  string
	Date        string
	Status      string
	BPJS        bool
	Lines       []Line
	LineCount   int
	Payment     *Payment
	PaidAt      *time.Time
	CreatedAt   time.Time
	// Stored totals for list rows (which omit lines).
	ListTotals *Totals
}

// Totals are computed from the lines with integer arithmetic only.
type Totals struct{ Total, Covered, Payable int64 }

// Totals sums the bill's lines.
func (b Bill) Totals() Totals {
	if b.ListTotals != nil && b.Lines == nil {
		return *b.ListTotals
	}
	var t Totals
	for _, l := range b.Lines {
		t.Total += l.Amount
		if l.Covered {
			t.Covered += l.Amount
		}
	}
	t.Payable = t.Total - t.Covered
	return t
}

// NewBill is what the store inserts when a visit's bill opens.
type NewBill struct {
	VisitID, PatientID, PatientName, AgeLabel, DoctorID, DoctorName, Date, CreatedBy string
	RefType                                                                          string // empty means visit
	BPJS                                                                             bool
	Consultation                                                                     *Line
}

// ListFilter selects bills of one facility.
type ListFilter struct {
	From, To  string
	Status    string
	DoctorID  string
	PatientID string
	VisitID   string
	Query     string
	Limit     int
	Cursor    string
}

// Summary is the four stat cards of the billing page.
type Summary struct {
	Date                                  string
	OpenCount, PaidCount                  int
	OpenPayable, Collected, CoveredByBPJS int64
	VisitsWithoutBill                     int
}

// Store persists bills. Every method filters by facility.
type Store interface {
	// Open returns the visit's bill, creating it (with its number) in one transaction. created reports which.
	Open(ctx context.Context, facilityID string, n NewBill) (Bill, bool, error)
	Get(ctx context.Context, facilityID, id string) (Bill, error)
	ByVisit(ctx context.Context, facilityID, visitID string) (Bill, error)
	List(ctx context.Context, facilityID string, f ListFilter) ([]Bill, string, error)
	Summary(ctx context.Context, facilityID, date string) (Summary, error)
	// ForPatient returns the newest bills of one patient with lines and payment, at most limit. The caller has resolved the link.
	ForPatient(ctx context.Context, facilityID, patientID string, limit int) ([]Bill, error)
	// PaidBetween returns the bills whose payment falls in [from, to), with lines and payment (the accounting feed).
	PaidBetween(ctx context.Context, facilityID string, from, to time.Time) ([]Bill, error)
	// PaidByIDs returns the paid bills among ids, with lines and payment.
	PaidByIDs(ctx context.Context, facilityID string, ids []string) ([]Bill, error)
	// OpenCount counts the unpaid bills.
	OpenCount(ctx context.Context, facilityID string) (int, error)
	// BilledVisits returns which of the visit ids have a bill.
	BilledVisits(ctx context.Context, facilityID string, visitIDs []string) (map[string]bool, error)
	AddLine(ctx context.Context, facilityID, billID string, l Line) (Bill, error)
	RemoveLine(ctx context.Context, facilityID, billID, lineID string, removable func(Line) bool) (Bill, error)
	// Pay locks the bill, lets decide build the payment from the bill as it is now, and stores it with the status change.
	Pay(ctx context.Context, facilityID, billID, key string, decide func(Bill) (Payment, error)) (Bill, error)
}

// Visit is what billing needs to know of a visit.
type Visit struct {
	ID, PatientID, DoctorUserID, DoctorName, Date, Status, VisitType, Kind string
}

// Visits is the port to the appointments module.
type Visits interface {
	Visit(ctx context.Context, facilityID, visitID string) (Visit, error)
	// VisitIDsOn lists the visits of a day that are past booked (the ones that should have a bill).
	VisitIDsOn(ctx context.Context, facilityID, date string) ([]string, error)
}

// PatientFacts are the patient snapshot of a bill.
type PatientFacts struct {
	Name      string
	BirthDate time.Time
	BPJS      bool
}

// Patients is the port to the patients module.
type Patients interface {
	Patient(ctx context.Context, who authctx.Principal, patientID string) (PatientFacts, error)
}

// Fees is the port to the doctor's fee list.
type Fees interface {
	ConsultationFee(ctx context.Context, who authctx.Principal, doctorUserID, visitType string) (int64, error)
}

// Diagnosis is one diagnosis of a visit.
type Diagnosis struct {
	Code, Title string
	Primary     bool
}

// Diagnoses is the port to the records module.
type Diagnoses interface {
	VisitDiagnoses(ctx context.Context, facilityID, patientID, visitID string) ([]Diagnosis, error)
}

// FacilityInfo is the header of a receipt.
type FacilityInfo struct{ Name, Address, Phone string }

// Facility is the port to the facilities module.
type Facility interface {
	Info(ctx context.Context, who authctx.Principal) (FacilityInfo, error)
	// PharmacyBilling returns "separate" or "combined".
	PharmacyBilling(ctx context.Context, who authctx.Principal) (string, error)
}

// Roles.
const (
	RoleAdmin   = "admin"
	RoleStaff   = "staff"
	RoleFinance = "finance"
	RoleDoctor  = "doctor"
)
