// Package doctorshttp exposes the doctors module over HTTP.
package doctorshttp

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/doctors/domain"
	"github.com/sangmul/medikmu-backend/internal/doctors/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Doctors is the subset of the doctors service the HTTP layer needs.
type Doctors interface {
	List(ctx context.Context, who authctx.Principal, in service.ListInput) (domain.Page, error)
	Get(ctx context.Context, who authctx.Principal, userID string) (domain.Doctor, error)
	Update(ctx context.Context, who authctx.Principal, userID string, in domain.Profile) (domain.Doctor, error)
}

// Handler serves the doctors endpoints.
type Handler struct {
	svc    Doctors
	verify httpx.TokenVerifier
}

// New returns a Handler. verify authenticates access tokens (the auth service's VerifyAccessToken).
func New(svc Doctors, verify httpx.TokenVerifier) *Handler { return &Handler{svc: svc, verify: verify} }

// Mount registers the doctors routes. Role and facility checks live in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/doctors", auth(http.HandlerFunc(h.list)))
	mux.Handle("GET /api/v1/doctors/{userId}/profile", auth(http.HandlerFunc(h.get)))
	mux.Handle("PUT /api/v1/doctors/{userId}/profile", auth(http.HandlerFunc(h.update)))
}

// --- bodies (mirror api/openapi.yaml) ---

type profileRequest struct {
	Phone          string  `json:"phone"`
	Specialty      string  `json:"specialty"`
	Title          string  `json:"title"`
	Bio            string  `json:"bio"`
	STRNumber      string  `json:"str_number"`
	STRExpiry      *string `json:"str_expiry"`
	SIPNumber      string  `json:"sip_number"`
	SIPExpiry      *string `json:"sip_expiry"`
	SlotMinutes    int     `json:"slot_minutes"`
	FeeInPersonIDR int64   `json:"fee_in_person_idr"`
	FeeVideoIDR    int64   `json:"fee_video_idr"`
	Bookable       bool    `json:"bookable"`
	ListedPublicly bool    `json:"listed_publicly"`
}

func (r profileRequest) profile() domain.Profile {
	p := domain.Profile{
		Phone: r.Phone, Specialty: r.Specialty, Title: r.Title, Bio: r.Bio, STRNumber: r.STRNumber, SIPNumber: r.SIPNumber,
		SlotMinutes: r.SlotMinutes, FeeInPersonIDR: r.FeeInPersonIDR, FeeVideoIDR: r.FeeVideoIDR,
		Bookable: r.Bookable, ListedPublicly: r.ListedPublicly,
	}
	if r.STRExpiry != nil {
		p.STRExpiry = *r.STRExpiry
	}
	if r.SIPExpiry != nil {
		p.SIPExpiry = *r.SIPExpiry
	}
	return p
}

type summaryResponse struct {
	UserID         string `json:"user_id"`
	FullName       string `json:"full_name"`
	Email          string `json:"email"`
	Specialty      string `json:"specialty"`
	Title          string `json:"title"`
	SlotMinutes    int    `json:"slot_minutes"`
	Bookable       bool   `json:"bookable"`
	ListedPublicly bool   `json:"listed_publicly"`
	JoinedAt       string `json:"joined_at"`
}

type pageResponse struct {
	Data       []summaryResponse `json:"data"`
	NextCursor *string           `json:"next_cursor"`
}

type profileResponse struct {
	UserID         string  `json:"user_id"`
	FullName       string  `json:"full_name"`
	Email          string  `json:"email"`
	Phone          string  `json:"phone"`
	Specialty      string  `json:"specialty"`
	Title          string  `json:"title"`
	Bio            string  `json:"bio"`
	STRNumber      string  `json:"str_number"`
	STRExpiry      *string `json:"str_expiry"`
	SIPNumber      string  `json:"sip_number"`
	SIPExpiry      *string `json:"sip_expiry"`
	SlotMinutes    int     `json:"slot_minutes"`
	FeeInPersonIDR int64   `json:"fee_in_person_idr"`
	FeeVideoIDR    int64   `json:"fee_video_idr"`
	Bookable       bool    `json:"bookable"`
	ListedPublicly bool    `json:"listed_publicly"`
	UpdatedAt      *string `json:"updated_at"`
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func toSummary(d domain.Doctor) summaryResponse {
	return summaryResponse{UserID: d.UserID, FullName: d.FullName, Email: d.Email, Specialty: d.Specialty, Title: d.Title,
		SlotMinutes: d.SlotMinutes, Bookable: d.Bookable, ListedPublicly: d.ListedPublicly, JoinedAt: rfc3339(d.JoinedAt)}
}

func toProfile(d domain.Doctor) profileResponse {
	r := profileResponse{UserID: d.UserID, FullName: d.FullName, Email: d.Email, Phone: d.Phone, Specialty: d.Specialty,
		Title: d.Title, Bio: d.Bio, STRNumber: d.STRNumber, STRExpiry: nilIfEmpty(d.STRExpiry), SIPNumber: d.SIPNumber,
		SIPExpiry: nilIfEmpty(d.SIPExpiry), SlotMinutes: d.SlotMinutes, FeeInPersonIDR: d.FeeInPersonIDR,
		FeeVideoIDR: d.FeeVideoIDR, Bookable: d.Bookable, ListedPublicly: d.ListedPublicly}
	if !d.UpdatedAt.IsZero() {
		u := rfc3339(d.UpdatedAt)
		r.UpdatedAt = &u
	}
	return r
}

// --- handlers ---

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.ListInput{Query: q.Get("q"), Specialty: q.Get("specialty")}

	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			httpx.Error(w, http.StatusBadRequest, "invalid_request", "Parameter limit harus 1-100.")
			return
		}
		in.Limit = n
	}
	if v := q.Get("bookable"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid_request", "Parameter bookable harus true atau false.")
			return
		}
		in.Bookable = &b
	}
	if v := q.Get("cursor"); v != "" {
		c, err := decodeCursor(v)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid_request", "Parameter cursor tidak valid.")
			return
		}
		in.Cursor = &c
	}

	page, err := h.svc.List(r.Context(), who, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	resp := pageResponse{Data: make([]summaryResponse, 0, len(page.Doctors))}
	for _, d := range page.Doctors {
		resp.Data = append(resp.Data, toSummary(d))
	}
	if page.Next != nil {
		c := encodeCursor(*page.Next)
		resp.NextCursor = &c
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	d, err := h.svc.Get(r.Context(), who, r.PathValue("userId"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toProfile(d))
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req profileRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	d, err := h.svc.Update(r.Context(), who, r.PathValue("userId"), req.profile())
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toProfile(d))
}

// --- helpers ---

// writeJSON keeps licence numbers out of shared and browser caches.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "not_found", "Dokter tidak ditemukan.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("doctors request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}

// The cursor is opaque to clients: base64url("<lower-cased name>|<user id>").
func encodeCursor(c domain.Cursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(c.Name + "|" + c.ID))
}

func decodeCursor(s string) (domain.Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return domain.Cursor{}, err
	}
	i := strings.LastIndex(string(raw), "|")
	if i < 0 {
		return domain.Cursor{}, errors.New("malformed cursor")
	}
	return domain.Cursor{Name: string(raw)[:i], ID: string(raw)[i+1:]}, nil
}
