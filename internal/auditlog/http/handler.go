// Package auditloghttp exposes the audit feed, its CSV export and the client event intake.
package auditloghttp

import (
	"context"
	"encoding/csv"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auditlog/domain"
	"github.com/sangmul/medikmu-backend/internal/auditlog/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// AuditLog is the subset of the service the HTTP layer needs.
type AuditLog interface {
	List(ctx context.Context, who authctx.Principal, q service.Query) (service.Page, error)
	PrepareExport(ctx context.Context, who authctx.Principal, q service.Query) (*service.Export, error)
	RecordEvent(ctx context.Context, who authctx.Principal, in service.EventInput) (string, error)
}

// Handler serves the audit endpoints.
type Handler struct {
	svc     AuditLog
	verify  httpx.TokenVerifier
	limiter *httpx.Limiter
}

// Option customises a Handler.
type Option func(*Handler)

// WithEventLimiter limits POST /audit-logs/events per user.
func WithEventLimiter(l *httpx.Limiter) Option { return func(h *Handler) { h.limiter = l } }

// New returns a Handler.
func New(svc AuditLog, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the routes. There are deliberately no PUT/PATCH/DELETE routes: the mux answers those with 405.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/audit-logs", auth(http.HandlerFunc(h.list)))
	mux.Handle("GET /api/v1/audit-logs/export", auth(http.HandlerFunc(h.export)))
	mux.Handle("POST /api/v1/audit-logs/events", auth(http.HandlerFunc(h.event)))
}

type actorBody struct {
	UserID *string `json:"user_id"`
	Name   string  `json:"name"`
	Role   string  `json:"role"`
}

type entryBody struct {
	ID           string         `json:"id"`
	At           string         `json:"at"`
	Actor        actorBody      `json:"actor"`
	Action       string         `json:"action"`
	ResourceType string         `json:"resource_type"`
	ResourceID   string         `json:"resource_id"`
	PatientID    *string        `json:"patient_id"`
	Metadata     map[string]any `json:"metadata"`
	IP           string         `json:"ip"`
}

func toEntry(e domain.Entry) entryBody {
	b := entryBody{ID: e.ID, At: e.At.UTC().Format(time.RFC3339), Actor: actorBody{Name: e.Actor.Name, Role: e.Actor.Role},
		Action: e.Action, ResourceType: e.ResourceType, ResourceID: e.ResourceID, Metadata: e.Metadata, IP: e.IP}
	if e.Actor.UserID != "" {
		b.Actor.UserID = &e.Actor.UserID
	}
	if e.PatientID != "" {
		b.PatientID = &e.PatientID
	}
	if b.Metadata == nil {
		b.Metadata = map[string]any{}
	}
	return b
}

func query(r *http.Request) service.Query {
	v := r.URL.Query()
	return service.Query{From: v.Get("from"), To: v.Get("to"), ActorID: v.Get("actor_id"), Role: v.Get("role"), Action: v.Get("action"),
		PatientID: v.Get("patient_id"), ResourceType: v.Get("resource_type"), Q: v.Get("q"), Cursor: v.Get("cursor")}
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := query(r)
	if l := r.URL.Query().Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil {
			n = -1
		}
		q.Limit = n
		if n == 0 {
			q.Limit = -1 // an explicit 0 is invalid, not "default"
		}
	}
	page, err := h.svc.List(r.Context(), who, q)
	if err != nil {
		writeError(w, r, err)
		return
	}
	data := make([]entryBody, 0, len(page.Data))
	for _, e := range page.Data {
		data = append(data, toEntry(e))
	}
	var next *string
	if page.NextCursor != "" {
		next = &page.NextCursor
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, map[string]any{"data": data, "next_cursor": next})
}

func (h *Handler) export(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if f := r.URL.Query().Get("format"); f != "" && f != "csv" {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", map[string]string{"format": "hanya csv"})
		return
	}
	job, err := h.svc.PrepareExport(r.Context(), who, query(r))
	if err != nil {
		writeError(w, r, err)
		return
	}
	hd := w.Header()
	hd.Set("Content-Type", "text/csv; charset=utf-8")
	hd.Set("Content-Disposition", `attachment; filename="audit-log.csv"`)
	hd.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("\xEF\xBB\xBF"))
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"When", "Who", "Role", "Action", "Resource", "Resource ID", "Patient ID", "IP"})
	err = job.Run(func(e domain.Entry) error {
		return cw.Write([]string{
			csvCell(e.At.UTC().Format(time.RFC3339)), csvCell(e.Actor.Name), csvCell(e.Actor.Role), csvCell(e.Action),
			csvCell(e.ResourceType), csvCell(e.ResourceID), csvCell(e.PatientID), csvCell(e.IP),
		})
	})
	cw.Flush()
	if err == nil {
		err = cw.Error()
	}
	if err != nil {
		// The status is already sent; the truncated file is the signal. Log the cause (no row content).
		slog.Error("audit export interrupted", "error", err, "facility_id", who.FacilityID)
	}
}

// csvCell neutralises spreadsheet formulas: a cell starting with = + - @ (or a tab/CR) gets a leading apostrophe.
// Quoting of commas and quotes is done by encoding/csv.
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

type eventRequest struct {
	Action       string         `json:"action"`
	ResourceType string         `json:"resource_type"`
	ResourceID   string         `json:"resource_id"`
	PatientID    *string        `json:"patient_id"`
	Metadata     map[string]any `json:"metadata"`
}

func (h *Handler) event(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if h.limiter != nil {
		if ok, wait := h.limiter.Allow(who.UserID); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
			httpx.Error(w, http.StatusTooManyRequests, "too_many_requests", "Terlalu banyak permintaan. Coba lagi sebentar lagi.")
			return
		}
	}
	var req eventRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	in := service.EventInput{Action: req.Action, ResourceType: req.ResourceType, ResourceID: req.ResourceID, Metadata: req.Metadata}
	if req.PatientID != nil {
		in.PatientID = *req.PatientID
	}
	id, err := h.svc.RecordEvent(r.Context(), who, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusAccepted, map[string]string{"id": id})
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		code := ve.Code
		if code == "" {
			code = "invalid_request"
		}
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, code, "Permintaan tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrInvalidAction):
		httpx.Error(w, http.StatusUnprocessableEntity, "invalid_action", "Aksi tidak dikenal.")
	case errors.Is(err, domain.ErrRangeTooLarge):
		httpx.Error(w, http.StatusUnprocessableEntity, "range_too_large", "Terlalu banyak data (maksimal 100.000 baris). Persempit rentang tanggal.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("audit log request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}
