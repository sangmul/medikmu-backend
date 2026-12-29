// Package satusehathttp serves the SATUSEHAT connector's admin endpoints under /compliance/satusehat. All of them are for the admin
// of the active facility; the client secret can be written but never read back.
package satusehathttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/satusehat/domain"
	"github.com/sangmul/medikmu-backend/internal/satusehat/service"
)

// SatuSehat is the subset of the service the HTTP layer needs.
type SatuSehat interface {
	Save(ctx context.Context, who authctx.Principal, in service.Input) (service.View, error)
	View(ctx context.Context, who authctx.Principal) (service.View, error)
	Test(ctx context.Context, who authctx.Principal) (string, error)
	Retry(ctx context.Context, who authctx.Principal) (int, error)
	SyncNow(ctx context.Context, who authctx.Principal) (service.Result, error)
	Practitioners(ctx context.Context, who authctx.Principal) ([]domain.Practitioner, error)
	StartKYC(ctx context.Context, who authctx.Principal, patientID string) (service.KYC, error)
	SavePractitionerNIK(ctx context.Context, who authctx.Principal, userID, nik string) error
}

// Handler serves the endpoints.
type Handler struct {
	svc    SatuSehat
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc SatuSehat, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/compliance/satusehat/connection", auth(http.HandlerFunc(h.get)))
	mux.Handle("PUT /api/v1/compliance/satusehat/connection", auth(http.HandlerFunc(h.put)))
	mux.Handle("POST /api/v1/compliance/satusehat/connection/test", auth(http.HandlerFunc(h.test)))
	mux.Handle("POST /api/v1/compliance/satusehat/queue/retry", auth(http.HandlerFunc(h.retry)))
	mux.Handle("POST /api/v1/compliance/satusehat/queue/sync", auth(http.HandlerFunc(h.sync)))
	mux.Handle("POST /api/v1/compliance/satusehat/kyc", auth(http.HandlerFunc(h.kyc)))
	mux.Handle("GET /api/v1/compliance/satusehat/practitioners", auth(http.HandlerFunc(h.practitioners)))
	mux.Handle("PUT /api/v1/compliance/satusehat/practitioners/{userId}", auth(http.HandlerFunc(h.savePractitioner)))
}

func principal(r *http.Request) authctx.Principal {
	a, _ := authctx.From(r.Context())
	return a
}

func fail(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	var ge *domain.GatewayError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses ke fitur SATUSEHAT ini.")
	case errors.Is(err, domain.ErrPatientNoNIK):
		httpx.Error(w, http.StatusConflict, "patient_nik_missing", "Pasien belum punya NIK. Isi NIK pasien lebih dulu.")
	case errors.Is(err, domain.ErrOperatorNoNIK):
		httpx.Error(w, http.StatusConflict, "operator_nik_missing", "NIK Anda belum disimpan. Admin dapat mengisinya di pengaturan SATUSEHAT, bagian Doctors.")
	case errors.As(err, &ge):
		httpx.Error(w, http.StatusBadGateway, ge.Code, "SATUSEHAT tidak dapat memproses verifikasi saat ini. Periksa koneksi SATUSEHAT atau coba lagi.")
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "not_found", "Data tidak ditemukan di fasilitas ini.")
	case errors.Is(err, domain.ErrNotConnected):
		httpx.Error(w, http.StatusConflict, "satusehat_not_connected", "Koneksi SATUSEHAT belum disimpan.")
	case errors.Is(err, domain.ErrNoEncryptionKey):
		httpx.Error(w, http.StatusServiceUnavailable, "encryption_not_configured", "Penyimpanan kredensial SATUSEHAT belum dikonfigurasi di server.")
	default:
		slog.Error("satusehat request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}

func stamp(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

func view(v service.View) map[string]any {
	if !v.Connected {
		return map[string]any{"connected": false, "enabled": false, "queue": map[string]int{"pending": 0, "sent": 0, "failed": 0}, "failures": []any{}, "recent": []any{}}
	}
	fs := make([]map[string]any, 0, len(v.Failures))
	for _, f := range v.Failures {
		fs = append(fs, map[string]any{"id": f.ID, "appointment_id": f.AppointmentID, "code": f.Code, "attempts": f.Attempts, "at": f.At.UTC().Format(time.RFC3339)})
	}
	rs := make([]map[string]any, 0, len(v.Recent))
	for _, r := range v.Recent {
		rs = append(rs, map[string]any{"appointment_id": r.AppointmentID, "encounter_id": r.EncounterID, "at": r.At.UTC().Format(time.RFC3339)})
	}
	return map[string]any{
		"connected": true, "organization_id": v.OrganizationID, "client_id": v.ClientID, "has_secret": true, "enabled": v.Enabled,
		"enabled_since": stamp(v.EnabledSince), "last_check_at": stamp(v.LastCheckAt), "last_check_ok": v.LastCheckOK,
		"queue":    map[string]int{"pending": v.Queue.Pending, "sent": v.Queue.Sent, "failed": v.Queue.Failed},
		"failures": fs, "recent": rs,
	}
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.View(r.Context(), principal(r))
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, view(v))
}

func (h *Handler) put(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OrganizationID string `json:"organization_id"`
		ClientID       string `json:"client_id"`
		ClientSecret   string `json:"client_secret"`
		Enabled        bool   `json:"enabled"`
	}
	if err := httpx.DecodeJSON(w, r, &body); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan bukan JSON yang valid.")
		return
	}
	v, err := h.svc.Save(r.Context(), principal(r), service.Input{OrganizationID: body.OrganizationID, ClientID: body.ClientID, ClientSecret: body.ClientSecret, Enabled: body.Enabled})
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, view(v))
}

func (h *Handler) test(w http.ResponseWriter, r *http.Request) {
	code, err := h.svc.Test(r.Context(), principal(r))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"ok": code == "", "code": code})
}

func (h *Handler) retry(w http.ResponseWriter, r *http.Request) {
	n, err := h.svc.Retry(r.Context(), principal(r))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]int{"requeued": n})
}

func (h *Handler) sync(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.SyncNow(r.Context(), principal(r))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]int{"queued": res.Queued, "sent": res.Sent, "failed": res.Failed, "retrying": res.Retrying})
}

func (h *Handler) practitioners(w http.ResponseWriter, r *http.Request) {
	ps, err := h.svc.Practitioners(r.Context(), principal(r))
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]map[string]any, 0, len(ps))
	for _, p := range ps {
		out = append(out, map[string]any{"user_id": p.UserID, "name": p.Name, "has_nik": p.HasNIK, "ihs_number": p.IHS})
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) savePractitioner(w http.ResponseWriter, r *http.Request) {
	var body struct {
		NIK string `json:"nik"`
	}
	if err := httpx.DecodeJSON(w, r, &body); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan bukan JSON yang valid.")
		return
	}
	if err := h.svc.SavePractitionerNIK(r.Context(), principal(r), r.PathValue("userId"), body.NIK); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) kyc(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PatientID string `json:"patient_id"`
	}
	if err := httpx.DecodeJSON(w, r, &body); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan bukan JSON yang valid.")
		return
	}
	k, err := h.svc.StartKYC(r.Context(), principal(r), body.PatientID)
	if err != nil {
		fail(w, err)
		return
	}
	var exp *string
	if !k.Expires.IsZero() {
		e := k.Expires.UTC().Format(time.RFC3339)
		exp = &e
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, map[string]any{"patient_name": k.PatientName, "ihs_number": k.IHS, "challenge_code": k.Code, "challenge_expires_at": exp, "validation_url": k.URL})
}
