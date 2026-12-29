// Package notificationshttp exposes notifications, preferences, devices and the home summary over HTTP.
package notificationshttp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/notifications/domain"
	"github.com/sangmul/medikmu-backend/internal/notifications/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Notifications is the subset of the service the HTTP layer needs.
type Notifications interface {
	List(ctx context.Context, who authctx.Principal, q service.Query) (service.Page, error)
	MarkRead(ctx context.Context, who authctx.Principal, ids []string, all bool) (updated, unread int, err error)
	StaffPreferences(ctx context.Context, who authctx.Principal) (domain.StaffPrefs, error)
	SaveStaffPreferences(ctx context.Context, who authctx.Principal, p domain.StaffPrefs) (domain.StaffPrefs, error)
	PatientPreferences(ctx context.Context, who authctx.Principal) (domain.PatientPrefs, error)
	SavePatientPreferences(ctx context.Context, who authctx.Principal, p domain.PatientPrefs) (domain.PatientPrefs, error)
	RegisterDevice(ctx context.Context, who authctx.Principal, in service.DeviceInput) (domain.Device, bool, error)
	DeleteDevice(ctx context.Context, who authctx.Principal, idOrDeviceID string) error
	Home(ctx context.Context, who authctx.Principal, familyMemberID string) (service.Home, error)
}

// Handler serves the notification endpoints.
type Handler struct {
	svc    Notifications
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Notifications, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the routes. Context and ownership checks live in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(pattern string, f http.HandlerFunc) { mux.Handle(pattern, auth(f)) }
	route("GET /api/v1/notifications", h.list)
	route("POST /api/v1/notifications/read", h.markRead)
	route("GET /api/v1/me/notification-preferences", h.getPrefs)
	route("PUT /api/v1/me/notification-preferences", h.putPrefs)
	route("POST /api/v1/devices", h.registerDevice)
	route("DELETE /api/v1/devices/{id}", h.deleteDevice)
	route("GET /api/v1/me/home", h.home)
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// --- list ---

type cursorJSON struct {
	At string `json:"at"`
	ID string `json:"id"`
}

func encodeCursor(c domain.Cursor) string {
	b, _ := json.Marshal(cursorJSON{At: c.At.UTC().Format(time.RFC3339Nano), ID: c.ID})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string) (*domain.Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	var c cursorJSON
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	at, err := time.Parse(time.RFC3339Nano, c.At)
	if err != nil || len(c.ID) != 36 {
		return nil, errors.New("bad cursor")
	}
	return &domain.Cursor{At: at, ID: c.ID}, nil
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v := r.URL.Query()
	q := service.Query{Category: v.Get("category")}
	bad := map[string]string{}
	switch v.Get("unread") {
	case "", "false":
	case "true":
		q.UnreadOnly = true
	default:
		bad["unread"] = "true atau false"
	}
	if l := v.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 {
			n = -1
		}
		q.Limit = n
	}
	if c := v.Get("cursor"); c != "" {
		cur, err := decodeCursor(c)
		if err != nil {
			bad["cursor"] = "cursor tidak valid"
		}
		q.Cursor = cur
	}
	if len(bad) > 0 {
		writeError(w, r, &domain.ValidationError{Fields: bad})
		return
	}
	page, err := h.svc.List(r.Context(), who, q)
	if err != nil {
		writeError(w, r, err)
		return
	}
	var data any
	if who.HasFacility() {
		items := make([]map[string]any, 0, len(page.Staff))
		for _, n := range page.Staff {
			items = append(items, map[string]any{"id": n.ID, "kind": n.Kind, "title": n.Title, "detail": n.Detail,
				"link": map[string]any{"path": n.LinkPath, "resource_type": nilIfEmpty(n.ResourceType), "resource_id": nilIfEmpty(n.ResourceID)},
				"read": n.Read, "created_at": rfc3339(n.CreatedAt)})
		}
		data = items
	} else {
		items := make([]map[string]any, 0, len(page.Patient))
		for _, n := range page.Patient {
			var readAt *string
			if n.ReadAt != nil {
				s := rfc3339(*n.ReadAt)
				readAt = &s
			}
			items = append(items, map[string]any{"id": n.ID, "category": n.Category, "title": n.Title, "body": n.Body,
				"family_member_id": nilIfEmpty(n.FamilyMemberID),
				"target":           map[string]any{"type": n.TargetType, "id": nilIfEmpty(n.TargetID)},
				"read_at":          readAt, "created_at": rfc3339(n.CreatedAt)})
		}
		data = items
	}
	var next *string
	if page.NextCursor != nil {
		c := encodeCursor(*page.NextCursor)
		next = &c
	}
	write(w, http.StatusOK, map[string]any{"data": data, "next_cursor": next, "unread_count": page.UnreadCount})
}

func (h *Handler) markRead(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		IDs []string `json:"ids"`
		All bool     `json:"all"`
	}
	if !decode(w, r, &req) {
		return
	}
	updated, unread, err := h.svc.MarkRead(r.Context(), who, req.IDs, req.All)
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusOK, map[string]int{"updated": updated, "unread_count": unread})
}

// --- preferences ---

type staffPrefsBody struct {
	AppointmentRequests *bool `json:"appointment_requests"`
	AbnormalLabs        *bool `json:"abnormal_labs"`
	Messages            *bool `json:"messages"`
	DailySummary        *bool `json:"daily_summary"`
}

type categoryBody struct {
	Push        *bool `json:"push"`
	LeadMinutes *int  `json:"lead_minutes,omitempty"`
}

type patientPrefsBody struct {
	Channels *struct {
		Push  *bool `json:"push"`
		SMS   *bool `json:"sms"`
		Email *bool `json:"email"`
	} `json:"channels"`
	Categories map[string]categoryBody `json:"categories"`
	QuietHours *struct {
		Enabled *bool   `json:"enabled"`
		From    *string `json:"from"`
		To      *string `json:"to"`
	} `json:"quiet_hours"`
}

func (h *Handler) getPrefs(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if who.HasFacility() {
		p, err := h.svc.StaffPreferences(r.Context(), who)
		if err != nil {
			writeError(w, r, err)
			return
		}
		write(w, http.StatusOK, staffPrefsJSON(p))
		return
	}
	p, err := h.svc.PatientPreferences(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusOK, patientPrefsJSON(p))
}

func staffPrefsJSON(p domain.StaffPrefs) map[string]bool {
	return map[string]bool{"appointment_requests": p.AppointmentRequests, "abnormal_labs": p.AbnormalLabs, "messages": p.Messages, "daily_summary": p.DailySummary}
}

func patientPrefsJSON(p domain.PatientPrefs) map[string]any {
	cats := map[string]any{}
	for k, c := range p.Categories {
		m := map[string]any{"push": c.Push}
		if k == domain.KindMedicine {
			m["lead_minutes"] = c.LeadMinutes
		}
		cats[k] = m
	}
	return map[string]any{
		"channels":    map[string]bool{"push": p.Push, "sms": p.SMS, "email": p.Email},
		"categories":  cats,
		"quiet_hours": map[string]any{"enabled": p.QuietEnabled, "from": p.QuietFrom, "to": p.QuietTo},
	}
}

func (h *Handler) putPrefs(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if who.HasFacility() {
		var b staffPrefsBody
		if !decode(w, r, &b) {
			return
		}
		missing := map[string]string{}
		for name, v := range map[string]*bool{"appointment_requests": b.AppointmentRequests, "abnormal_labs": b.AbnormalLabs, "messages": b.Messages, "daily_summary": b.DailySummary} {
			if v == nil {
				missing[name] = "wajib diisi"
			}
		}
		if len(missing) > 0 {
			writeError(w, r, &domain.ValidationError{Fields: missing})
			return
		}
		p, err := h.svc.SaveStaffPreferences(r.Context(), who, domain.StaffPrefs{AppointmentRequests: *b.AppointmentRequests,
			AbnormalLabs: *b.AbnormalLabs, Messages: *b.Messages, DailySummary: *b.DailySummary})
		if err != nil {
			writeError(w, r, err)
			return
		}
		write(w, http.StatusOK, staffPrefsJSON(p))
		return
	}
	var b patientPrefsBody
	if !decode(w, r, &b) {
		return
	}
	p, err := b.toDomain()
	if err == nil {
		p, err = h.svc.SavePatientPreferences(r.Context(), who, p)
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusOK, patientPrefsJSON(p))
}

func (b patientPrefsBody) toDomain() (domain.PatientPrefs, error) {
	missing := map[string]string{}
	p := domain.PatientPrefs{Categories: map[string]domain.CategoryPref{}}
	if c := b.Channels; c == nil || c.Push == nil || c.SMS == nil || c.Email == nil {
		missing["channels"] = "push, sms, dan email wajib diisi"
	} else {
		p.Push, p.SMS, p.Email = *c.Push, *c.SMS, *c.Email
	}
	if q := b.QuietHours; q == nil || q.Enabled == nil || q.From == nil || q.To == nil {
		missing["quiet_hours"] = "enabled, from, dan to wajib diisi"
	} else {
		p.QuietEnabled, p.QuietFrom, p.QuietTo = *q.Enabled, *q.From, *q.To
	}
	for k, c := range b.Categories {
		if c.Push == nil {
			missing["categories."+k+".push"] = "wajib diisi"
			continue
		}
		cp := domain.CategoryPref{Push: *c.Push}
		if c.LeadMinutes != nil {
			cp.LeadMinutes = *c.LeadMinutes
		}
		p.Categories[k] = cp
	}
	if len(missing) > 0 {
		return domain.PatientPrefs{}, &domain.ValidationError{Fields: missing}
	}
	return p, nil
}

// --- devices ---

type deviceRequest struct {
	Platform   string `json:"platform"`
	Token      string `json:"token"`
	FCMToken   string `json:"fcm_token"`
	DeviceID   string `json:"device_id"`
	DeviceName string `json:"device_name"`
	AppVersion string `json:"app_version"`
	Locale     string `json:"locale"`
	Timezone   string `json:"timezone"`
}

func (h *Handler) registerDevice(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req deviceRequest
	if !decode(w, r, &req) {
		return
	}
	token := req.Token
	if token == "" {
		token = req.FCMToken
	} else if req.FCMToken != "" && req.FCMToken != req.Token {
		writeError(w, r, &domain.ValidationError{Fields: map[string]string{ //nolint:gosec // a field name and a message, not a credential
			"token": "kirim salah satu dari dua kolom token, bukan keduanya"}})
		return
	}
	d, created, err := h.svc.RegisterDevice(r.Context(), who, service.DeviceInput{Platform: req.Platform, Token: token, DeviceID: req.DeviceID,
		DeviceName: req.DeviceName, AppVersion: req.AppVersion, Locale: req.Locale, Timezone: req.Timezone})
	if err != nil {
		writeError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	write(w, status, map[string]any{"id": d.ID, "device_id": nilIfEmpty(d.DeviceID), "platform": d.Platform, "device_name": d.DeviceName,
		"created_at": rfc3339(d.CreatedAt), "updated_at": rfc3339(d.UpdatedAt)})
}

func (h *Handler) deleteDevice(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.DeleteDevice(r.Context(), who, r.PathValue("id")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- home ---

func (h *Handler) home(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	home, err := h.svc.Home(r.Context(), who, r.URL.Query().Get("family_member_id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	attention := home.Attention
	if attention == nil {
		attention = []map[string]any{}
	}
	write(w, http.StatusOK, map[string]any{"family_member_id": home.FamilyMemberID, "next_visit": home.NextVisit, "attention": attention,
		"new_lab_results": home.NewLabResults, "has_unread_notifications": home.HasUnreadNotifications})
}

// --- helpers ---

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := httpx.DecodeJSON(w, r, dst); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return false
	}
	return true
}

// write sends JSON about the caller's own activity: never cache it.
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
	case errors.Is(err, domain.ErrFamilyMemberNotFound):
		httpx.Error(w, http.StatusNotFound, "family_member_not_found", "Anggota keluarga tidak ditemukan.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("notifications request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}
