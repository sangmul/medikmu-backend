// Package domain holds Medikmu's own licence billing (#41): the 30-day trial, the one-time licence, yearly support and the invoices
// paid through a payment gateway. Amounts are integer rupiah. This is not the clinic's patient billing (internal/billing).
package domain

import (
	"context"
	"errors"
	"time"
)

// Errors. Handlers map them to HTTP statuses.
var (
	ErrForbidden          = errors.New("forbidden")
	ErrInvoiceNotFound    = errors.New("invoice not found")
	ErrPaymentNotFound    = errors.New("payment not found")
	ErrInvoicePaid        = errors.New("invoice already paid")
	ErrLicenceUnpaid      = errors.New("licence unpaid")
	ErrSupportInvoiceOpen = errors.New("support invoice open")
	ErrGatewayUnavailable = errors.New("gateway unavailable")
	ErrInvalidSignature   = errors.New("invalid signature")
	ErrInvalidCursor      = errors.New("invalid cursor")
)

// ValidationError lists invalid fields.
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Licence kinds and the one-time price of each (rupiah).
const (
	KindDoctor   = "doctor"
	KindBersama  = "bersama"
	KindPratama  = "pratama"
	KindUtama    = "utama"
	KindPharmacy = "pharmacy"
	KindHospital = "hospital"
)

// Licence is a licence on sale.
type Licence struct {
	Kind  string
	Name  string
	Price int64
}

// Licences is the server's catalogue.
var Licences = map[string]Licence{
	KindDoctor:   {KindDoctor, "Praktik Dokter", 2_000_000},
	KindBersama:  {KindBersama, "Praktik Bersama", 3_000_000},
	KindPratama:  {KindPratama, "Klinik Pratama", 4_000_000},
	KindUtama:    {KindUtama, "Klinik Utama", 5_000_000},
	KindPharmacy: {KindPharmacy, "Apotek", 3_000_000},
	KindHospital: {KindHospital, "Rumah Sakit", 8_000_000},
}

// SupportPlan is a yearly support plan.
type SupportPlan struct {
	ID     string
	Name   string
	Yearly int64
}

// SupportPlans is the server's support catalogue.
var SupportPlans = []SupportPlan{
	{"priority", "Priority Support", 1_500_000},
	{"pro", "Priority Support Pro", 2_400_000},
}

// SupportPlanByID returns a plan.
func SupportPlanByID(id string) (SupportPlan, bool) {
	for _, p := range SupportPlans {
		if p.ID == id {
			return p, true
		}
	}
	return SupportPlan{}, false
}

// LicenceKindOf derives the licence from the facility kind and clinic class (a clinic without a class is a Klinik Pratama).
func LicenceKindOf(facilityKind, clinicClass string) string {
	switch facilityKind {
	case "solo_doctor":
		return KindDoctor
	case "hospital":
		return KindHospital
	case "pharmacy":
		return KindPharmacy
	}
	switch clinicClass {
	case "utama":
		return KindUtama
	case "bersama":
		return KindBersama
	}
	return KindPratama
}

// TrialDays is the free trial.
const TrialDays = 30

// Invoice kinds, statuses, payment methods and statuses.
const (
	InvoiceLicence = "licence"
	InvoiceSupport = "support"

	InvoiceUnpaid = "unpaid"
	InvoicePaid   = "paid"

	MethodVA   = "bca_va"
	MethodQRIS = "qris"

	PayPending = "pending"
	PayPaid    = "paid"
	PayExpired = "expired"
	PayFailed  = "failed"

	FlagAmountMismatch = "amount_mismatch"
	FlagDuplicate      = "duplicate_settlement"

	VAExpiry   = 24 * time.Hour
	QRISExpiry = 30 * time.Minute

	DefaultLimit = 20
	MaxLimit     = 100
	DateLayout   = "2006-01-02"
)

// Subscription is the facility's licence state.
type Subscription struct {
	FacilityID     string
	TrialStartedOn string
	LicenceKind    string
	LicencePaidOn  string
	SupportID      string
	SupportUntil   string
}

// Invoice is an invoice of Medikmu to the facility.
type Invoice struct {
	ID         string
	FacilityID string
	Number     string
	Kind       string
	SupportID  string
	Item       string
	Amount     int64
	Status     string
	IssuedOn   string
	PaidOn     string
	Payment    *Payment // latest payment, set on the detail read
}

// Payment is one attempt to pay an invoice.
type Payment struct {
	ID          string
	InvoiceID   string
	FacilityID  string
	Provider    string
	ProviderRef string
	Method      string
	Amount      int64
	Status      string
	Flag        string
	VANumber    string
	QRString    string
	CreatedAt   time.Time
	ExpiresAt   time.Time
	SettledAt   *time.Time
}

// Settlement is what a verified webhook says.
type Settlement struct {
	PaymentID string
	Status    string // settlement | expire | failure
	Amount    int64
	TxID      string
	Raw       map[string]any // the callback without its signature
}

// Webhook statuses after the gateway adapter normalised them.
const (
	WebhookSettled = "settlement"
	WebhookExpired = "expire"
	WebhookFailed  = "failure"
	WebhookIgnored = "ignore"
)

// Gateway creates payment instructions and verifies callbacks. A real provider (Midtrans, Xendit, DOKU) implements it.
type Gateway interface {
	Name() string
	CreateVA(ctx context.Context, paymentID string, amount int64, expires time.Time) (vaNumber string, providerRef string, err error)
	CreateQRIS(ctx context.Context, paymentID string, amount int64, expires time.Time) (qrString string, providerRef string, err error)
	// VerifyWebhook checks the signature of the raw body and header and returns the settlement. ErrInvalidSignature when it fails.
	VerifyWebhook(header map[string]string, body []byte) (Settlement, error)
}

// Facts is what the licence needs to know about a facility.
type Facts struct {
	Kind, ClinicClass string
	CreatedAt         time.Time
}

// Facilities is the port to the facilities module.
type Facilities interface {
	Facts(ctx context.Context, facilityID string) (Facts, error)
}

// Store persists subscriptions. Every method filters by facility except Settle, which is reached from the provider's callback
// by payment id and then works on that payment's facility only.
type Store interface {
	// Ensure creates the subscription and its licence invoice once (idempotent) and returns the subscription.
	Ensure(ctx context.Context, facilityID string, s Subscription, licence Invoice) (Subscription, error)
	Invoices(ctx context.Context, facilityID, status string, limit int, cursor string) ([]Invoice, string, error)
	Invoice(ctx context.Context, facilityID, id string) (Invoice, error)
	// OrderSupport adds an unpaid support invoice unless one is open or the licence is unpaid.
	OrderSupport(ctx context.Context, facilityID string, plan SupportPlan, issuedOn string) (Invoice, error)
	// CreatePayment locks the invoice, expires other pending payments of another method and reuses a live pending one of the same
	// method. build creates the payment's instructions; reused reports a reuse.
	CreatePayment(ctx context.Context, facilityID, invoiceID, method string, now time.Time, build func(Payment) (Payment, error)) (p Payment, reused bool, err error)
	Payment(ctx context.Context, facilityID, id string, now time.Time) (Payment, error)
	// Settle applies a verified callback. found is false for an unknown payment.
	Settle(ctx context.Context, s Settlement, today string, now time.Time) (SettleResult, error)
}

// SettleResult says what a callback did.
type SettleResult struct {
	Found      bool
	FacilityID string
	InvoiceID  string
	Paid       bool // this callback marked the invoice paid
	Flag       string
}
