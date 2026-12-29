// Package facilitieshttp exposes facilities, team and invites over HTTP.
package facilitieshttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/sangmul/medikmu-backend/internal/facilities/domain"
	"github.com/sangmul/medikmu-backend/internal/facilities/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Facilities is the subset of the service the HTTP layer needs.
type Facilities interface {
	CreateFacility(ctx context.Context, who authctx.Principal, in service.FacilityInput) (domain.Facility, error)
	Current(ctx context.Context, who authctx.Principal) (domain.Facility, error)
	UpdateCurrent(ctx context.Context, who authctx.Principal, in service.FacilityInput) (domain.Facility, error)
	Team(ctx context.Context, who authctx.Principal) ([]domain.Member, error)
	RemoveMember(ctx context.Context, who authctx.Principal, userID string) error
	Invite(ctx context.Context, who authctx.Principal, email, role string) (service.InviteResult, error)
	Invites(ctx context.Context, who authctx.Principal) ([]domain.Invite, error)
	RevokeInvite(ctx context.Context, who authctx.Principal, id string) error
	ResendInvite(ctx context.Context, who authctx.Principal, id string) (service.InviteResult, error)
	AcceptInvite(ctx context.Context, who authctx.Principal, token string, creds *domain.Credentials) (domain.Invite, error)
	PreviewInvite(ctx context.Context, token string) (service.InvitePreview, error)
	Settings(ctx context.Context, who authctx.Principal) (domain.Settings, error)
	UpdateSettings(ctx context.Context, who authctx.Principal, in domain.Settings) (domain.Settings, error)
	PatchSettings(ctx context.Context, who authctx.Principal, p domain.SettingsPatch) (domain.Settings, error)
}

// Handler serves the facilities endpoints.
type Handler struct {
	svc          Facilities
	verify       httpx.TokenVerifier
	previewLimit func(http.Handler) http.Handler // per-client limit on the unauthenticated invite preview; nil = none
}

// Option customizes a Handler.
type Option func(*Handler)

// WithPreviewRateLimit limits GET /invites/preview, which needs no sign-in.
func WithPreviewRateLimit(mw func(http.Handler) http.Handler) Option {
	return func(h *Handler) { h.previewLimit = mw }
}

// New returns a Handler. verify authenticates access tokens.
func New(svc Facilities, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the routes. Role and facility checks live in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(pattern string, f http.HandlerFunc) { mux.Handle(pattern, auth(f)) }

	route("POST /api/v1/facilities", h.createFacility)
	route("GET /api/v1/facilities/current", h.current)
	route("PUT /api/v1/facilities/current", h.updateCurrent)
	route("GET /api/v1/facilities/current/settings", h.settings)
	route("PUT /api/v1/facilities/current/settings", h.updateSettings)
	route("PATCH /api/v1/facilities/current/settings", h.patchSettings)
	route("GET /api/v1/team", h.team)
	route("DELETE /api/v1/team/{userId}", h.removeMember)
	route("POST /api/v1/invites", h.createInvite)
	route("GET /api/v1/invites", h.listInvites)
	route("DELETE /api/v1/invites/{id}", h.revokeInvite)
	route("POST /api/v1/invites/{id}/resend", h.resendInvite)
	route("POST /api/v1/invites/accept", h.acceptInvite)
	var preview http.Handler = http.HandlerFunc(h.previewInvite)
	if h.previewLimit != nil {
		preview = h.previewLimit(preview)
	}
	mux.Handle("GET /api/v1/invites/preview", preview)
}

// --- bodies (mirror api/openapi.yaml) ---

type personInCharge struct {
	Name      string `json:"name"`
	SIPNumber string `json:"sip_number"`
}

type adminContact struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

type documentBody struct {
	Kind   string `json:"kind"`
	FileID string `json:"file_id"`
}

// facilityRequest serves both create and update; fields that do not apply to the operation are ignored by the service
// only where the spec says so (kind and clinic_class are checked, not changed, on update).
type facilityRequest struct {
	Name                  string         `json:"name"`
	Kind                  string         `json:"kind"`
	ClinicClass           string         `json:"clinic_class"`
	Phone                 string         `json:"phone"`
	Email                 string         `json:"email"`
	Address               string         `json:"address"`
	City                  string         `json:"city"`
	PostalCode            string         `json:"postal_code"`
	OperatingPermitNumber string         `json:"operating_permit_number"`
	PersonInCharge        personInCharge `json:"person_in_charge"`
	Services              []string       `json:"services"`
	LogoFileID            *string        `json:"logo_file_id"`
	Timezone              string         `json:"timezone"`
	Specialties           []string       `json:"specialties"`
	FacilityCode          string         `json:"facility_code"`
	HospitalClass         string         `json:"hospital_class"`
	Beds                  *int           `json:"beds"` // nil: absent (update keeps the stored count)
	Departments           []string       `json:"departments"`
	AdminContact          adminContact   `json:"admin_contact"`
	SIANumber             string         `json:"sia_number"`
	APJName               string         `json:"apj_name"`
	Documents             []documentBody `json:"documents"`
}

func (r facilityRequest) input() service.FacilityInput {
	in := service.FacilityInput{
		Timezone: r.Timezone,
		Name:     r.Name, Kind: r.Kind, ClinicClass: r.ClinicClass, Phone: r.Phone, Email: r.Email, Address: r.Address,
		City: r.City, PostalCode: r.PostalCode, OperatingPermitNumber: r.OperatingPermitNumber,
		PICName: r.PersonInCharge.Name, PICSIPNumber: r.PersonInCharge.SIPNumber, Services: r.Services,
		Specialties: r.Specialties, FacilityCode: r.FacilityCode, HospitalClass: r.HospitalClass,
		Departments: r.Departments, AdminContactName: r.AdminContact.Name, AdminContactEmail: r.AdminContact.Email,
		SIANumber: r.SIANumber, APJName: r.APJName,
	}
	if r.Beds != nil {
		in.Beds, in.BedsSet = *r.Beds, true
	}
	if r.LogoFileID != nil {
		in.LogoFileID = *r.LogoFileID
	}
	for _, d := range r.Documents {
		in.Documents = append(in.Documents, domain.Document{Kind: d.Kind, FileID: d.FileID})
	}
	return in
}

type facilityResponse struct {
	ID                    string         `json:"id"`
	Name                  string         `json:"name"`
	Kind                  string         `json:"kind"`
	ClinicClass           *string        `json:"clinic_class"`
	Phone                 string         `json:"phone"`
	Email                 string         `json:"email"`
	Address               string         `json:"address"`
	City                  string         `json:"city"`
	PostalCode            string         `json:"postal_code"`
	OperatingPermitNumber string         `json:"operating_permit_number"`
	PersonInCharge        personInCharge `json:"person_in_charge"`
	Services              []string       `json:"services"`
	Specialties           []string       `json:"specialties"`
	FacilityCode          string         `json:"facility_code"`
	HospitalClass         string         `json:"hospital_class"`
	Beds                  int            `json:"beds"`
	Departments           []string       `json:"departments"`
	AdminContact          adminContact   `json:"admin_contact"`
	SIANumber             string         `json:"sia_number"`
	APJName               string         `json:"apj_name"`
	LogoFileID            *string        `json:"logo_file_id"`
	LogoURL               *string        `json:"logo_url"`
	VerificationStatus    string         `json:"verification_status"`
	Timezone              string         `json:"timezone"`
	Documents             []documentBody `json:"documents"`
	CreatedAt             string         `json:"created_at"`
	UpdatedAt             string         `json:"updated_at"`
}

type paymentBody struct {
	Cash      bool `json:"cash"`
	QRIS      bool `json:"qris"`
	Card      bool `json:"card"`
	BPJS      bool `json:"bpjs"`
	Insurance bool `json:"insurance"`
}

type settingsBody struct {
	PharmacyBilling    string `json:"pharmacy_billing"`
	PharmacistRequired bool   `json:"pharmacist_required"`
	// AcceptsPrescriptions is a pointer so that a client that does not know the field keeps the saved value.
	AcceptsPrescriptions *bool       `json:"accepts_prescriptions"`
	AcceptedPayments     paymentBody `json:"accepted_payments"`
	UpdatedAt            string      `json:"updated_at,omitempty"`
}

type memberResponse struct {
	UserID   string   `json:"user_id"`
	FullName string   `json:"full_name"`
	Email    string   `json:"email"`
	Role     string   `json:"role"`
	Roles    []string `json:"roles"`
	JoinedAt string   `json:"joined_at"`
}

type inviteRequest struct {
	Email string `json:"email"`
	Role  string `json:"role"`
}

type inviteResponse struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	Role      string `json:"role"`
	ExpiresAt string `json:"expires_at"`
	CreatedAt string `json:"created_at"`
}

type createdInviteResponse struct {
	inviteResponse
	// Token is shown once. Share it with the invitee; only its hash is stored.
	Token     string `json:"token"`
	EmailSent bool   `json:"email_sent"`
}

type acceptRequest struct {
	Token       string `json:"token"`
	Credentials *struct {
		STRNumber  string `json:"str_number"`
		STRExpiry  string `json:"str_expiry"`
		SIPNumber  string `json:"sip_number"`
		SIPExpiry  string `json:"sip_expiry"`
		STRANumber string `json:"stra_number"`
		SIPANumber string `json:"sipa_number"`
		SIPAExpiry string `json:"sipa_expiry"`
	} `json:"credentials"`
}

type acceptResponse struct {
	FacilityID string `json:"facility_id"`
	Role       string `json:"role"`
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func nilIfEmpty(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func orEmptyList(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func toFacility(f domain.Facility) facilityResponse {
	docs := make([]documentBody, 0, len(f.Documents))
	for _, d := range f.Documents {
		docs = append(docs, documentBody{Kind: d.Kind, FileID: d.FileID})
	}
	return facilityResponse{ID: f.ID, Name: f.Name, Kind: f.Kind, ClinicClass: nilIfEmpty(f.ClinicClass), Phone: f.Phone,
		Email: f.Email, Address: f.Address, City: f.City, PostalCode: f.PostalCode, OperatingPermitNumber: f.OperatingPermitNumber,
		PersonInCharge: personInCharge{Name: f.PICName, SIPNumber: f.PICSIPNumber},
		Services:       orEmptyList(f.Services), Specialties: orEmptyList(f.Specialties), FacilityCode: f.FacilityCode,
		HospitalClass: f.HospitalClass, Beds: f.Beds, Departments: orEmptyList(f.Departments),
		AdminContact: adminContact{Name: f.AdminContactName, Email: f.AdminContactEmail},
		SIANumber:    f.SIANumber, APJName: f.APJName, LogoFileID: nilIfEmpty(f.LogoFileID), LogoURL: nilIfEmpty(f.LogoURL),
		VerificationStatus: f.VerificationStatus, Timezone: f.Timezone, Documents: docs,
		CreatedAt: rfc3339(f.CreatedAt), UpdatedAt: rfc3339(f.UpdatedAt)}
}

func toSettings(s domain.Settings) settingsBody {
	p := s.AcceptedPayments
	accepts := s.AcceptsPrescriptions
	b := settingsBody{PharmacyBilling: s.PharmacyBilling, PharmacistRequired: s.PharmacistRequired, AcceptsPrescriptions: &accepts,
		AcceptedPayments: paymentBody{Cash: p.Cash, QRIS: p.QRIS, Card: p.Card, BPJS: p.BPJS, Insurance: p.Insurance}}
	if !s.UpdatedAt.IsZero() {
		b.UpdatedAt = rfc3339(s.UpdatedAt)
	}
	return b
}

func toInvite(i domain.Invite) inviteResponse {
	return inviteResponse{ID: i.ID, Email: i.Email, Role: i.Role, ExpiresAt: rfc3339(i.ExpiresAt), CreatedAt: rfc3339(i.CreatedAt)}
}

// --- handlers ---

func (h *Handler) createFacility(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req facilityRequest
	if !decode(w, r, &req) {
		return
	}
	f, err := h.svc.CreateFacility(r.Context(), who, req.input())
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/facilities/current")
	write(w, http.StatusCreated, toFacility(f))
}

func (h *Handler) current(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	f, err := h.svc.Current(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusOK, toFacility(f))
}

func (h *Handler) updateCurrent(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req facilityRequest
	if !decode(w, r, &req) {
		return
	}
	f, err := h.svc.UpdateCurrent(r.Context(), who, req.input())
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusOK, toFacility(f))
}

func (h *Handler) settings(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	st, err := h.svc.Settings(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusOK, toSettings(st))
}

func (h *Handler) updateSettings(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req settingsBody
	if !decode(w, r, &req) {
		return
	}
	p := req.AcceptedPayments
	accepts := false
	if req.AcceptsPrescriptions != nil {
		accepts = *req.AcceptsPrescriptions
	} else if cur, err := h.svc.Settings(r.Context(), who); err == nil {
		accepts = cur.AcceptsPrescriptions
	}
	st, err := h.svc.UpdateSettings(r.Context(), who, domain.Settings{PharmacyBilling: req.PharmacyBilling,
		PharmacistRequired: req.PharmacistRequired, AcceptsPrescriptions: accepts,
		AcceptedPayments: domain.PaymentMethods{Cash: p.Cash, QRIS: p.QRIS, Card: p.Card, BPJS: p.BPJS, Insurance: p.Insurance}})
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusOK, toSettings(st))
}

type paymentPatchBody struct {
	Cash      *bool `json:"cash"`
	QRIS      *bool `json:"qris"`
	Card      *bool `json:"card"`
	BPJS      *bool `json:"bpjs"`
	Insurance *bool `json:"insurance"`
}

type settingsPatchBody struct {
	PharmacyBilling      *string           `json:"pharmacy_billing"`
	PharmacistRequired   *bool             `json:"pharmacist_required"`
	AcceptsPrescriptions *bool             `json:"accepts_prescriptions"`
	AcceptedPayments     *paymentPatchBody `json:"accepted_payments"`
}

func (h *Handler) patchSettings(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req settingsPatchBody
	if !decode(w, r, &req) {
		return
	}
	p := domain.SettingsPatch{PharmacyBilling: req.PharmacyBilling, PharmacistRequired: req.PharmacistRequired,
		AcceptsPrescriptions: req.AcceptsPrescriptions}
	if a := req.AcceptedPayments; a != nil {
		p.PayCash, p.PayQRIS, p.PayCard, p.PayBPJS, p.PayInsured = a.Cash, a.QRIS, a.Card, a.BPJS, a.Insurance
	}
	st, err := h.svc.PatchSettings(r.Context(), who, p)
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusOK, toSettings(st))
}

func (h *Handler) team(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	members, err := h.svc.Team(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := make([]memberResponse, 0, len(members))
	for _, m := range members {
		out = append(out, memberResponse{UserID: m.UserID, FullName: m.FullName, Email: m.Email, Role: m.Role, Roles: rolesOf(m), JoinedAt: rfc3339(m.JoinedAt)})
	}
	write(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) removeMember(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.RemoveMember(r.Context(), who, r.PathValue("userId")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) createInvite(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req inviteRequest
	if !decode(w, r, &req) {
		return
	}
	res, err := h.svc.Invite(r.Context(), who, req.Email, req.Role)
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusCreated, createdInviteResponse{inviteResponse: toInvite(res.Invite), Token: res.Token, EmailSent: res.EmailSent})
}

func (h *Handler) resendInvite(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	res, err := h.svc.ResendInvite(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusOK, createdInviteResponse{inviteResponse: toInvite(res.Invite), Token: res.Token, EmailSent: res.EmailSent})
}

func (h *Handler) listInvites(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	invites, err := h.svc.Invites(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := make([]inviteResponse, 0, len(invites))
	for _, i := range invites {
		out = append(out, toInvite(i))
	}
	write(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) revokeInvite(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.RevokeInvite(r.Context(), who, r.PathValue("id")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) acceptInvite(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req acceptRequest
	if !decode(w, r, &req) {
		return
	}
	var creds *domain.Credentials
	if c := req.Credentials; c != nil {
		creds = &domain.Credentials{STRNumber: c.STRNumber, STRExpiry: c.STRExpiry, SIPNumber: c.SIPNumber, SIPExpiry: c.SIPExpiry,
			STRANumber: c.STRANumber, SIPANumber: c.SIPANumber, SIPAExpiry: c.SIPAExpiry}
	}
	inv, err := h.svc.AcceptInvite(r.Context(), who, req.Token, creds)
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusOK, acceptResponse{FacilityID: inv.FacilityID, Role: inv.Role})
}

type invitePreviewResponse struct {
	Valid        bool   `json:"valid"`
	Role         string `json:"role,omitempty"`
	FacilityName string `json:"facility_name,omitempty"`
	EmailHint    string `json:"email_hint,omitempty"`
}

func (h *Handler) previewInvite(w http.ResponseWriter, r *http.Request) {
	p, err := h.svc.PreviewInvite(r.Context(), r.URL.Query().Get("token"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusOK, invitePreviewResponse{Valid: p.Valid, Role: p.Role, FacilityName: p.FacilityName, EmailHint: p.EmailHint})
}

// --- helpers ---

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := httpx.DecodeJSON(w, r, dst); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return false
	}
	return true
}

// write sends JSON that may contain invite tokens or staff emails: never cache it.
func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		code := ve.Code
		if code == "" {
			code = "validation_failed"
		}
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, code, "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrFileNotFound):
		httpx.Error(w, http.StatusNotFound, "file_not_found", "Berkas tidak ditemukan atau belum siap.")
	case errors.Is(err, domain.ErrLimitReached):
		httpx.Error(w, http.StatusConflict, "facility_limit", "Batas jumlah fasilitas per akun tercapai.")
	case errors.Is(err, domain.ErrLastAdmin):
		httpx.Error(w, http.StatusConflict, "last_admin", "Admin terakhir tidak dapat dihapus. Tambahkan admin lain dulu.")
	case errors.Is(err, domain.ErrAlreadyMember):
		httpx.Error(w, http.StatusConflict, "already_member", "Sudah menjadi anggota fasilitas ini.")
	case errors.Is(err, domain.ErrInvitePending):
		httpx.Error(w, http.StatusConflict, "invite_pending", "Undangan untuk email ini masih aktif.")
	case errors.Is(err, domain.ErrInviteNotFound):
		httpx.Error(w, http.StatusNotFound, "invite_not_found", "Undangan tidak ditemukan.")
	case errors.Is(err, domain.ErrInviteNotPending):
		httpx.Error(w, http.StatusConflict, "invite_not_pending", "Undangan sudah dipakai atau dibatalkan.")
	case errors.Is(err, domain.ErrResendLimit):
		w.Header().Set("Retry-After", "3600")
		httpx.Error(w, http.StatusTooManyRequests, "too_many_requests", "Undangan sudah dikirim ulang 3 kali hari ini. Coba lagi besok.")
	case errors.Is(err, domain.ErrInviteInvalid):
		httpx.Error(w, http.StatusBadRequest, "invite_invalid", "Undangan tidak valid, sudah dipakai, atau kedaluwarsa.")
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "not_found", "Data tidak ditemukan.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("facilities request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}

// rolesOf is the member's roles, never null: a store without the list gives the one role.
func rolesOf(m domain.Member) []string {
	if len(m.Roles) > 0 {
		return m.Roles
	}
	return []string{m.Role}
}
