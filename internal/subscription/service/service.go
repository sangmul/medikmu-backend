// Package service implements the licence billing use cases (#41). Admins manage the subscription and its invoices; other members
// get a short read-only view. Prices come from the server catalogue; the client never sends an amount.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/subscription/domain"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Service holds the use cases.
type Service struct {
	store      domain.Store
	facilities domain.Facilities
	gateway    domain.Gateway
	audit      audit.Recorder
	now        func() time.Time
	loc        *time.Location
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds a Service. gateway may be nil: payments then answer 502 gateway_unavailable.
func New(store domain.Store, facilities domain.Facilities, gw domain.Gateway, rec audit.Recorder, opts ...Option) *Service {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	s := &Service{store: store, facilities: facilities, gateway: gw, audit: rec, now: time.Now, loc: loc}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Gateway returns the configured gateway (nil when none).
func (s *Service) Gateway() domain.Gateway { return s.gateway }

func isAdmin(a authctx.Principal) bool { return a.HasFacility() && a.Role == "admin" }

func (s *Service) today() string { return s.now().In(s.loc).Format(domain.DateLayout) }

func (s *Service) rec(ctx context.Context, a authctx.Principal, action, resource, id string, meta map[string]any) error {
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: action, Resource: resource, ResourceID: id, Metadata: meta}); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

// ensure creates the subscription and the licence invoice on first use: the trial starts on the day the facility was created.
func (s *Service) ensure(ctx context.Context, facilityID string) (domain.Subscription, error) {
	f, err := s.facilities.Facts(ctx, facilityID)
	if err != nil {
		return domain.Subscription{}, err
	}
	kind := domain.LicenceKindOf(f.Kind, f.ClinicClass)
	lic := domain.Licences[kind]
	started := f.CreatedAt.In(s.loc).Format(domain.DateLayout)
	return s.store.Ensure(ctx, facilityID,
		domain.Subscription{TrialStartedOn: started, LicenceKind: kind},
		domain.Invoice{Item: "Licence: " + lic.Name + " (one-time)", Amount: lic.Price, IssuedOn: started})
}

// Trial is the trial state at a day.
type Trial struct {
	State     string // licensed | trial | ended
	DaysLeft  int
	EndsOn    string
	StartedOn string
}

// TrialOf computes the trial: 30 days from the start day, counted in Asia/Jakarta days.
func TrialOf(sub domain.Subscription, today string) Trial {
	if sub.LicencePaidOn != "" {
		return Trial{State: "licensed"}
	}
	start, _ := time.Parse(domain.DateLayout, sub.TrialStartedOn)
	now, _ := time.Parse(domain.DateLayout, today)
	end := start.AddDate(0, 0, domain.TrialDays)
	t := Trial{State: "trial", EndsOn: end.Format(domain.DateLayout), StartedOn: sub.TrialStartedOn}
	if now.After(end) {
		t.State = "ended"
		return t
	}
	t.DaysLeft = int(end.Sub(now).Hours() / 24)
	return t
}

// View is GET /subscription.
type View struct {
	Subscription domain.Subscription
	Licence      domain.Licence
	Trial        Trial
	Today        string
	Invoices     []domain.Invoice
	Covered      bool // a non-admin member: the facility holds the licence
}

// Get returns the subscription. Admins get invoices; other members get only the licence name and the trial.
func (s *Service) Get(ctx context.Context, a authctx.Principal) (View, error) {
	if !a.HasFacility() {
		return View{}, domain.ErrForbidden
	}
	sub, err := s.ensure(ctx, a.FacilityID)
	if err != nil {
		return View{}, err
	}
	v := View{Subscription: sub, Licence: domain.Licences[sub.LicenceKind], Trial: TrialOf(sub, s.today()), Today: s.today(), Covered: !isAdmin(a)}
	if isAdmin(a) {
		v.Invoices, _, err = s.store.Invoices(ctx, a.FacilityID, "", domain.MaxLimit, "")
		if err != nil {
			return View{}, err
		}
	}
	return v, nil
}

// OrderSupport issues a support invoice for one year.
func (s *Service) OrderSupport(ctx context.Context, a authctx.Principal, supportID string) (domain.Invoice, error) {
	if !isAdmin(a) {
		return domain.Invoice{}, domain.ErrForbidden
	}
	plan, ok := domain.SupportPlanByID(supportID)
	if !ok {
		return domain.Invoice{}, &domain.ValidationError{Fields: map[string]string{"support_id": "must be priority or pro"}}
	}
	if _, err := s.ensure(ctx, a.FacilityID); err != nil {
		return domain.Invoice{}, err
	}
	inv, err := s.store.OrderSupport(ctx, a.FacilityID, plan, s.today())
	if err != nil {
		return domain.Invoice{}, err
	}
	if err := s.rec(ctx, a, "subscription.support_order", "invoice", inv.ID, map[string]any{"support_id": plan.ID, "amount": inv.Amount}); err != nil {
		return domain.Invoice{}, err
	}
	return inv, nil
}

// Page is a page of invoices.
type Page struct {
	Invoices []domain.Invoice
	Next     string
}

// Invoices lists the facility's invoices (admin).
func (s *Service) Invoices(ctx context.Context, a authctx.Principal, status string, limit int, cursor string) (Page, error) {
	if !isAdmin(a) {
		return Page{}, domain.ErrForbidden
	}
	f := map[string]string{}
	if status != "" && status != domain.InvoiceUnpaid && status != domain.InvoicePaid {
		f["status"] = "must be unpaid or paid"
	}
	if limit < 0 || limit > domain.MaxLimit {
		f["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxLimit)
	}
	if len(f) > 0 {
		return Page{}, &domain.ValidationError{Fields: f}
	}
	if _, err := s.ensure(ctx, a.FacilityID); err != nil {
		return Page{}, err
	}
	rows, next, err := s.store.Invoices(ctx, a.FacilityID, status, limit, cursor)
	if errors.Is(err, domain.ErrInvalidCursor) {
		return Page{}, &domain.ValidationError{Fields: map[string]string{"cursor": "invalid"}}
	}
	return Page{Invoices: rows, Next: next}, err
}

// Invoice returns one invoice with its latest payment (admin).
func (s *Service) Invoice(ctx context.Context, a authctx.Principal, id string) (domain.Invoice, error) {
	if !isAdmin(a) {
		return domain.Invoice{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return domain.Invoice{}, domain.ErrInvoiceNotFound
	}
	return s.store.Invoice(ctx, a.FacilityID, id)
}

// Pay starts (or reuses) a payment of an unpaid invoice. reused is true when a live pending payment of the same method exists.
func (s *Service) Pay(ctx context.Context, a authctx.Principal, invoiceID, method string) (domain.Payment, bool, error) {
	if !isAdmin(a) {
		return domain.Payment{}, false, domain.ErrForbidden
	}
	if method != domain.MethodVA && method != domain.MethodQRIS {
		return domain.Payment{}, false, &domain.ValidationError{Fields: map[string]string{"method": "must be bca_va or qris"}}
	}
	if !uuidRe.MatchString(invoiceID) {
		return domain.Payment{}, false, domain.ErrInvoiceNotFound
	}
	if s.gateway == nil {
		return domain.Payment{}, false, domain.ErrGatewayUnavailable
	}
	now := s.now().UTC()
	p, reused, err := s.store.CreatePayment(ctx, a.FacilityID, invoiceID, method, now, func(p domain.Payment) (domain.Payment, error) {
		p.Provider = s.gateway.Name()
		var err error
		if method == domain.MethodVA {
			p.ExpiresAt = now.Add(domain.VAExpiry)
			p.VANumber, p.ProviderRef, err = s.gateway.CreateVA(ctx, p.ID, p.Amount, p.ExpiresAt)
		} else {
			p.ExpiresAt = now.Add(domain.QRISExpiry)
			p.QRString, p.ProviderRef, err = s.gateway.CreateQRIS(ctx, p.ID, p.Amount, p.ExpiresAt)
		}
		if err != nil {
			slog.Error("payment gateway failed", "invoice_id", invoiceID, "error", err)
			return domain.Payment{}, domain.ErrGatewayUnavailable
		}
		return p, nil
	})
	if err != nil {
		return domain.Payment{}, false, err
	}
	if !reused {
		if err := s.rec(ctx, a, "subscription.payment.create", "invoice_payment", p.ID, map[string]any{"invoice_id": p.InvoiceID, "method": p.Method, "amount": p.Amount}); err != nil {
			return domain.Payment{}, false, err
		}
	}
	return p, reused, nil
}

// Payment returns a payment with its current status (admin). The web polls this.
func (s *Service) Payment(ctx context.Context, a authctx.Principal, id string) (domain.Payment, error) {
	if !isAdmin(a) {
		return domain.Payment{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return domain.Payment{}, domain.ErrPaymentNotFound
	}
	return s.store.Payment(ctx, a.FacilityID, id, s.now().UTC())
}

// Webhook handles a provider callback. The signature is verified first; an unknown payment is answered as handled (the provider must
// not retry) and only its id is logged. A mismatching amount never marks anything paid.
func (s *Service) Webhook(ctx context.Context, provider string, header map[string]string, body []byte) error {
	if s.gateway == nil || provider != s.gateway.Name() {
		return domain.ErrInvalidSignature
	}
	st, err := s.gateway.VerifyWebhook(header, body)
	if err != nil {
		return err
	}
	if st.Status == domain.WebhookIgnored || !uuidRe.MatchString(st.PaymentID) {
		return nil
	}
	res, err := s.store.Settle(ctx, st, s.today(), s.now().UTC())
	if err != nil {
		return err
	}
	switch {
	case !res.Found:
		slog.Warn("webhook for an unknown payment", "payment_id", st.PaymentID)
	case res.Flag != "":
		slog.Error("payment needs attention", "payment_id", st.PaymentID, "flag", res.Flag)
		return s.audit.Record(ctx, audit.Entry{FacilityID: res.FacilityID, ActorRole: "system", Action: "subscription.payment.flagged", Resource: "invoice_payment", ResourceID: st.PaymentID, Metadata: map[string]any{"flag": res.Flag}})
	case res.Paid:
		return s.audit.Record(ctx, audit.Entry{FacilityID: res.FacilityID, ActorRole: "system", Action: "subscription.invoice.paid", Resource: "invoice", ResourceID: res.InvoiceID, Metadata: map[string]any{"payment_id": st.PaymentID}})
	}
	return nil
}
