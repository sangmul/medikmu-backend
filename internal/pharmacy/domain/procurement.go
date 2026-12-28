package domain

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Procurement errors.
var (
	ErrPONotFound           = errors.New("purchase order not found")
	ErrControlledNotAllowed = errors.New("controlled product not allowed on a standard order")
	ErrLineProductUnknown   = errors.New("a line is not in the catalogue")
	ErrWhatsAppMissing      = errors.New("supplier whatsapp missing")
	ErrReplyLineNotOnOrder  = errors.New("reply line not on order")
	ErrReplyExceedsOrder    = errors.New("reply exceeds order")
	ErrPinNotSet            = errors.New("pin not set")
)

// PinInvalidError is a wrong PIN; TriesLeft counts down to the lockout.
type PinInvalidError struct{ TriesLeft int }

func (e *PinInvalidError) Error() string { return "pin invalid" }

// PinLockedError is a locked PIN.
type PinLockedError struct{ RetryAfter time.Duration }

func (e *PinLockedError) Error() string { return "pin locked" }

// PIN lockout policy.
const (
	PinMaxTries = 5
	PinLockFor  = 15 * time.Minute
)

// Order statuses and kinds.
const (
	POAwaiting = "awaiting"
	PODraft    = "draft"
	POSent     = "sent"
	POPartly   = "partly"
	POReceived = "received"
	POClosed   = "closed"

	KindStandard   = "standard"
	KindRep        = "rep"
	KindControlled = "controlled"
)

// Order actions of the state machine.
const (
	ActSend    = "send"    // draft -> sent
	ActConfirm = "confirm" // awaiting -> sent
	ActReject  = "reject"  // awaiting -> closed
	ActDelete  = "delete"  // draft -> (removed)
	ActClose   = "close"   // sent|partly -> closed
	ActReply   = "reply"   // sent only
	ActDecline = "decline" // sent -> closed
	ActEdit    = "edit"    // draft (standard) or awaiting (rep)
	ActReceive = "receive" // sent|partly -> partly|received (the goods receipt)
)

// Transition says which statuses an action may start from and which status it ends in ("" when the row is removed or the status is unchanged).
type Transition struct {
	From []string
	To   string
}

// Transitions is the order state machine, enforced by the store.
var Transitions = map[string]Transition{
	ActSend:    {From: []string{PODraft}, To: POSent},
	ActConfirm: {From: []string{POAwaiting}, To: POSent},
	ActReject:  {From: []string{POAwaiting}, To: POClosed},
	ActDelete:  {From: []string{PODraft}, To: ""},
	ActClose:   {From: []string{POSent, POPartly}, To: POClosed},
	ActReply:   {From: []string{POSent}, To: POSent},
	ActDecline: {From: []string{POSent}, To: POClosed},
	ActEdit:    {From: []string{PODraft, POAwaiting}, To: ""},
	ActReceive: {From: []string{POSent, POPartly}, To: POPartly},
}

// Allows reports whether the action may start from the status.
func (t Transition) Allows(status string) bool {
	for _, s := range t.From {
		if s == status {
			return true
		}
	}
	return false
}

// InvalidTransitionError is an action the status does not allow (409 invalid_status_transition).
type InvalidTransitionError struct{ From, To string }

func (e *InvalidTransitionError) Error() string {
	return fmt.Sprintf("invalid status transition %s -> %s", e.From, e.To)
}

// POLine is one ordered product.
type POLine struct {
	ProductID string
	Name      string
	Strength  string
	Unit      string
	Qty       int
	UnitCost  int64
	Received  int
	Note      string
}

// Rep is the sales rep behind a rep order.
type Rep struct {
	Name, Phone, Delivery, Note string
	TakenAt                     time.Time
}

// ReplyLine is what the supplier can supply for one ordered line.
type ReplyLine struct {
	ProductID string
	CanSupply int
	Price     *int64
	Note      string
}

// Reply is the supplier's answer as the pharmacist reviewed it.
type Reply struct {
	Lines        []ReplyLine
	DeliveryDate string
	DeliveryTime string
	Courier      string
	Text         string
	At           time.Time
	ByUserID     string // who recorded it; empty on replies stored before this was kept
	ByName       string
}

// PurchaseOrder is an order to a supplier.
type PurchaseOrder struct {
	ID            string
	Number        string
	SupplierID    string
	SupplierName  string
	SupplierWA    string
	Status        string
	Kind          string
	Lines         []POLine
	Discount      int64
	DiscountPct   float64
	DiscountAbove int64
	CreatedAt     time.Time
	SentAt        *time.Time
	Rep           *Rep
	Reply         *Reply
	ReplyKind     string
	Forms         []Form // controlled orders only
	Receipts      []POReceipt
	Problems      []POProblem
}

// POReceipt is one delivery booked against an order.
type POReceipt struct {
	ID           string
	At           time.Time
	DeliveryNote string
	ByUserID     string
	ByName       string
	WitnessID    string
	WitnessName  string
}

// POProblem is one reported delivery problem of an order.
type POProblem struct {
	ID        string
	At        time.Time
	Type      string
	ProductID string
	BatchID   string
	Qty       *int
	Choice    string
	Note      string
	CreditID  string
	ByUserID  string
	ByName    string
}

// Subtotal is the sum of qty * unit cost.
func (o PurchaseOrder) Subtotal() int64 {
	var n int64
	for _, l := range o.Lines {
		n += int64(l.Qty) * l.UnitCost
	}
	return n
}

// Total is the subtotal less the discount.
func (o PurchaseOrder) Total() int64 { return o.Subtotal() - o.Discount }

// DiscountFor is the supplier's agreed discount on a subtotal: round(subtotal*pct/100) when the subtotal is above the threshold, else 0.
func DiscountFor(subtotal int64, pct float64, above int64) int64 {
	if subtotal <= above || pct <= 0 {
		return 0
	}
	return int64(math.Round(float64(subtotal) * pct / 100))
}

// ReplyKindOf is `full` when every ordered line is covered by a reply line that can supply at least the ordered quantity, else `partial`.
func ReplyKindOf(lines []POLine, reply []ReplyLine) string {
	can := map[string]int{}
	for _, r := range reply {
		can[r.ProductID] = r.CanSupply
	}
	for _, l := range lines {
		if can[l.ProductID] < l.Qty {
			return "partial"
		}
	}
	return "full"
}

// FormatRupiah writes 374000 as "Rp 374.000".
func FormatRupiah(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-Rp " + b.String()
	}
	return "Rp " + b.String()
}

// ReorderLine is a suggested reorder.
type ReorderLine struct {
	ProductID    string
	Name         string
	Strength     string
	SellableQty  int
	MinStock     int
	OnOrder      int // open quantity on draft, sent and partly received orders
	OnOrderDraft int // the part of OnOrder that is still on a draft (not yet sent)
	SuggestedQty int
	UnitCost     int64
}

// ReorderGroup groups the lines of one supplier.
type ReorderGroup struct {
	SupplierID   string
	SupplierName string
	Lines        []ReorderLine
}

// Reorder is GET /pharmacy/reorder-suggestions.
type Reorder struct {
	Suggestions []ReorderGroup
	Unassigned  []string
}

// ReorderCandidate is one product under its minimum, as the store reads it.
type ReorderCandidate struct {
	ProductID, Name, Strength, SupplierID, SupplierName string
	Price                                               int64
	MinStock, Sellable, OnOrder, OnOrderDraft           int
	LatestCost                                          *int64
}

// SuggestReorder applies the reorder rule: suggested = min*2 - sellable - on_order, skipped when 0 or less; unit cost is the latest batch cost,
// else round(price*0.65); products without a supplier are listed by name. The candidates must be ordered by supplier name then product name.
func SuggestReorder(cands []ReorderCandidate) Reorder {
	out := Reorder{Suggestions: []ReorderGroup{}, Unassigned: []string{}}
	idx := map[string]int{}
	for _, c := range cands {
		if c.SupplierID == "" {
			out.Unassigned = append(out.Unassigned, c.Name)
			continue
		}
		qty := c.MinStock*2 - c.Sellable - c.OnOrder
		if qty <= 0 {
			continue
		}
		cost := int64(math.Round(float64(c.Price) * 0.65))
		if c.LatestCost != nil {
			cost = *c.LatestCost
		}
		i, ok := idx[c.SupplierID]
		if !ok {
			i = len(out.Suggestions)
			idx[c.SupplierID] = i
			out.Suggestions = append(out.Suggestions, ReorderGroup{SupplierID: c.SupplierID, SupplierName: c.SupplierName})
		}
		out.Suggestions[i].Lines = append(out.Suggestions[i].Lines, ReorderLine{ProductID: c.ProductID, Name: c.Name, Strength: c.Strength, SellableQty: c.Sellable, MinStock: c.MinStock,
			OnOrder: c.OnOrder, OnOrderDraft: c.OnOrderDraft, SuggestedQty: qty, UnitCost: cost})
	}
	return out
}

// POQuery selects a page of orders, newest first.
type POQuery struct {
	Statuses   []string
	SupplierID string
	From, To   *time.Time // created_at >= From and < To
	Q          string
	Limit      int
	Cursor     string // "created_at(RFC3339Nano)\x00id"
}

// LineInput is a line a client sends.
type LineInput struct {
	ProductID string
	Qty       int
	UnitCost  int64
}

// NewOrder is a new order with its first lines.
type NewOrder struct {
	SupplierID string
	Kind       string
	Status     string
	Lines      []LineInput
	Rep        *Rep
	FormYear   int // controlled orders: the year in the form numbers
}

// Change is the side effects of a status move, applied in the same transaction as the move.
type Change struct {
	SetSentAt bool
	SetClosed bool
	// NoteAll notes every line without a note, NoteOpen only lines with received < qty; both use Note.
	Note              string
	NoteAll, NoteOpen bool
}

// ProcurementStore persists orders and the pharmacist PIN.
type ProcurementStore interface {
	Reorder(ctx context.Context, facilityID, today string) ([]ReorderCandidate, error)
	ListOrders(ctx context.Context, facilityID string, q POQuery) ([]PurchaseOrder, error)
	GetOrder(ctx context.Context, facilityID, id string) (PurchaseOrder, error)
	// CreateOrder numbers the order from the per-facility counter and snapshots the supplier discount, in one transaction.
	CreateOrder(ctx context.Context, facilityID, userID string, o NewOrder) (PurchaseOrder, error)
	// ReplaceLines swaps the lines of a draft order, or of an awaiting rep order (and recomputes its discount).
	ReplaceLines(ctx context.Context, facilityID, id string, lines []LineInput) (PurchaseOrder, error)
	// Move applies an action of the state machine atomically; a status the action does not allow is an *InvalidTransitionError.
	Move(ctx context.Context, facilityID, id, action string, ch Change) (PurchaseOrder, error)
	// DeleteDraft removes a draft order.
	DeleteDraft(ctx context.Context, facilityID, id string) error
	SaveReply(ctx context.Context, facilityID, id string, r Reply, kind string) (PurchaseOrder, error)
	// LastPrices is the last known unit cost per product: the latest batch cost, else the latest line of another order.
	LastPrices(ctx context.Context, facilityID, excludeOrderID string, productIDs []string) (map[string]int64, error)
	// ProductGroups returns the group of each product.
	ProductGroups(ctx context.Context, facilityID string, productIDs []string) (map[string]string, error)
	// SupplierOwed is the unpaid supplier invoices of a supplier; OpenOrdersTotal is the total of its sent and partly received orders (excluding one).
	SupplierOwed(ctx context.Context, facilityID, supplierID string) (int64, error)
	OpenOrdersTotal(ctx context.Context, facilityID, supplierID, excludeOrderID string) (int64, error)

	PinHash(ctx context.Context, facilityID, userID string) (hash string, lockedUntil *time.Time, found bool, err error)
	SetPin(ctx context.Context, facilityID, userID, hash string) error
	// PinFailed records a wrong PIN and returns the tries left; when the limit is reached it locks until `until` and returns 0.
	PinFailed(ctx context.Context, facilityID, userID string, until time.Time) (triesLeft int, err error)
	PinOK(ctx context.Context, facilityID, userID string) error
}
