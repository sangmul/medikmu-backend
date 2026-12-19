// Package billinghttp serves the billing endpoints of the web app.
package billinghttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/billing/domain"
	"github.com/sangmul/medikmu-backend/internal/billing/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

// Billing is the subset of the service the HTTP layer needs.
type Billing interface {
	Open(ctx context.Context, a authctx.Principal, visitID string) (service.View, bool, error)
	List(ctx context.Context, a authctx.Principal, in service.ListInput) (service.Page, error)
	Summary(ctx context.Context, a authctx.Principal, date string) (domain.Summary, error)
	Get(ctx context.Context, a authctx.Principal, id string) (service.View, error)
	AddLine(ctx context.Context, a authctx.Principal, id string, in service.LineInput) (domain.Bill, error)
	RemoveLine(ctx context.Context, a authctx.Principal, id, lineID string) (domain.Bill, error)
	Pay(ctx context.Context, a authctx.Principal, id string, in service.PayInput) (domain.Bill, error)
	Receipt(ctx context.Context, a authctx.Principal, id string) (service.Receipt, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Billing
	verify httpx.TokenVerifier
	idem   idempotency.Store
	tariff Tariffs
}

// Tariffs is the part of the tariff service the HTTP layer needs.
type Tariffs interface {
	DoctorFees(ctx context.Context, a authctx.Principal, userID string) (domain.DoctorFees, error)
	SaveDoctorFees(ctx context.Context, a authctx.Principal, userID string, in []service.FeeInput) (domain.DoctorFees, error)
	AllDoctorFees(ctx context.Context, a authctx.Principal) ([]domain.DoctorFees, error)
	Tariffs(ctx context.Context, a authctx.Principal) (domain.Tariffs, error)
	SaveTariffs(ctx context.Context, a authctx.Principal, labs []domain.LabPrice, docs map[string]int64) (domain.Tariffs, error)
	Recap(ctx context.Context, a authctx.Principal, in service.RecapInput) (domain.Recap, error)
	RecapCSV(ctx context.Context, a authctx.Principal, in service.RecapInput) ([]byte, error)
}

// WithTariffs mounts the fee, tariff and recap routes.
func WithTariffs(t Tariffs) Option { return func(h *Handler) { h.tariff = t } }

// Option customises a Handler.
type Option func(*Handler)

// WithIdempotency stores the Idempotency-Key of POST /bills/{id}/payments (replays the first answer for 24 hours).
func WithIdempotency(s idempotency.Store) Option { return func(h *Handler) { h.idem = s } }

// New returns a Handler.
func New(svc Billing, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the routes. Authorization lives in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(p string, f http.Handler) { mux.Handle(p, auth(f)) }
	idem := func(next http.Handler) http.Handler { return next }
	if h.idem != nil {
		idem = idempotency.Middleware(h.idem)
	}
	route("POST /api/v1/bills", http.HandlerFunc(h.open))
	route("GET /api/v1/bills", http.HandlerFunc(h.list))
	route("GET /api/v1/bills/summary", http.HandlerFunc(h.summary))
	route("GET /api/v1/bills/{id}", http.HandlerFunc(h.get))
	route("POST /api/v1/bills/{id}/lines", http.HandlerFunc(h.addLine))
	route("DELETE /api/v1/bills/{id}/lines/{lineId}", http.HandlerFunc(h.removeLine))
	route("POST /api/v1/bills/{id}/payments", requireKey(idem(http.HandlerFunc(h.pay))))
	route("GET /api/v1/bills/{id}/receipt", http.HandlerFunc(h.receipt))
	if h.tariff != nil {
		h.mountTariffs(route)
	}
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

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func tsp(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ts(*t)
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func totalsBody(t domain.Totals) map[string]any {
	return map[string]any{"total": t.Total, "covered": t.Covered, "payable": t.Payable}
}

func lineBody(l domain.Line) map[string]any {
	return map[string]any{"id": l.ID, "kind": l.Kind, "label": l.Label, "amount": l.Amount, "covered": l.Covered, "ref": nilIfEmpty(l.Ref), "note": nilIfEmpty(l.Note), "date": nilIfEmpty(l.Date)}
}

func paymentBody(p *domain.Payment) any {
	if p == nil {
		return nil
	}
	return map[string]any{"method": p.Method, "due": p.Due, "received": p.Received, "change": p.Change, "paid_at": ts(p.PaidAt),
		"paid_by": map[string]any{"user_id": nilIfEmpty(p.PaidByID), "name": p.PaidByName}}
}

func head(b domain.Bill) map[string]any {
	return map[string]any{"id": b.ID, "number": b.Number, "visit_id": b.VisitID, "patient_id": b.PatientID, "patient_name": b.PatientName, "patient_age_label": b.AgeLabel,
		"doctor_id": b.DoctorID, "doctor_name": b.DoctorName, "date": b.Date, "status": b.Status, "created_at": ts(b.CreatedAt)}
}

func billBody(b domain.Bill) map[string]any {
	m := head(b)
	lines := make([]map[string]any, len(b.Lines))
	for i, l := range b.Lines {
		lines[i] = lineBody(l)
	}
	m["lines"], m["totals"], m["payment"] = lines, totalsBody(b.Totals()), paymentBody(b.Payment)
	return m
}

func viewBody(v service.View) map[string]any {
	m := billBody(v.Bill)
	diag := func(d domain.Diagnosis) map[string]any {
		return map[string]any{"code": nilIfEmpty(d.Code), "title": d.Title, "primary": d.Primary}
	}
	sec := []map[string]any{}
	for _, d := range v.Secondary {
		sec = append(sec, diag(d))
	}
	block := map[string]any{"primary": nil, "secondary": sec, "claim_problem": nilIfEmpty(v.Problem)}
	if v.Primary != nil {
		block["primary"] = diag(*v.Primary)
	}
	m["diagnosis"], m["waiting_prescriptions"] = block, []any{}
	return m
}

func (h *Handler) open(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		VisitID string `json:"visit_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	b, created, err := h.svc.Open(r.Context(), a, in.VisitID)
	if err != nil {
		writeError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	respond(w, status, viewBody(b))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.ListInput{Date: q.Get("date"), From: q.Get("from"), To: q.Get("to"), Status: q.Get("status"), DoctorID: q.Get("doctor_id"),
		PatientID: q.Get("patient_id"), VisitID: q.Get("visit_id"), Query: q.Get("q"), Cursor: q.Get("cursor")}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeError(w, &domain.ValidationError{Fields: map[string]string{"limit": "must be a number"}})
			return
		}
		in.Limit = n
	}
	page, err := h.svc.List(r.Context(), a, in)
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(page.Bills))
	for i, b := range page.Bills {
		m := head(b)
		m["line_count"], m["totals"], m["paid_at"] = b.LineCount, totalsBody(b.Totals()), tsp(b.PaidAt)
		items[i] = m
	}
	var next any
	if page.Next != "" {
		next = page.Next
	}
	respond(w, http.StatusOK, map[string]any{"data": items, "next_cursor": next})
}

func (h *Handler) summary(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	s, err := h.svc.Summary(r.Context(), a, r.URL.Query().Get("date"))
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"date": s.Date, "open_count": s.OpenCount, "open_payable": s.OpenPayable, "paid_count": s.PaidCount,
		"collected": s.Collected, "covered_by_bpjs": s.CoveredByBPJS, "visits_without_bill": s.VisitsWithoutBill})
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	v, err := h.svc.Get(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, viewBody(v))
}

func (h *Handler) addLine(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Kind    string `json:"kind"`
		Label   string `json:"label"`
		Amount  *int64 `json:"amount"`
		Covered bool   `json:"covered"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		writeError(w, &domain.ValidationError{Fields: map[string]string{"amount": "must be a whole number of rupiah"}})
		return
	}
	li := service.LineInput{Kind: in.Kind, Label: in.Label, Covered: in.Covered}
	if in.Amount != nil {
		li.Amount = *in.Amount
	}
	b, err := h.svc.AddLine(r.Context(), a, r.PathValue("id"), li)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusCreated, billBody(b))
}

func (h *Handler) removeLine(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	b, err := h.svc.RemoveLine(r.Context(), a, r.PathValue("id"), r.PathValue("lineId"))
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, billBody(b))
}

func (h *Handler) pay(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Method   string `json:"method"`
		Received *int64 `json:"received"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		writeError(w, &domain.ValidationError{Fields: map[string]string{"received": "must be a whole number of rupiah"}})
		return
	}
	b, err := h.svc.Pay(r.Context(), a, r.PathValue("id"), service.PayInput{Method: in.Method, Received: in.Received, Key: r.Header.Get(idempotency.Header)})
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusCreated, billBody(b))
}

func (h *Handler) receipt(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	if f := r.URL.Query().Get("format"); f != "" && f != "json" {
		if f == "pdf" {
			httpx.Error(w, http.StatusNotImplemented, "not_implemented", "Struk PDF belum tersedia.")
			return
		}
		writeError(w, &domain.ValidationError{Fields: map[string]string{"format": "must be json or pdf"}})
		return
	}
	rc, err := h.svc.Receipt(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	b := rc.Bill
	lines := make([]map[string]any, len(b.Lines))
	for i, l := range b.Lines {
		lines[i] = map[string]any{"label": l.Label, "amount": l.Amount, "covered": l.Covered, "note": nilIfEmpty(l.Note)}
	}
	t := b.Totals()
	notes := rc.Notes
	if notes == nil {
		notes = []string{}
	}
	respond(w, http.StatusOK, map[string]any{
		"facility": map[string]any{"name": rc.Facility.Name, "address": rc.Facility.Address, "phone": rc.Facility.Phone, "logo_url": nil},
		"number":   b.Number, "paid_at": tsp(b.PaidAt), "patient_name": b.PatientName, "lines": lines, "covered_total": t.Covered, "payable": t.Payable,
		"payment": map[string]any{"method": b.Payment.Method, "received": b.Payment.Received, "change": b.Payment.Change}, "served_by": b.Payment.PaidByName, "notes": notes,
	})
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	var ce *service.CashError
	switch {
	case errors.As(err, &ve):
		code := "validation_failed"
		if ve.Code != "" {
			code = ve.Code
		}
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, code, "Data tidak valid.", ve.Fields)
	case errors.As(err, &ce):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "cash_insufficient", "Uang yang diterima kurang dari tagihan.", map[string]int64{"due": ce.Due, "received": ce.Received})
	case errors.Is(err, domain.ErrUserNotFound):
		httpx.Error(w, http.StatusNotFound, "user_not_found", "Pengguna tidak ditemukan.")
	case errors.Is(err, domain.ErrBillNotFound):
		httpx.Error(w, http.StatusNotFound, "bill_not_found", "Tagihan tidak ditemukan.")
	case errors.Is(err, domain.ErrLineNotFound):
		httpx.Error(w, http.StatusNotFound, "line_not_found", "Rincian tagihan tidak ditemukan.")
	case errors.Is(err, domain.ErrVisitNotFound):
		httpx.Error(w, http.StatusNotFound, "visit_not_found", "Kunjungan tidak ditemukan.")
	case errors.Is(err, domain.ErrNotBillable):
		httpx.Error(w, http.StatusConflict, "visit_not_billable", "Kunjungan ini belum bisa ditagih.")
	case errors.Is(err, domain.ErrAlreadyPaid):
		httpx.Error(w, http.StatusConflict, "bill_already_paid", "Tagihan sudah dibayar dan tidak bisa diubah.")
	case errors.Is(err, domain.ErrNotPaid):
		httpx.Error(w, http.StatusConflict, "bill_not_paid", "Tagihan belum dibayar.")
	case errors.Is(err, domain.ErrLineNotRemovable):
		httpx.Error(w, http.StatusConflict, "line_not_removable", "Rincian lab dan obat dihapus di tempat dibuatnya.")
	case errors.Is(err, domain.ErrNoLines):
		httpx.Error(w, http.StatusUnprocessableEntity, "bill_has_no_lines", "Tagihan belum memiliki rincian.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("billing request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
