// Package http serves the consent endpoints of the web app.
package http

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/consent/domain"
	"github.com/sangmul/medikmu-backend/internal/consent/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Consents is the subset of the service the HTTP layer needs.
type Consents interface {
	Templates(ctx context.Context, who authctx.Principal) ([]domain.Template, error)
	Give(ctx context.Context, who authctx.Principal, patientID string, in service.GiveInput) (domain.Consent, error)
	ForPatient(ctx context.Context, who authctx.Principal, patientID string, in service.ListInput) (service.PatientList, error)
	Register(ctx context.Context, who authctx.Principal, in service.ListInput) (domain.Page, string, error)
	Withdraw(ctx context.Context, who authctx.Principal, id, reason string) (domain.Consent, error)
	Check(ctx context.Context, who authctx.Principal, patientID, typ string) (service.Check, error)
	Today() string
}

// Handler serves the endpoints.
type Handler struct {
	svc    Consents
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Consents, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/consent-templates", auth(http.HandlerFunc(h.templates)))
	mux.Handle("POST /api/v1/patients/{patientId}/consents", auth(http.HandlerFunc(h.give)))
	mux.Handle("GET /api/v1/patients/{patientId}/consents", auth(http.HandlerFunc(h.forPatient)))
	mux.Handle("GET /api/v1/patients/{patientId}/consents/check", auth(http.HandlerFunc(h.check)))
	mux.Handle("GET /api/v1/consents", auth(http.HandlerFunc(h.register)))
	mux.Handle("POST /api/v1/consents/{id}/withdraw", auth(http.HandlerFunc(h.withdraw)))
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func nilIf(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func consentBody(c domain.Consent, today string) map[string]any {
	var withdrawn any
	if c.Withdrawn != nil {
		withdrawn = map[string]any{"at": c.Withdrawn.At.UTC().Format(time.RFC3339), "by": c.Withdrawn.By, "reason": c.Withdrawn.Reason}
	}
	return map[string]any{"id": c.ID, "patient_id": c.PatientID, "type": c.Type, "scope": nilIf(c.Scope), "given_by": c.GivenBy, "relation": c.Relation,
		"statement": c.Statement, "signature": c.Signature, "witness": c.Witness, "date": c.Date, "at": c.At.UTC().Format(time.RFC3339), "until": nilIf(c.Until),
		"recorded_by": map[string]any{"user_id": nilIf(c.RecordedBy.ID), "name": c.RecordedBy.Name}, "withdrawn": withdrawn, "active": c.Active(today)}
}

func (h *Handler) templates(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	ts, err := h.svc.Templates(r.Context(), a)
	if err != nil {
		writeError(w, r, err)
		return
	}
	data := make([]map[string]any, len(ts))
	for i, t := range ts {
		data[i] = map[string]any{"type": t.Type, "label": t.Label, "text": t.Text}
	}
	respond(w, http.StatusOK, map[string]any{"data": data})
}

func (h *Handler) give(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Type      string  `json:"type"`
		Scope     string  `json:"scope"`
		Statement string  `json:"statement"`
		GivenBy   string  `json:"given_by"`
		Relation  string  `json:"relation"`
		Signature string  `json:"signature"`
		Witness   string  `json:"witness"`
		Until     *string `json:"until"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		writeError(w, r, &domain.ValidationError{Fields: map[string]string{"body": "invalid request"}})
		return
	}
	until := ""
	if in.Until != nil {
		until = *in.Until
	}
	c, err := h.svc.Give(r.Context(), a, r.PathValue("patientId"), service.GiveInput{Type: in.Type, Scope: in.Scope, Statement: in.Statement, GivenBy: in.GivenBy,
		Relation: in.Relation, Signature: in.Signature, Witness: in.Witness, Until: until})
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, consentBody(c, h.svc.Today()))
}

func listInput(r *http.Request) (service.ListInput, error) {
	q := r.URL.Query()
	in := service.ListInput{Type: q.Get("type"), Status: q.Get("status"), PatientID: q.Get("patient_id"), From: q.Get("from"), To: q.Get("to"), Query: q.Get("q"), Cursor: q.Get("cursor")}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return in, &domain.ValidationError{Fields: map[string]string{"limit": "must be a number"}}
		}
		in.Limit = n
	}
	if v := q.Get("active"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return in, &domain.ValidationError{Fields: map[string]string{"active": "must be true or false"}}
		}
		in.Active = &b
	}
	return in, nil
}

func nextCursor(s string) any { return nilIf(s) }

func (h *Handler) forPatient(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	in, err := listInput(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	in.PatientID, in.Status, in.From, in.To, in.Query = "", "", "", "", "" // the path decides the patient; the other filters are for the register
	res, err := h.svc.ForPatient(r.Context(), a, r.PathValue("patientId"), in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	data := make([]map[string]any, len(res.Page.Consents))
	for i, c := range res.Page.Consents {
		data[i] = consentBody(c, res.Today)
	}
	active := map[string]any{}
	for t, id := range res.ActiveByType {
		active[t] = nilIf(id)
	}
	respond(w, http.StatusOK, map[string]any{"data": data, "next_cursor": nextCursor(res.Page.Next), "active_by_type": active})
}

func (h *Handler) register(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	in, err := listInput(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	in.Active = nil
	page, today, err := h.svc.Register(r.Context(), a, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	data := make([]map[string]any, len(page.Consents))
	for i, c := range page.Consents {
		m := consentBody(c, today)
		m["patient_name"] = c.PatientName
		data[i] = m
	}
	respond(w, http.StatusOK, map[string]any{"data": data, "next_cursor": nextCursor(page.Next)})
}

func (h *Handler) withdraw(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		writeError(w, r, &domain.ValidationError{Fields: map[string]string{"body": "invalid request"}})
		return
	}
	c, err := h.svc.Withdraw(r.Context(), a, r.PathValue("id"), in.Reason)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, consentBody(c, h.svc.Today()))
}

func (h *Handler) check(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	res, err := h.svc.Check(r.Context(), a, r.PathValue("patientId"), r.URL.Query().Get("type"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"type": res.Type, "active": res.Active, "consent_id": nilIf(res.ConsentID), "until": nilIf(res.Until)})
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrPatientNotFound):
		httpx.Error(w, http.StatusNotFound, "patient_not_found", "Pasien tidak ditemukan.")
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "consent_not_found", "Persetujuan tidak ditemukan.")
	case errors.Is(err, domain.ErrAlreadyWithdrawn):
		httpx.Error(w, http.StatusConflict, "already_withdrawn", "Persetujuan ini sudah dicabut.")
	default:
		slog.Error("consent request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}
