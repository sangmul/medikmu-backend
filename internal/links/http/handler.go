// Package linkshttp exposes the links module: the patient app's patient-links endpoints and the front desk's link
// endpoints.
package linkshttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/links/domain"
	"github.com/sangmul/medikmu-backend/internal/links/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Links is the subset of the links service the HTTP layer needs.
type Links interface {
	Claim(ctx context.Context, who authctx.Principal, memberID string, in service.ClaimInput) (domain.View, error)
	List(ctx context.Context, who authctx.Principal, memberID string) ([]domain.View, error)
	Unlink(ctx context.Context, who authctx.Principal, memberID, linkID string) error
	UnlinkPatient(ctx context.Context, who authctx.Principal, patientID string) error
	CreateCode(ctx context.Context, who authctx.Principal, patientID string) (service.Code, error)
	LinkAppointment(ctx context.Context, who authctx.Principal, appointmentID string, in service.LinkAppointmentInput) (service.LinkResult, error)
}

// Handler serves the links endpoints.
type Handler struct {
	svc    Links
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Links, verify httpx.TokenVerifier) *Handler { return &Handler{svc: svc, verify: verify} }

// Mount registers the routes. Authorization lives in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(pattern string, f http.HandlerFunc) { mux.Handle(pattern, auth(f)) }
	route("POST /api/v1/family-members/{id}/patient-links", h.claim)
	route("GET /api/v1/family-members/{id}/patient-links", h.list)
	route("DELETE /api/v1/family-members/{id}/patient-links/{linkId}", h.unlink)
	route("POST /api/v1/appointments/{id}/link-patient", h.linkAppointment)
	route("POST /api/v1/patients/{id}/link-codes", h.createCode)
	route("DELETE /api/v1/patients/{id}/link", h.unlinkPatient)
}

type facilityBody struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address,omitempty"`
}

type linkBody struct {
	ID             string       `json:"id"`
	FamilyMemberID string       `json:"family_member_id,omitempty"`
	Facility       facilityBody `json:"facility"`
	MRN            string       `json:"mrn"`
	Status         string       `json:"status"`
	CreatedVia     string       `json:"created_via"`
	LinkedAt       string       `json:"linked_at"`
}

func toBody(v domain.View, withAddress bool) linkBody {
	f := facilityBody{ID: v.FacilityID, Name: v.FacilityName}
	if withAddress {
		f.Address = v.FacilityAddress
	}
	return linkBody{ID: v.ID, Facility: f, MRN: v.MRN, Status: v.Status, CreatedVia: v.CreatedVia, LinkedAt: v.CreatedAt.UTC().Format(time.RFC3339)}
}

func (h *Handler) claim(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		FacilityID   string `json:"facility_id"`
		MRN          string `json:"mrn"`
		BirthDate    string `json:"birth_date"`
		Verification struct {
			Method string `json:"method"`
			Value  string `json:"value"`
		} `json:"verification"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	v, err := h.svc.Claim(r.Context(), who, r.PathValue("id"), service.ClaimInput{FacilityID: req.FacilityID, MRN: req.MRN, BirthDate: req.BirthDate,
		Method: req.Verification.Method, Value: req.Verification.Value})
	if err != nil {
		writeError(w, err)
		return
	}
	b := toBody(v, false)
	b.FamilyMemberID = v.FamilyMemberID
	respond(w, http.StatusCreated, b)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	views, err := h.svc.List(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]linkBody, len(views))
	for i, v := range views {
		data[i] = toBody(v, true)
	}
	respond(w, http.StatusOK, map[string]any{"data": data})
}

func (h *Handler) unlink(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.Unlink(r.Context(), who, r.PathValue("id"), r.PathValue("linkId")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) unlinkPatient(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.UnlinkPatient(r.Context(), who, r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) createCode(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	c, err := h.svc.CreateCode(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusCreated, map[string]string{"code": c.Code, "expires_at": c.ExpiresAt.UTC().Format(time.RFC3339)})
}

type createPatientBody struct {
	FullName         string   `json:"full_name"`
	Sex              string   `json:"sex"`
	BirthDate        string   `json:"birth_date"`
	BirthPlace       string   `json:"birth_place"`
	NIK              string   `json:"nik"`
	GuardianName     string   `json:"guardian_name"`
	GuardianRelation string   `json:"guardian_relation"`
	Phone            string   `json:"phone"`
	Email            string   `json:"email"`
	Address          string   `json:"address"`
	PaymentType      string   `json:"payment_type"`
	BPJSNumber       string   `json:"bpjs_number"`
	Allergies        []string `json:"allergies"`
	Conditions       []string `json:"conditions"`
	Notes            string   `json:"notes"`
	Consent          bool     `json:"consent"`
}

func (h *Handler) linkAppointment(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		PatientID string             `json:"patient_id"`
		Consent   bool               `json:"consent"`
		Create    *createPatientBody `json:"create"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	in := service.LinkAppointmentInput{PatientID: req.PatientID, Consent: req.Consent}
	if c := req.Create; c != nil {
		in.Consent = c.Consent // the consent of the new record covers the link too
		in.Create = &domain.PatientInput{FullName: c.FullName, Sex: c.Sex, BirthDate: c.BirthDate, BirthPlace: c.BirthPlace, NIK: c.NIK,
			GuardianName: c.GuardianName, GuardianRelation: c.GuardianRelation, Phone: c.Phone, Email: c.Email, Address: c.Address,
			PaymentType: c.PaymentType, BPJSNumber: c.BPJSNumber, Allergies: c.Allergies, Conditions: c.Conditions, Notes: c.Notes}
	}
	res, err := h.svc.LinkAppointment(r.Context(), who, r.PathValue("id"), in)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, map[string]string{"appointment_id": res.AppointmentID, "patient_id": res.PatientID, "link_id": res.LinkID})
}

// respond writes a body about who may read whose records: never cached.
func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	var rl *domain.RateLimitedError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.As(err, &rl):
		w.Header().Set("Retry-After", strconv.Itoa(int(rl.RetryAfter.Seconds())+1))
		httpx.Error(w, http.StatusTooManyRequests, "rate_limited", "Terlalu banyak percobaan. Coba lagi nanti.")
	case errors.Is(err, domain.ErrLinkNotFound):
		httpx.Error(w, http.StatusNotFound, "link_not_found", "Data pasien tidak ditemukan atau verifikasi tidak cocok.")
	case errors.Is(err, domain.ErrFamilyMemberNotFound):
		httpx.Error(w, http.StatusNotFound, "family_member_not_found", "Anggota keluarga tidak ditemukan.")
	case errors.Is(err, domain.ErrPatientNotFound):
		httpx.Error(w, http.StatusNotFound, "patient_not_found", "Pasien tidak ditemukan.")
	case errors.Is(err, domain.ErrAppointmentNotFound):
		httpx.Error(w, http.StatusNotFound, "not_found", "Data tidak ditemukan.")
	case errors.Is(err, domain.ErrPatientAlreadyLinked):
		httpx.Error(w, http.StatusConflict, "patient_already_linked", "Rekam pasien ini sudah terhubung ke akun lain. Hubungi klinik.")
	case errors.Is(err, domain.ErrLinkExists):
		httpx.Error(w, http.StatusConflict, "link_exists", "Anggota keluarga ini sudah terhubung ke klinik tersebut.")
	case errors.Is(err, domain.ErrOtherPatient):
		httpx.Error(w, http.StatusConflict, "patient_already_linked", "Kunjungan ini sudah terhubung ke pasien lain.")
	case errors.Is(err, domain.ErrConsentRequired):
		httpx.Error(w, http.StatusUnprocessableEntity, "consent_required", "Persetujuan pasien atau wali wajib.")
	case errors.Is(err, domain.ErrNoFamilyMember):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"appointment_id": "bukan pemesanan dari aplikasi pasien"})
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("links request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
