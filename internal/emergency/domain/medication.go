package domain

import (
	"context"
	"errors"
	"time"
)

// ER medication from the clinic's own pharmacy stock and ER charges on the case's bill (#71). The stock belongs to the pharmacy module and
// the bill to billing: this module keeps what was given to which case and calls them through the ports below.

// Roles that join the ER only through stock or the bill.
const (
	RolePharmacist = "pharmacist"
	RoleFinance    = "finance"
)

// Limits.
const (
	MaxMedQty      = 999
	MaxChargeQty   = 99
	MaxChargeLabel = 100
	MaxNote        = 200
	// VoidWindow is how long a nurse may void a medicine she gave herself.
	VoidWindow = 15 * time.Minute
)

// Errors of this part of the module.
var (
	ErrUnavailable        = errors.New("emergency: billing or pharmacy not connected")
	ErrNoClinicPharmacy   = errors.New("emergency: no clinic pharmacy")
	ErrProductNotFound    = errors.New("emergency: product not found")
	ErrWitnessRequired    = errors.New("emergency: controlled drug needs a witness")
	ErrWitnessSame        = errors.New("emergency: witness is the giver")
	ErrWitnessInvalid     = errors.New("emergency: witness invalid")
	ErrNoPrice            = errors.New("emergency: product has no price")
	ErrBillClosed         = errors.New("emergency: bill closed")
	ErrBillPaid           = errors.New("emergency: line is on a paid bill")
	ErrMedicationNotFound = errors.New("emergency: medication not found")
	ErrAlreadyVoided      = errors.New("emergency: medication already voided")
	ErrVoidWindow         = errors.New("emergency: void window passed")
)

// StockError is a shortage: Have is what could be served (expired and held batches do not count).
type StockError struct {
	Have int
	Unit string
}

func (e *StockError) Error() string { return "emergency: insufficient stock" }

// Person is a facility member shown as who did it.
type Person struct{ UserID, FullName string }

// Allocation is the part of a medicine taken from one batch.
type Allocation struct {
	BatchID, BatchNo, Expiry string
	Qty                      int
	UnitCost                 *int64
}

// Voided says a medicine was cancelled.
type Voided struct {
	At         time.Time
	By, Reason string
}

// Medication is a medicine given to a case.
type Medication struct {
	ID, CaseID           string
	ProductID            string
	Name, Strength, Unit string
	Qty                  int
	UnitPrice            int64
	Allocations          []Allocation
	At                   time.Time
	By                   Person
	Witness              *Person
	Note, BillLineID     string
	Voided               *Voided
}

// NewMedication is what the store writes in the transaction of giving.
type NewMedication struct {
	ProductID            string
	Name, Strength, Unit string
	Qty                  int
	UnitPrice            int64
	Allocations          []Allocation
	At                   time.Time
	By                   Person
	Witness              *Person
	Note                 string
}

// CaseLock is a case row held FOR UPDATE.
type CaseLock struct {
	ID, Number               string
	Status                   string
	SeenAt                   *time.Time
	PatientID, Name, Age     string
	AttendedByID, AttendedBy string
}

// MedTx is the case and its medicines inside one transaction. The context passed to the callback carries the transaction (db.WithTx), so
// the pharmacy, billing and audit calls made with it join it and commit or roll back together.
type MedTx interface {
	Case() CaseLock
	Insert(ctx context.Context, m NewMedication) (Medication, error)
	SetBillLine(ctx context.Context, medicationID, lineID string) error
	// Lock returns a medicine of the case, locked; ErrMedicationNotFound for another case's or facility's id.
	Lock(ctx context.Context, medicationID string) (Medication, error)
	MarkVoided(ctx context.Context, medicationID string, v Voided) error
	AddNote(ctx context.Context, n Note) error
}

// MedStore persists medicines. Every method filters by facility.
type MedStore interface {
	// InTx locks the case row first (so give, void and charge of one case run one at a time), then runs fn in the transaction.
	InTx(ctx context.Context, facilityID, caseID string, fn func(ctx context.Context, tx MedTx) error) error
	ListMedications(ctx context.Context, facilityID, caseID string, includeVoided bool) ([]Medication, error)
	GetMedication(ctx context.Context, facilityID, caseID, medicationID string) (Medication, error)
	// Billing returns what opening the case's bill needs: the id of the doctor who took the patient in (empty before that).
	AttendedByID(ctx context.Context, facilityID, caseID string) (string, error)
}

// Product is an active product of the clinic pharmacy.
type Product struct {
	ID, Name, Strength, Unit string
	Price                    int64
	Controlled               bool
}

// StockRow is a line of the emergency drug board.
type StockRow struct {
	Product
	Qty           int
	Status        string
	MinStock      int
	NearestExpiry string
	ExpiringSoon  bool
	ExpiredQty    int
}

// StockUse is a quantity to take from stock.
type StockUse struct {
	ProductID, Name, Unit string
	Qty                   int
	Ref, Reason           string
	WitnessID             string // controlled products only
}

// StockReturn puts a voided use back.
type StockReturn struct {
	Ref, Reason, WitnessID string
	Items                  []Allocation
}

// Pharmacy is the port to the pharmacy module (the clinic's in-house stock).
type Pharmacy interface {
	// Enabled reports the facility has an in-house pharmacy (a clinic or hospital, never a solo doctor or a standalone pharmacy).
	Enabled(ctx context.Context, facilityID string) (bool, error)
	// Product returns an active product, ErrProductNotFound otherwise.
	Product(ctx context.Context, facilityID, productID string) (Product, error)
	// CheckWitness: ErrWitnessInvalid unless the witness is another pharmacist, nurse or doctor of the facility.
	CheckWitness(ctx context.Context, facilityID, giverID, witnessID string) error
	// Use takes the stock FEFO (a *StockError on a shortage). It joins the transaction in ctx.
	Use(ctx context.Context, facilityID, userID string, u StockUse) ([]Allocation, error)
	// Return puts the allocations back on the batches they came from. It joins the transaction in ctx.
	Return(ctx context.Context, facilityID, userID string, r StockReturn) error
	Stock(ctx context.Context, facilityID string) ([]StockRow, error)
}

// Actor is who acts, as the adapters need it for audit.
type Actor struct{ UserID, FacilityID, Role string }

// BillLine is a line of the case's bill; SourceID is the medicine id for a medicine line.
type BillLine struct {
	ID, Kind, Label, Ref, SourceID string
	Amount                         int64
	Covered                        bool
}

// BillInfo is the case's bill.
type BillInfo struct {
	ID, Number, Status      string
	BPJS                    bool
	Total, Covered, Payable int64
	Lines                   []BillLine
}

// BillCase is what billing needs to open the case's bill.
type BillCase struct {
	ID, Number, PatientID, Name, Age string
	DoctorID, DoctorName             string
	ArrivedAt                        time.Time
	BPJS                             bool
}

// ChargeLine is one charge; SourceID makes a repeat add nothing (a medicine line), empty for a manual charge.
type ChargeLine struct {
	Kind, Label, Ref, SourceID string
	Amount                     int64
}

// Billing is the port to the billing module: the bill of a case is a bill of type er_case, opened by the first charge and paid at the
// cashier like any other bill.
type Billing interface {
	// Covered reports whether the patient pays through BPJS (false for an unregistered patient). Not for use inside a transaction.
	Covered(ctx context.Context, a Actor, patientID string) (bool, error)
	// Bill returns the case's bill (ok false when none was opened).
	Bill(ctx context.Context, facilityID, caseID string) (BillInfo, bool, error)
	// Charge opens the bill when needed and adds the line. ErrBillClosed when the bill is paid. It joins the transaction in ctx.
	Charge(ctx context.Context, a Actor, c BillCase, l ChargeLine) (BillInfo, error)
	// RemoveLine removes a line the module added; ErrBillPaid when the bill is paid. It joins the transaction in ctx.
	RemoveLine(ctx context.Context, a Actor, billID, lineID, sourceID string) error
}

// ErService is an ER service of the tariff list.
type ErService struct {
	Code, Label string
	Amount      int64
	Kind        string
	PerHour     bool
}

// Services are the starting prices of the ER services (the cashier can change an amount on the line).
var Services = []ErService{
	{"assessment", "Emergency assessment and triage", 150000, "consultation", false},
	{"obs_bed_hour", "Observation bed, per hour", 75000, "other", true},
	{"oxygen_hour", "Oxygen, per hour", 60000, "other", true},
	{"wound_care", "Wound care or suturing", 200000, "other", false},
	{"injection_iv", "Injection or IV line", 50000, "other", false},
	{"nebulizer", "Nebulizer", 80000, "other", false},
	{"ecg", "ECG", 100000, "lab", false},
	{"ambulance", "Ambulance transfer", 350000, "other", false},
}

// ObservedHours is the suggested quantity of a per-hour service: whole hours under observation, a started hour counting as an hour, at
// least 1. A case never observed is 1. A closed case counts until it closed.
func ObservedHours(c Case, now time.Time) int {
	if c.ObsStartedAt == nil {
		return 1
	}
	end := now
	if c.ClosedAt != nil {
		end = *c.ClosedAt
	}
	d := end.Sub(*c.ObsStartedAt)
	if d <= 0 {
		return 1
	}
	h := int(d / time.Hour)
	if d%time.Hour > 0 {
		h++
	}
	return max(h, 1)
}

// ValidChargeKind reports whether k may be charged by hand.
func ValidChargeKind(k string) bool { return k == "consultation" || k == "lab" || k == "other" }
