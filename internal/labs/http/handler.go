// Package labshttp exposes the labs module over HTTP. Role and facility checks live in the service.
package labshttp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
	"github.com/sangmul/medikmu-backend/internal/labs/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

// Labs is the subset of the labs service the HTTP layer needs.
type Labs interface {
	Catalog(ctx context.Context, who authctx.Principal, q string, limit int) ([]domain.Test, error)
	Destinations(ctx context.Context, who authctx.Principal) ([]domain.Destination, error)
	AddDestination(ctx context.Context, who authctx.Principal, name string) (domain.Destination, error)
	CreateOrder(ctx context.Context, who authctx.Principal, in domain.OrderInput) (service.Created, error)
	GetOrder(ctx context.Context, who authctx.Principal, id string) (domain.Order, error)
	ListOrders(ctx context.Context, who authctx.Principal, f domain.OrderFilter) (service.OrderPage, error)
	CancelOrder(ctx context.Context, who authctx.Principal, id, reason string) (domain.Order, error)
	ListResults(ctx context.Context, who authctx.Principal, f domain.ResultFilter) (service.ResultPage, error)
	GetResult(ctx context.Context, who authctx.Principal, id string) (service.ResultView, error)
	EnterResult(ctx context.Context, who authctx.Principal, id string, in service.EntryInput) (service.ResultView, error)
	ReviewResult(ctx context.Context, who authctx.Principal, id, interpretation string) (service.ResultView, error)
	PatientValues(ctx context.Context, who authctx.Principal, patientID string, q domain.ValueQuery) ([]domain.ValuePoint, error)
}

// Handler serves the labs endpoints.
type Handler struct {
	svc    Labs
	verify httpx.TokenVerifier
	idem   idempotency.Store
}

// Option customises a Handler.
type Option func(*Handler)

// WithIdempotency enables the Idempotency-Key header on POST /lab-orders.
func WithIdempotency(s idempotency.Store) Option { return func(h *Handler) { h.idem = s } }

// New returns a Handler. verify authenticates access tokens (the auth service's VerifyAccessToken).
func New(svc Labs, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the labs routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	idem := func(next http.Handler) http.Handler { return next }
	if h.idem != nil {
		idem = idempotency.Middleware(h.idem)
	}
	mux.Handle("GET /api/v1/lab-catalog", auth(http.HandlerFunc(h.catalog)))
	mux.Handle("GET /api/v1/lab-destinations", auth(http.HandlerFunc(h.destinations)))
	mux.Handle("POST /api/v1/lab-destinations", auth(http.HandlerFunc(h.addDestination)))
	mux.Handle("POST /api/v1/lab-orders", auth(idem(http.HandlerFunc(h.createOrder))))
	mux.Handle("GET /api/v1/lab-orders", auth(http.HandlerFunc(h.listOrders)))
	mux.Handle("GET /api/v1/lab-orders/{id}", auth(http.HandlerFunc(h.getOrder)))
	mux.Handle("POST /api/v1/lab-orders/{id}/cancel", auth(http.HandlerFunc(h.cancelOrder)))
	mux.Handle("GET /api/v1/lab-results", auth(http.HandlerFunc(h.listResults)))
	mux.Handle("GET /api/v1/lab-results/{id}", auth(http.HandlerFunc(h.getResult)))
	mux.Handle("PUT /api/v1/lab-results/{id}/result", auth(http.HandlerFunc(h.enterResult)))
	mux.Handle("POST /api/v1/lab-results/{id}/review", auth(http.HandlerFunc(h.reviewResult)))
	mux.Handle("GET /api/v1/patients/{id}/lab-values", auth(http.HandlerFunc(h.patientLabValues)))
}

// --- bodies (mirror api/openapi.yaml) ---

type analyteBody struct {
	Code    string  `json:"code"`
	Name    string  `json:"name"`
	Unit    string  `json:"unit"`
	RefLow  float64 `json:"ref_low"`
	RefHigh float64 `json:"ref_high"`
}

type testBody struct {
	Code            string        `json:"code"`
	Name            string        `json:"name"`
	Label           *string       `json:"label"`
	Sample          string        `json:"sample"`
	Tube            string        `json:"tube"`
	TATMinutes      int           `json:"tat_minutes"`
	FastingRequired bool          `json:"fasting_required"`
	BPJSCovered     bool          `json:"bpjs_covered"`
	PriceIDR        int64         `json:"price_idr"`
	Analytes        []analyteBody `json:"analytes"`
}

func toTest(t domain.Test) testBody {
	b := testBody{Code: t.Code, Name: t.Name, Label: optional(t.Label), Sample: t.Sample, Tube: t.Tube, TATMinutes: t.TATMinutes,
		FastingRequired: t.FastingRequired, BPJSCovered: t.BPJSCovered, PriceIDR: t.PriceIDR, Analytes: make([]analyteBody, 0, len(t.Analytes))}
	for _, a := range t.Analytes {
		b.Analytes = append(b.Analytes, analyteBody{Code: a.Code, Name: a.Name, Unit: a.Unit, RefLow: a.RefLow, RefHigh: a.RefHigh})
	}
	return b
}

type destinationBody struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Scope string `json:"scope"`
}

type personBody struct {
	ID       string `json:"id"`
	FullName string `json:"full_name"`
}

type patientBody struct {
	ID       string `json:"id"`
	FullName string `json:"full_name"`
	MRN      string `json:"mrn"`
}

type itemBody struct {
	ResultID    string `json:"result_id"`
	TestCode    string `json:"test_code"`
	TestName    string `json:"test_name"`
	Accession   string `json:"accession"`
	Status      string `json:"status"`
	BPJSCovered bool   `json:"bpjs_covered"`
}

type orderBody struct {
	ID              string      `json:"id"`
	OrderNumber     string      `json:"order_number"`
	Status          string      `json:"status"`
	Patient         patientBody `json:"patient"`
	VisitID         *string     `json:"visit_id"`
	OrderedBy       personBody  `json:"ordered_by"`
	Priority        string      `json:"priority"`
	Destination     string      `json:"destination"`
	ExternalLabName *string     `json:"external_lab_name"`
	WaitForVisit    bool        `json:"wait_for_visit"`
	Reason          string      `json:"reason"`
	FastingRequired bool        `json:"fasting_required"`
	OrderedAt       string      `json:"ordered_at"`
	Items           []itemBody  `json:"items"`
}

type createdBody struct {
	orderBody
	Warnings []string `json:"warnings"`
}

func toOrder(o domain.Order) orderBody {
	b := orderBody{ID: o.ID, OrderNumber: o.OrderNumber, Status: o.Status, Patient: patientBody{ID: o.Patient.ID, FullName: o.Patient.FullName, MRN: o.Patient.MRN},
		VisitID: optional(o.VisitID), OrderedBy: personBody{ID: o.OrderedBy.ID, FullName: o.OrderedBy.FullName}, Priority: o.Priority,
		Destination: o.Destination, ExternalLabName: optional(o.ExternalLabName), WaitForVisit: o.WaitForVisit, Reason: o.Reason,
		FastingRequired: o.FastingRequired(), OrderedAt: rfc3339(o.OrderedAt), Items: make([]itemBody, 0, len(o.Items))}
	for _, it := range o.Items {
		b.Items = append(b.Items, itemBody{ResultID: it.ResultID, TestCode: it.TestCode, TestName: it.TestName, Accession: it.Accession, Status: it.Status, BPJSCovered: it.BPJSCovered})
	}
	return b
}

// --- handlers ---

func (h *Handler) catalog(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, ok := intParam(w, "limit", q.Get("limit"))
	if !ok {
		return
	}
	tests, err := h.svc.Catalog(r.Context(), who, q.Get("q"), limit)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := struct {
		Data            []testBody `json:"data"`
		QuickTATMinutes int        `json:"quick_tat_minutes"`
	}{Data: make([]testBody, 0, len(tests)), QuickTATMinutes: domain.QuickTATMinutes}
	for _, t := range tests {
		out.Data = append(out.Data, toTest(t))
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handler) destinations(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	ds, err := h.svc.Destinations(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := struct {
		Data []destinationBody `json:"data"`
	}{Data: make([]destinationBody, 0, len(ds))}
	for _, d := range ds {
		out.Data = append(out.Data, destinationBody(d))
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handler) addDestination(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Name string `json:"name"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	d, err := h.svc.AddDestination(r.Context(), who, req.Name)
	if err != nil {
		writeError(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, destinationBody(d))
}

func (h *Handler) createOrder(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		PatientID       string   `json:"patient_id"`
		VisitID         *string  `json:"visit_id"`
		Tests           []string `json:"tests"`
		Priority        string   `json:"priority"`
		Destination     string   `json:"destination"`
		ExternalLabName *string  `json:"external_lab_name"`
		WaitForVisit    bool     `json:"wait_for_visit"`
		Reason          string   `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	in := domain.OrderInput{PatientID: req.PatientID, Tests: req.Tests, Priority: req.Priority, Destination: req.Destination,
		WaitForVisit: req.WaitForVisit, Reason: req.Reason}
	if req.VisitID != nil {
		in.VisitID = *req.VisitID
	}
	if req.ExternalLabName != nil {
		in.ExternalLabName = *req.ExternalLabName
	}
	c, err := h.svc.CreateOrder(r.Context(), who, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/lab-orders/"+c.Order.ID)
	writePHI(w, http.StatusCreated, createdBody{orderBody: toOrder(c.Order), Warnings: append([]string{}, c.Warnings...)})
}

func (h *Handler) listOrders(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, ok := intParam(w, "limit", q.Get("limit"))
	if !ok {
		return
	}
	f := domain.OrderFilter{PatientID: q.Get("patient_id"), VisitID: q.Get("visit_id"), Status: q.Get("status"), Destination: q.Get("destination"),
		From: q.Get("from"), To: q.Get("to"), Limit: limit}
	if c := q.Get("cursor"); c != "" {
		dc, err := decodeCursor(c)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"cursor": "malformed"})
			return
		}
		f.Cursor = &dc
	}
	page, err := h.svc.ListOrders(r.Context(), who, f)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := struct {
		Data       []orderBody `json:"data"`
		NextCursor *string     `json:"next_cursor"`
	}{Data: make([]orderBody, 0, len(page.Orders))}
	for _, o := range page.Orders {
		out.Data = append(out.Data, toOrder(o))
	}
	if page.Next != nil {
		c := encodeCursor(*page.Next)
		out.NextCursor = &c
	}
	writePHI(w, http.StatusOK, out)
}

func (h *Handler) getOrder(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	o, err := h.svc.GetOrder(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toOrder(o))
}

func (h *Handler) cancelOrder(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 {
		if err := httpx.DecodeJSON(w, r, &req); err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
			return
		}
	}
	o, err := h.svc.CancelOrder(r.Context(), who, r.PathValue("id"), req.Reason)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toOrder(o))
}

var inputMessages = map[string]string{
	domain.CodeValuesIncomplete:   "Semua nilai pemeriksaan harus diisi.",
	domain.CodeFileRequired:       "Unggah dokumen hasil dari lab luar.",
	domain.CodeAssessmentRequired: "Pilih penilaian normal atau abnormal.",
}

// --- helpers ---

func writePHI(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// intParam parses an optional integer query parameter; an explicit 0 is out of range (-1), not "default".
func intParam(w http.ResponseWriter, name, raw string) (int, bool) {
	if raw == "" {
		return 0, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{name: "must be a number"})
		return 0, false
	}
	if n == 0 {
		n = -1
	}
	return n, true
}

func encodeCursor(c domain.Cursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d|%s", c.At.UnixNano(), c.ID)))
}

func decodeCursor(s string) (domain.Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return domain.Cursor{}, err
	}
	nanos, id, ok := strings.Cut(string(raw), "|")
	n, perr := strconv.ParseInt(nanos, 10, 64)
	if !ok || perr != nil || len(id) != 36 {
		return domain.Cursor{}, errors.New("malformed cursor")
	}
	return domain.Cursor{At: time.Unix(0, n).UTC(), ID: id}, nil
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	var ie *domain.InputError
	switch {
	case errors.As(err, &ie):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, ie.Code, inputMessages[ie.Code], ie.Fields)
	case errors.Is(err, domain.ErrAlreadyReviewed):
		httpx.Error(w, http.StatusConflict, "already_reviewed", "Hasil sudah ditinjau dan tidak dapat diubah.")
	case errors.Is(err, domain.ErrResultCancelled):
		httpx.Error(w, http.StatusConflict, "result_cancelled", "Pemeriksaan ini sudah dibatalkan.")
	case errors.Is(err, domain.ErrResultPending):
		httpx.Error(w, http.StatusConflict, "result_pending", "Hasil belum diisi.")
	case errors.Is(err, domain.ErrFilesUnavailable):
		httpx.Error(w, http.StatusServiceUnavailable, "files_unavailable", "Penyimpanan berkas belum tersedia.")
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "not_found", "Data tidak ditemukan.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrVisitClosed):
		httpx.Error(w, http.StatusConflict, "visit_closed", "Kunjungan sudah selesai atau dibatalkan, pemeriksaan lab tidak dapat dipesan.")
	case errors.Is(err, domain.ErrOrderHasResults):
		httpx.Error(w, http.StatusConflict, "order_has_results", "Pesanan sudah memiliki hasil dan tidak dapat dibatalkan.")
	case errors.Is(err, domain.ErrNameTaken):
		httpx.ErrorDetails(w, http.StatusConflict, "name_taken", "Nama lab sudah ada.", map[string]string{"name": "already exists"})
	default:
		slog.Error("labs request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}
