// Package settingshttp exposes the practitioner profile, call settings and connected apps over HTTP.
package settingshttp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/settings/domain"
	"github.com/sangmul/medikmu-backend/internal/settings/service"
)

// Settings is the subset of the service the HTTP layer needs.
type Settings interface {
	Practitioner(ctx context.Context, who authctx.Principal) (service.PractitionerView, error)
	UpdatePractitioner(ctx context.Context, who authctx.Principal, in domain.ProfileUpdate) (service.PractitionerView, error)
	CallSettings(ctx context.Context, who authctx.Principal) (domain.CallSettings, error)
	SaveCallSettings(ctx context.Context, who authctx.Principal, in domain.CallSettings) (domain.CallSettings, error)
	ResetCallSettings(ctx context.Context, who authctx.Principal) (domain.CallSettings, error)
	Integrations(ctx context.Context, who authctx.Principal) ([]service.Integration, error)
	SetIntegration(ctx context.Context, who authctx.Principal, key string, connected bool) (service.Integration, error)
}

// Handler serves the settings endpoints.
type Handler struct {
	svc    Settings
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Settings, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the routes. Role and facility checks live in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(pattern string, f http.HandlerFunc) { mux.Handle(pattern, auth(f)) }
	route("GET /api/v1/me/practitioner", h.getPractitioner)
	route("PUT /api/v1/me/practitioner", h.putPractitioner)
	route("GET /api/v1/me/call-settings", h.getCall)
	route("PUT /api/v1/me/call-settings", h.putCall)
	route("DELETE /api/v1/me/call-settings", h.deleteCall)
	route("GET /api/v1/integrations", h.listIntegrations)
	route("PUT /api/v1/integrations/{key}", h.putIntegration)
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func rfc3339(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// optStr is a JSON string that remembers whether the key was present: absent keeps, null or "" clears.
type optStr struct {
	set bool
	val *string
}

func (o *optStr) UnmarshalJSON(b []byte) error {
	o.set = true
	return json.Unmarshal(b, &o.val)
}

func (o optStr) opt() domain.Opt {
	if !o.set || o.val == nil {
		return domain.Opt{Set: o.set}
	}
	return domain.Opt{Set: true, Value: *o.val}
}

// --- practitioner ---

type credentialsBody struct {
	STRNumber  optStr `json:"str_number"`
	STRExpiry  optStr `json:"str_expiry"`
	SIPNumber  optStr `json:"sip_number"`
	SIPExpiry  optStr `json:"sip_expiry"`
	STRANumber optStr `json:"stra_number"`
	STRAExpiry optStr `json:"stra_expiry"`
	SIPANumber optStr `json:"sipa_number"`
	SIPAExpiry optStr `json:"sipa_expiry"`
}

type practitionerBody struct {
	Specialty   *string          `json:"specialty"`
	Title       string           `json:"title"`
	Bio         string           `json:"bio"`
	PhotoFileID optStr           `json:"photo_file_id"`
	Credentials *credentialsBody `json:"credentials"`
}

func practitionerJSON(v service.PractitionerView) map[string]any {
	c := v.Credentials
	return map[string]any{
		"user_id": v.UserID, "facility_id": v.FacilityID, "full_name": v.FullName,
		"specialty": v.Specialty, "title": v.Title, "bio": v.Bio,
		"photo_file_id": nilIfEmpty(v.PhotoFileID), "photo_url": nilIfEmpty(v.PhotoURL),
		"credentials": map[string]any{
			"str_number": nilIfEmpty(c.STRNumber), "str_expiry": nilIfEmpty(c.STRExpiry),
			"sip_number": nilIfEmpty(c.SIPNumber), "sip_expiry": nilIfEmpty(c.SIPExpiry),
			"stra_number": nilIfEmpty(c.STRANumber), "stra_expiry": nilIfEmpty(c.STRAExpiry),
			"sipa_number": nilIfEmpty(c.SIPANumber), "sipa_expiry": nilIfEmpty(c.SIPAExpiry),
		},
		"licence_verified": v.LicenceVerifiedAt != nil, "licence_verified_at": rfc3339(v.LicenceVerifiedAt),
	}
}

func (h *Handler) getPractitioner(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.svc.Practitioner(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, practitionerJSON(v))
}

func (h *Handler) putPractitioner(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req practitionerBody
	if !decode(w, r, &req) {
		return
	}
	if req.Specialty == nil {
		writeError(w, r, &domain.ValidationError{Fields: map[string]string{"specialty": "wajib diisi"}})
		return
	}
	in := domain.ProfileUpdate{Specialty: *req.Specialty, Title: req.Title, Bio: req.Bio, Photo: req.PhotoFileID.opt()}
	if c := req.Credentials; c != nil {
		in.Credentials = domain.CredentialsPatch{
			STRNumber: c.STRNumber.opt(), STRExpiry: c.STRExpiry.opt(), SIPNumber: c.SIPNumber.opt(), SIPExpiry: c.SIPExpiry.opt(),
			STRANumber: c.STRANumber.opt(), STRAExpiry: c.STRAExpiry.opt(), SIPANumber: c.SIPANumber.opt(), SIPAExpiry: c.SIPAExpiry.opt(),
		}
	}
	v, err := h.svc.UpdatePractitioner(r.Context(), who, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, practitionerJSON(v))
}

// --- call settings ---

type callBody struct {
	Speech *string  `json:"speech"`
	Screen string   `json:"screen"`
	Room   string   `json:"room"`
	Repeat *float64 `json:"repeat"`
	Rate   *float64 `json:"rate"`
	Voice  string   `json:"voice"`
}

func callJSON(c domain.CallSettings) map[string]any {
	return map[string]any{"speech": c.Speech, "screen": c.Screen, "room": c.Room, "repeat": c.Repeat, "rate": c.Rate, "voice": c.Voice}
}

func (h *Handler) getCall(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	c, err := h.svc.CallSettings(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, callJSON(c))
}

func (h *Handler) putCall(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req callBody
	if !decode(w, r, &req) {
		return
	}
	missing := map[string]string{}
	if req.Speech == nil {
		missing["speech"] = "wajib diisi"
	}
	if req.Repeat == nil {
		missing["repeat"] = "wajib diisi"
	} else if *req.Repeat != math.Trunc(*req.Repeat) {
		missing["repeat"] = "bilangan bulat 1-5"
	}
	if req.Rate == nil {
		missing["rate"] = "wajib diisi"
	}
	if len(missing) > 0 {
		writeError(w, r, &domain.ValidationError{Fields: missing})
		return
	}
	c, err := h.svc.SaveCallSettings(r.Context(), who, domain.CallSettings{Speech: *req.Speech, Screen: req.Screen, Room: req.Room,
		Repeat: int(*req.Repeat), Rate: *req.Rate, Voice: req.Voice})
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, callJSON(c))
}

func (h *Handler) deleteCall(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	c, err := h.svc.ResetCallSettings(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, callJSON(c))
}

// --- integrations ---

func integrationJSON(i service.Integration) map[string]any {
	status := "available"
	if i.Connected {
		status = "active"
	}
	return map[string]any{"key": i.Key, "name": i.Name, "description": i.Description, "scope": i.Scope, "can": i.Can, "launched": i.Launched,
		"connected": i.Connected, "connected_at": rfc3339(i.ConnectedAt), "status": status}
}

func (h *Handler) listIntegrations(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	list, err := h.svc.Integrations(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, i := range list {
		out = append(out, integrationJSON(i))
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) putIntegration(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Connected *bool `json:"connected"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Connected == nil {
		writeError(w, r, &domain.ValidationError{Fields: map[string]string{"connected": "wajib diisi"}})
		return
	}
	i, err := h.svc.SetIntegration(r.Context(), who, r.PathValue("key"), *req.Connected)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, integrationJSON(i))
}

// --- helpers ---

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := httpx.DecodeJSON(w, r, dst); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return false
	}
	return true
}

// noStore keeps account data out of shared caches.
func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

// writeError maps domain errors to the standard envelope. Unknown errors are logged and returned as 500 without detail.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		code := "validation_failed"
		if ve.Code != "" {
			code = ve.Code
		}
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, code, "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrFileNotFound):
		httpx.Error(w, http.StatusNotFound, "file_not_found", "Berkas tidak ditemukan.")
	case errors.Is(err, domain.ErrIntegrationNotFound):
		httpx.Error(w, http.StatusNotFound, "integration_not_found", "Aplikasi tidak ditemukan.")
	case errors.Is(err, domain.ErrIntegrationClosed):
		httpx.Error(w, http.StatusConflict, "integration_unavailable", "Aplikasi ini belum tersedia.")
	default:
		slog.Error("settings request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}
