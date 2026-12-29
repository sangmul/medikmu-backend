// Package subscriptionhttp serves the licence billing endpoints and the payment gateway webhook.
package subscriptionhttp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	"github.com/sangmul/medikmu-backend/internal/subscription/domain"
	"github.com/sangmul/medikmu-backend/internal/subscription/service"
)

// Subscription is the subset of the service the HTTP layer needs.
type Subscription interface {
	Get(ctx context.Context, a authctx.Principal) (service.View, error)
	OrderSupport(ctx context.Context, a authctx.Principal, supportID string) (domain.Invoice, error)
	Invoices(ctx context.Context, a authctx.Principal, status string, limit int, cursor string) (service.Page, error)
	Invoice(ctx context.Context, a authctx.Principal, id string) (domain.Invoice, error)
	Pay(ctx context.Context, a authctx.Principal, invoiceID, method string) (domain.Payment, bool, error)
	Payment(ctx context.Context, a authctx.Principal, id string) (domain.Payment, error)
	Webhook(ctx context.Context, provider string, header map[string]string, body []byte) error
}

// SignatureHeader is the header a provider callback is signed in.
const SignatureHeader = "X-Signature"

const maxWebhookBody = 64 << 10

// Handler serves the endpoints.
type Handler struct {
	svc     Subscription
	verify  httpx.TokenVerifier
	idem    idempotency.Store
	limiter *httpx.Limiter
}

// Option customises a Handler.
type Option func(*Handler)

// WithIdempotency stores the Idempotency-Key of POST /subscription/invoices/{id}/payments.
func WithIdempotency(s idempotency.Store) Option { return func(h *Handler) { h.idem = s } }

// New returns a Handler.
func New(svc Subscription, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify, limiter: httpx.NewLimiter(600, 100)}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	idem := func(next http.Handler) http.Handler { return next }
	if h.idem != nil {
		idem = idempotency.Middleware(h.idem)
	}
	mux.Handle("GET /api/v1/subscription", auth(http.HandlerFunc(h.get)))
	mux.Handle("POST /api/v1/subscription/support-orders", auth(http.HandlerFunc(h.order)))
	mux.Handle("GET /api/v1/subscription/invoices", auth(http.HandlerFunc(h.list)))
	mux.Handle("GET /api/v1/subscription/invoices/{id}", auth(http.HandlerFunc(h.invoice)))
	mux.Handle("POST /api/v1/subscription/invoices/{id}/payments", auth(requireKey(idem(http.HandlerFunc(h.pay)))))
	mux.Handle("GET /api/v1/subscription/payments/{id}", auth(http.HandlerFunc(h.payment)))
	// Public: authenticated by the provider's signature, not a bearer token.
	mux.HandleFunc("POST /api/v1/webhooks/payments/{provider}", h.webhook)
}

func requireKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(idempotency.Header) == "" {
			httpx.Error(w, http.StatusBadRequest, "idempotency_key_missing", "Header Idempotency-Key wajib diisi.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func invoiceBody(i domain.Invoice) map[string]any {
	return map[string]any{"id": i.ID, "number": i.Number, "item": i.Item, "amount": i.Amount, "status": i.Status, "issued_on": i.IssuedOn, "paid_on": nilIfEmpty(i.PaidOn)}
}

func paymentBody(p domain.Payment) map[string]any {
	m := map[string]any{"id": p.ID, "invoice_id": p.InvoiceID, "method": p.Method, "amount": p.Amount, "status": p.Status,
		"created_at": p.CreatedAt.UTC().Format(time.RFC3339), "expires_at": p.ExpiresAt.UTC().Format(time.RFC3339),
		"va_number": nilIfEmpty(p.VANumber), "qr_string": nilIfEmpty(p.QRString)}
	if p.Status == domain.PayPending {
		m["flag"] = nilIfEmpty(p.Flag)
	}
	return m
}

func trialBody(t service.Trial) map[string]any {
	if t.State == "licensed" {
		return map[string]any{"state": "licensed"}
	}
	return map[string]any{"state": t.State, "days_left": t.DaysLeft, "ends_on": t.EndsOn, "started_on": t.StartedOn}
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	v, err := h.svc.Get(r.Context(), a)
	if err != nil {
		writeError(w, err)
		return
	}
	if v.Covered {
		respond(w, http.StatusOK, map[string]any{"covered_by_facility": true, "licence": map[string]any{"name": v.Licence.Name}, "trial": trialBody(v.Trial)})
		return
	}
	var support any
	if s := v.Subscription; s.SupportID != "" {
		plan, _ := domain.SupportPlanByID(s.SupportID)
		support = map[string]any{"id": s.SupportID, "name": plan.Name, "until": s.SupportUntil, "active": s.SupportUntil >= v.Today}
	}
	plans := make([]map[string]any, len(domain.SupportPlans))
	for i, p := range domain.SupportPlans {
		plans[i] = map[string]any{"id": p.ID, "name": p.Name, "yearly": p.Yearly}
	}
	invs := make([]map[string]any, len(v.Invoices))
	for i, inv := range v.Invoices {
		invs[i] = invoiceBody(inv)
	}
	respond(w, http.StatusOK, map[string]any{
		"facility_id": v.Subscription.FacilityID,
		"licence":     map[string]any{"kind": v.Licence.Kind, "name": v.Licence.Name, "price": v.Licence.Price, "paid_on": nilIfEmpty(v.Subscription.LicencePaidOn)},
		"trial":       trialBody(v.Trial), "support": support, "plans": map[string]any{"support": plans}, "invoices": invs, "covered_by_facility": false,
	})
}

func (h *Handler) order(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		SupportID string `json:"support_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	inv, err := h.svc.OrderSupport(r.Context(), a, in.SupportID)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusCreated, invoiceBody(inv))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeError(w, &domain.ValidationError{Fields: map[string]string{"limit": "must be a number"}})
			return
		}
		limit = n
	}
	page, err := h.svc.Invoices(r.Context(), a, q.Get("status"), limit, q.Get("cursor"))
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(page.Invoices))
	for i, inv := range page.Invoices {
		items[i] = invoiceBody(inv)
	}
	var next any
	if page.Next != "" {
		next = page.Next
	}
	respond(w, http.StatusOK, map[string]any{"data": items, "next_cursor": next})
}

func (h *Handler) invoice(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	inv, err := h.svc.Invoice(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	m := invoiceBody(inv)
	m["payment"] = nil
	if inv.Payment != nil {
		m["payment"] = paymentBody(*inv.Payment)
	}
	respond(w, http.StatusOK, m)
}

func (h *Handler) pay(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Method string `json:"method"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	p, reused, err := h.svc.Pay(r.Context(), a, r.PathValue("id"), in.Method)
	if err != nil {
		writeError(w, err)
		return
	}
	status := http.StatusCreated
	if reused {
		status = http.StatusOK
	}
	respond(w, status, paymentBody(p))
}

func (h *Handler) payment(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	p, err := h.svc.Payment(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, paymentBody(p))
}

func (h *Handler) webhook(w http.ResponseWriter, r *http.Request) {
	if ok, _ := h.limiter.Allow(httpx.ClientIP(r, false)); !ok {
		httpx.Error(w, http.StatusTooManyRequests, "rate_limited", "Terlalu banyak permintaan.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBody))
	if err != nil {
		httpx.Error(w, http.StatusRequestEntityTooLarge, "payload_too_large", "Isi permintaan terlalu besar.")
		return
	}
	header := map[string]string{SignatureHeader: r.Header.Get(SignatureHeader)}
	if err := h.svc.Webhook(r.Context(), r.PathValue("provider"), header, body); err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrInvalidSignature):
		httpx.Error(w, http.StatusUnauthorized, "invalid_signature", "Tanda tangan tidak valid.")
	case errors.Is(err, domain.ErrInvoiceNotFound):
		httpx.Error(w, http.StatusNotFound, "invoice_not_found", "Tagihan tidak ditemukan.")
	case errors.Is(err, domain.ErrPaymentNotFound):
		httpx.Error(w, http.StatusNotFound, "payment_not_found", "Pembayaran tidak ditemukan.")
	case errors.Is(err, domain.ErrInvoicePaid):
		httpx.Error(w, http.StatusConflict, "invoice_already_paid", "Tagihan ini sudah dibayar.")
	case errors.Is(err, domain.ErrLicenceUnpaid):
		httpx.Error(w, http.StatusConflict, "licence_unpaid", "Bayar lisensi terlebih dahulu.")
	case errors.Is(err, domain.ErrSupportInvoiceOpen):
		httpx.Error(w, http.StatusConflict, "support_invoice_open", "Bayar tagihan dukungan yang sudah ada terlebih dahulu.")
	case errors.Is(err, domain.ErrGatewayUnavailable):
		httpx.Error(w, http.StatusBadGateway, "gateway_unavailable", "Layanan pembayaran sedang tidak tersedia.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("subscription request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
