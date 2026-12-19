package pharmacyhttp

import (
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

func settingsBody(s domain.Settings) map[string]any {
	return map[string]any{"facility_id": s.FacilityID, "pharmacy_mode": s.Mode, "pharmacy_billing": s.Billing, "pharmacist_required": s.PharmacistRequired,
		"default_markup_pct": nil, "updated_at": tsp(s.UpdatedAt)}
}

func (h *Handler) getSettings(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	s, err := h.svc.GetSettings(r.Context(), a)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, settingsBody(s))
}

func (h *Handler) putSettings(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Billing  *string `json:"pharmacy_billing"`
		Required *bool   `json:"pharmacist_required"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	s, err := h.svc.UpdateSettings(r.Context(), a, service.SettingsInput{Billing: in.Billing, PharmacistRequired: in.Required})
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, settingsBody(s))
}
