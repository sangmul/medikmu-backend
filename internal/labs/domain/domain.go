// Package domain holds the labs module's types, errors and ports: the test catalog, lab orders and results of a facility.
// Phase 2 #20 adds the catalog, outside-lab suggestions and orders (one result row per ordered test); #21 adds results
// and review (results.go); the patient-app reads (#30) extend this module by adding files next to these and methods to the
// service, reusing Visits, Patients and the audit conventions below. No HTTP or SQL here.
package domain

import (
	"context"
	"errors"
	"time"
)

// Roles are the strings carried in the access token. Kept local so this module does not import auth.
const (
	roleAdmin  = "admin"
	roleDoctor = "doctor"
	roleNurse  = "nurse"
	roleStaff  = "staff"
)

// Role rules.

// CanReadCatalog reports whether a role may read the catalog and the outside-lab suggestions (any staff role).
func CanReadCatalog(role string) bool {
	return role == roleAdmin || role == roleDoctor || role == roleNurse || role == roleStaff
}

// CanAddDestination reports whether a role may add an outside lab to the facility's suggestions.
func CanAddDestination(role string) bool { return role == roleAdmin }

// CanOrder reports whether a role may order tests: doctors only (no standing orders for nurses).
func CanOrder(role string) bool { return role == roleDoctor }

// CanListOrders reports whether a role may list orders (a doctor sees the whole facility).
func CanListOrders(role string) bool {
	return role == roleDoctor || role == roleNurse || role == roleAdmin
}

// CanReadOrder reports whether a role may read one order: staff too, to print the requisition (no result values).
func CanReadOrder(role string) bool { return CanReadCatalog(role) }

// CanCancelOrder reports whether a role may cancel an order: the admin, and a doctor for the doctor's own orders.
func CanCancelOrder(role string) bool { return role == roleDoctor || role == roleAdmin }

// OwnOrdersOnly reports whether the role only cancels orders it placed.
func OwnOrdersOnly(role string) bool { return role == roleDoctor }

// Values.
const (
	PriorityRoutine = "routine"
	PriorityUrgent  = "urgent"

	DestInternal = "internal"
	DestExternal = "external"

	OrderOpen      = "open"
	OrderCompleted = "completed"
	OrderCancelled = "cancelled"

	ItemWaitingForSample = "waiting_for_sample"
	ItemSentExternal     = "sent_external"
	ItemResulted         = "resulted"
	ItemCancelled        = "cancelled"

	// WarnVisitNotInRoom is returned with an order whose wait_for_visit request could not be honoured.
	WarnVisitNotInRoom = "visit_not_in_room"

	// QuickTATMinutes is the turnaround at or under which a test is worth waiting for in the same visit.
	QuickTATMinutes = 60

	// ScopeGlobal and ScopeFacility are the scopes of a lab destination.
	ScopeGlobal   = "global"
	ScopeFacility = "facility"
)

// Limits.
const (
	MaxTests             = 20
	MaxExternalLabRunes  = 80
	MaxReasonRunes       = 500
	MaxCancelReasonRunes = 200
	MaxDestinationRunes  = 80
	MaxQueryRunes        = 100
	DefaultCatalogLimit  = 100
	MaxCatalogLimit      = 500
	DefaultOrderLimit    = 20
	MaxOrderLimit        = 100
)

// Priorities, Destinations and OrderStatuses are the accepted values of the matching fields.
var (
	Priorities    = []string{PriorityRoutine, PriorityUrgent}
	Destinations  = []string{DestInternal, DestExternal}
	OrderStatuses = []string{OrderOpen, OrderCompleted, OrderCancelled}
)

// Sentinel errors. A row of another facility is indistinguishable from a missing one (ErrNotFound).
var (
	ErrNotFound        = errors.New("not found")
	ErrForbidden       = errors.New("forbidden")
	ErrVisitClosed     = errors.New("visit is closed")
	ErrOrderHasResults = errors.New("order has results")
	ErrNameTaken       = errors.New("destination name taken")
	ErrNotInRoom       = errors.New("visit is not in the room")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Person is a user shown by name.
type Person struct {
	ID       string
	FullName string
}

// Analyte is one number a test asks for, with its adult reference range.
type Analyte struct {
	Code    string
	Name    string
	Unit    string
	RefLow  float64
	RefHigh float64
}

// Test is a catalog entry with the facility's effective price.
type Test struct {
	Code            string
	Name            string
	Label           string // optional long display name
	Sample          string // blood | urine | stool | other
	Tube            string
	TATMinutes      int
	FastingRequired bool
	BPJSCovered     bool
	PriceIDR        int64
	Analytes        []Analyte // empty: read by eye
}

// Destination is a suggestion for the "outside lab" select.
type Destination struct {
	ID    string
	Name  string
	Scope string
}

// GlobalDestinations are the outside labs every facility is offered.
func GlobalDestinations() []Destination {
	return []Destination{
		{ID: "global:prodia", Name: "Prodia", Scope: ScopeGlobal},
		{ID: "global:pramita", Name: "Pramita", Scope: ScopeGlobal},
		{ID: "global:kimia-farma", Name: "Kimia Farma Lab", Scope: ScopeGlobal},
	}
}

// PatientRef is the patient shown on an order.
type PatientRef struct {
	ID       string
	FullName string
	MRN      string
}

// Item is one ordered test: one result row (the result itself is a Result).
type Item struct {
	ResultID    string
	TestCode    string
	TestName    string
	Accession   string
	Status      string
	BPJSCovered bool
	Fasting     bool
}

// Order is a lab order with one item per test.
type Order struct {
	ID              string
	OrderNumber     string
	Patient         PatientRef
	VisitID         string // empty when not tied to a visit
	OrderedBy       Person
	Priority        string
	Destination     string
	ExternalLabName string
	WaitForVisit    bool
	Reason          string
	Status          string
	OrderedAt       time.Time
	Items           []Item
}

// FastingRequired reports whether any ordered test needs the patient to fast.
func (o Order) FastingRequired() bool {
	for _, it := range o.Items {
		if it.Fasting {
			return true
		}
	}
	return false
}

// TestCodes lists the codes of the ordered tests.
func (o Order) TestCodes() []string {
	out := make([]string, 0, len(o.Items))
	for _, it := range o.Items {
		out = append(out, it.TestCode)
	}
	return out
}

// OrderInput is the request to order tests.
type OrderInput struct {
	PatientID       string
	VisitID         string
	Tests           []string
	Priority        string
	Destination     string
	ExternalLabName string
	WaitForVisit    bool
	Reason          string
}

// NewOrder is what the store inserts: the validated order with its resolved tests.
type NewOrder struct {
	PatientID       string
	VisitID         string
	OrderedBy       string
	Priority        string
	Destination     string
	ExternalLabName string
	WaitForVisit    bool
	Reason          string
	Tests           []Test
	// BPJSPatient is true for a BPJS patient: only then is a covered test billed to BPJS.
	BPJSPatient bool
	At          time.Time
}

// Cursor is a keyset position: orders are listed newest first by (At, ID).
type Cursor struct {
	At time.Time
	ID string
}

// OrderFilter selects orders. Empty fields do not filter. From and To are facility-local days (YYYY-MM-DD, To inclusive).
type OrderFilter struct {
	PatientID   string
	VisitID     string
	Status      string
	Destination string
	From, To    string
	Limit       int
	Cursor      *Cursor
}

// VisitCount counts the lab orders of a visit (cancelled orders do not count).
type VisitCount struct{ Pending, Total int }

// CatalogStore is the persistence of the global catalog and the facility's outside-lab suggestions.
type CatalogStore interface {
	// Catalog lists active tests enabled for the facility with their effective price, ordered by sort order. q searches
	// code, name and label.
	Catalog(ctx context.Context, facilityID, q string, limit int) ([]Test, error)
	// TestsByCode returns the active, enabled tests among codes (unknown codes are absent from the map).
	TestsByCode(ctx context.Context, facilityID string, codes []string) (map[string]Test, error)
	Destinations(ctx context.Context, facilityID string) ([]Destination, error)
	// AddDestination returns ErrNameTaken when the facility has one with that name (ignoring case).
	AddDestination(ctx context.Context, facilityID, actorID, name string, at time.Time) (Destination, error)
}

// OrderStore is the persistence of orders. Every method is scoped to the facility.
type OrderStore interface {
	// CreateOrder inserts the order, its items, and the order and accession numbers in one transaction. ErrNotFound when
	// the patient or visit does not belong to the facility.
	CreateOrder(ctx context.Context, facilityID string, in NewOrder) (Order, error)
	GetOrder(ctx context.Context, facilityID, id string) (Order, error)
	// ListOrders returns up to Limit+1 orders, newest first (the extra row tells the caller there is a next page).
	ListOrders(ctx context.Context, facilityID string, f OrderFilter) ([]Order, error)
	// CancelOrder cancels an open order and its items atomically. ErrOrderHasResults when any item has a result.
	// Cancelling an order that is already cancelled returns it unchanged with changed false.
	CancelOrder(ctx context.Context, facilityID, id, actorID string, at time.Time) (o Order, changed bool, err error)
	SetWaitForVisit(ctx context.Context, facilityID, id string, wait bool) error
	// HeldOrders counts the open orders that keep the visit at the lab.
	HeldOrders(ctx context.Context, facilityID, visitID string) (int, error)
	VisitCounts(ctx context.Context, facilityID string, visitIDs []string) (map[string]VisitCount, error)
	OrderIDsForVisit(ctx context.Context, facilityID, visitID string) ([]string, error)
}

// Store is everything the labs module persists. Later issues add their ports here.
type Store interface {
	CatalogStore
	OrderStore
	ResultStore
}

// VisitRef is what the labs module needs to know about a visit (an appointment of the appointments module).
type VisitRef struct {
	ID        string
	PatientID string // empty until the patient is registered at check-in
	DoctorID  string
	Status    string
}

// Closed reports whether the visit no longer accepts orders: finished, cancelled or a no-show.
func (v VisitRef) Closed() bool {
	return v.Status == "done" || v.Status == "cancelled" || v.Status == "no_show"
}

// Visits is the consumer-side port to the appointments module (an adapter in cmd/api). It returns ErrNotFound for a
// visit of another facility.
type Visits interface {
	Visit(ctx context.Context, facilityID, id string) (VisitRef, error)
	// Hold moves the visit in_room to at_lab on behalf of the ordering doctor. ErrNotInRoom when it is not in the room.
	Hold(ctx context.Context, facilityID, actorID, role, visitID string) error
	// Release moves the visit at_lab back to in_room. A visit that is no longer at the lab is not an error.
	Release(ctx context.Context, facilityID, actorID, role, visitID string) error
	// BackFromLab moves the visit at_lab to back_from_lab when the last held result is in. A visit that is no longer
	// at the lab is not an error.
	BackFromLab(ctx context.Context, facilityID, actorID, role, visitID string) error
}

// PatientProfile is the patient projection the labs module needs.
type PatientProfile struct {
	ID          string
	PaymentType string
}

// Patients is the consumer-side port to the patients module (an adapter in cmd/api). ErrNotFound for another facility.
type Patients interface {
	Profile(ctx context.Context, facilityID, id string) (PatientProfile, error)
}

// BillLine is one lab line added to the visit bill.
type BillLine struct {
	TestCode string
	Name     string
	PriceIDR int64
	// BPJSCovered is true when the test is covered and the patient is a BPJS patient.
	BPJSCovered bool
}

// Billing is the optional consumer-side port to the billing module. Only internal orders are billed: an outside lab
// bills the patient itself. Without a port nothing is billed.
type Billing interface {
	AddLabLines(ctx context.Context, facilityID, visitID, orderID string, lines []BillLine) error
	VoidLabLines(ctx context.Context, facilityID, orderID string) error
}

// Notifier is the optional port that tells lab staff about an urgent order (delivery is out of scope for #20).
type Notifier interface {
	UrgentOrder(ctx context.Context, facilityID, orderID string) error
	// AbnormalResult tells the ordering doctor that a result came in flagged abnormal (the doctor's `abnormalLabs`
	// preference is the notifications module's to honour).
	AbnormalResult(ctx context.Context, facilityID, doctorID, resultID string) error
}
