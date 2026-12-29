// Package http serves the compliance endpoints of the web app.
package http

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/compliance/domain"
	"github.com/sangmul/medikmu-backend/internal/compliance/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Compliance is the subset of the service the HTTP layer needs.
type Compliance interface {
	Profile(ctx context.Context, who authctx.Principal) (domain.Profile, error)
	SaveProfile(ctx context.Context, who authctx.Principal, in domain.Profile) (domain.Profile, error)
	Docs(ctx context.Context, who authctx.Principal) ([]service.DocView, []service.Alert, error)
	SaveDoc(ctx context.Context, who authctx.Principal, kind string, in service.DocInput) (service.DocView, error)
	Permits(ctx context.Context, who authctx.Principal) (service.PermitsResult, error)
	SavePermits(ctx context.Context, who authctx.Principal, userID string, patch map[string]service.PermitPatch) (service.PersonView, error)
	Summary(ctx context.Context, who authctx.Principal) (service.Summary, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Compliance
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Compliance, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/compliance/profile", auth(http.HandlerFunc(h.getProfile)))
	mux.Handle("PUT /api/v1/compliance/profile", auth(http.HandlerFunc(h.putProfile)))
	mux.Handle("GET /api/v1/compliance/docs", auth(http.HandlerFunc(h.listDocs)))
	mux.Handle("PUT /api/v1/compliance/docs/{kind}", auth(http.HandlerFunc(h.putDoc)))
	mux.Handle("GET /api/v1/compliance/permits", auth(http.HandlerFunc(h.listPermits)))
	mux.Handle("PUT /api/v1/compliance/permits/{userId}", auth(http.HandlerFunc(h.putPermits)))
	mux.Handle("GET /api/v1/compliance/summary", auth(http.HandlerFunc(h.summary)))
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

func badBody(w http.ResponseWriter) {
	writeError(w, nil, &domain.ValidationError{Fields: map[string]string{"body": "invalid request"}})
}

// --- profile ---

type profileJSON struct {
	Dental        bool            `json:"dental"`
	Inpatient     bool            `json:"inpatient"`
	Beds          int             `json:"beds"`
	Delivery      bool            `json:"delivery"`
	Lab           bool            `json:"lab"`
	Surgery       string          `json:"surgery"`
	Hours24       bool            `json:"hours_24"`
	OnDutyDoctor  bool            `json:"on_duty_doctor"`
	OpsLead       string          `json:"ops_lead"`
	WasteMOUUntil *string         `json:"waste_mou_until"`
	PermitDate    *string         `json:"permit_date"`
	Nutritionists int             `json:"nutritionists"`
	LabTechs      int             `json:"lab_techs"`
	Midwives      int             `json:"midwives"`
	Confirmed     map[string]bool `json:"confirmed"`
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func profileBody(p domain.Profile) map[string]any {
	conf := p.Confirmed
	if conf == nil {
		conf = map[string]bool{}
	}
	return map[string]any{"dental": p.Dental, "inpatient": p.Inpatient, "beds": p.Beds, "delivery": p.Delivery, "lab": p.Lab, "surgery": p.Surgery,
		"hours_24": p.Hours24, "on_duty_doctor": p.OnDutyDoctor, "ops_lead": p.OpsLead, "waste_mou_until": nilIf(p.WasteMOUUntil), "permit_date": nilIf(p.PermitDate),
		"nutritionists": p.Nutritionists, "lab_techs": p.LabTechs, "midwives": p.Midwives, "confirmed": conf}
}

func (h *Handler) getProfile(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	p, err := h.svc.Profile(r.Context(), a)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, profileBody(p))
}

func (h *Handler) putProfile(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	in := profileJSON{Surgery: "none"}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		badBody(w)
		return
	}
	p, err := h.svc.SaveProfile(r.Context(), a, domain.Profile{Dental: in.Dental, Inpatient: in.Inpatient, Beds: in.Beds, Delivery: in.Delivery, Lab: in.Lab,
		Surgery: in.Surgery, Hours24: in.Hours24, OnDutyDoctor: in.OnDutyDoctor, OpsLead: in.OpsLead, WasteMOUUntil: str(in.WasteMOUUntil), PermitDate: str(in.PermitDate),
		Nutritionists: in.Nutritionists, LabTechs: in.LabTechs, Midwives: in.Midwives, Confirmed: in.Confirmed})
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, profileBody(p))
}

// --- papers ---

func docBody(d service.DocView) map[string]any {
	return map[string]any{"kind": d.Kind, "label": d.Label, "has_end": d.HasEnd, "reference": nilIf(d.Reference), "date": nilIf(d.Date), "until": nilIf(d.Until),
		"note": nilIf(d.Note), "file_id": nilIf(d.FileID), "state": d.State, "days_left": daysLeft(d.DaysLeft)}
}

func daysLeft(n *int) any {
	if n == nil {
		return nil
	}
	return *n
}

func (h *Handler) listDocs(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	docs, alerts, err := h.svc.Docs(r.Context(), a)
	if err != nil {
		writeError(w, r, err)
		return
	}
	data := make([]map[string]any, len(docs))
	for i, d := range docs {
		data[i] = docBody(d)
	}
	al := make([]map[string]any, len(alerts))
	for i, x := range alerts {
		al[i] = map[string]any{"kind": x.Kind, "label": x.Label, "state": x.State, "until": x.Until, "days_left": x.DaysLeft}
	}
	respond(w, http.StatusOK, map[string]any{"data": data, "alerts": al})
}

func (h *Handler) putDoc(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Reference string  `json:"reference"`
		Date      *string `json:"date"`
		Until     *string `json:"until"`
		Note      *string `json:"note"`
		FileID    *string `json:"file_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		badBody(w)
		return
	}
	d, err := h.svc.SaveDoc(r.Context(), a, r.PathValue("kind"), service.DocInput{Reference: in.Reference, Date: str(in.Date), Until: str(in.Until), Note: str(in.Note), FileID: str(in.FileID)})
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, docBody(d))
}

// --- permits ---

func personBody(p service.PersonView) map[string]any {
	permits := make([]map[string]any, len(p.Permits))
	for i, x := range p.Permits {
		permits[i] = map[string]any{"kind": x.Kind, "number": x.Number, "end": nilIf(x.End), "status": x.Status, "days_left": daysLeft(x.DaysLeft)}
	}
	return map[string]any{"user_id": p.UserID, "name": p.Name, "role": p.Role, "permits": permits}
}

func (h *Handler) listPermits(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	res, err := h.svc.Permits(r.Context(), a)
	if err != nil {
		writeError(w, r, err)
		return
	}
	data := make([]map[string]any, len(res.People))
	for i, p := range res.People {
		data[i] = personBody(p)
	}
	respond(w, http.StatusOK, map[string]any{"data": data, "issues": res.Issues, "alert_count": res.AlertCount})
}

var permitKinds = []string{domain.PermitSTR, domain.PermitSIP, domain.PermitSTRA, domain.PermitSIPA}

func (h *Handler) putPermits(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var raw map[string]json.RawMessage
	if err := httpx.DecodeJSON(w, r, &raw); err != nil {
		badBody(w)
		return
	}
	patch := map[string]service.PermitPatch{}
	bad := map[string]string{}
	known := map[string]bool{}
	for _, k := range permitKinds {
		known[k], known[k+"_end"] = true, true
	}
	for key := range raw {
		if !known[key] {
			bad[key] = "unknown field"
		}
	}
	for _, k := range permitKinds {
		pp := service.PermitPatch{}
		if v, ok := raw[k]; ok {
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				bad[k] = "must be a string"
			}
			pp.NumberSet, pp.Number = true, s
		}
		if v, ok := raw[k+"_end"]; ok {
			var s *string
			if err := json.Unmarshal(v, &s); err != nil {
				bad[k+"_end"] = "must be a date or null"
			}
			pp.EndSet, pp.End = true, str(s)
		}
		if pp.NumberSet || pp.EndSet {
			patch[k] = pp
		}
	}
	if len(bad) > 0 {
		writeError(w, r, &domain.ValidationError{Fields: bad})
		return
	}
	p, err := h.svc.SavePermits(r.Context(), a, strings.ToLower(r.PathValue("userId")), patch)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, personBody(p))
}

func (h *Handler) summary(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	s, err := h.svc.Summary(r.Context(), a)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"permit_alerts": s.PermitAlerts, "doc_alerts": s.DocAlerts, "open_incidents": s.OpenIncidents,
		"overdue_incidents": s.OverdueIncidents, "waste_overdue": s.WasteOverdue})
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrNotApplicable):
		httpx.Error(w, http.StatusNotFound, "not_applicable", "Fitur ini hanya untuk klinik.")
	case errors.Is(err, domain.ErrUnknownKind):
		httpx.Error(w, http.StatusNotFound, "unknown_kind", "Jenis dokumen tidak dikenal.")
	case errors.Is(err, domain.ErrUserNotFound):
		httpx.Error(w, http.StatusNotFound, "user_not_found", "Anggota tim tidak ditemukan.")
	default:
		path := ""
		if r != nil {
			path = r.URL.Path
		}
		slog.Error("compliance request failed", "error", err, "path", path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}
