// Package rosterhttp serves the duty roster endpoints (#69).
package rosterhttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/roster/domain"
	"github.com/sangmul/medikmu-backend/internal/roster/service"
)

type ctx = context.Context

// Roster is the subset of the service the HTTP layer needs.
type Roster interface {
	Get(ctx ctx, a authctx.Principal, from, to string) (service.Roster, error)
	AddShift(ctx ctx, a authctx.Principal, in service.ShiftInput) (domain.Shift, error)
	DeleteShift(ctx ctx, a authctx.Principal, id string) error
	RequestSwap(ctx ctx, a authctx.Principal, in service.SwapInput) (domain.Swap, error)
	Agree(ctx ctx, a authctx.Principal, id string) (domain.Swap, error)
	Decide(ctx ctx, a authctx.Principal, id string, approve bool, note string) (domain.Swap, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Roster
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Roster, verify httpx.TokenVerifier) *Handler { return &Handler{svc: svc, verify: verify} }

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	f := func(fn http.HandlerFunc) http.Handler { return auth(fn) }
	mux.Handle("GET /api/v1/roster", f(h.get))
	mux.Handle("POST /api/v1/roster/shifts", f(h.addShift))
	mux.Handle("DELETE /api/v1/roster/shifts/{id}", f(h.deleteShift))
	mux.Handle("POST /api/v1/roster/swaps", f(h.requestSwap))
	mux.Handle("POST /api/v1/roster/swaps/{id}/agree", f(h.agree))
	mux.Handle("POST /api/v1/roster/swaps/{id}/decide", f(h.decide))
}

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func person(id, name string) map[string]any { return map[string]any{"user_id": id, "full_name": name} }

func shiftBody(s domain.Shift) map[string]any {
	return map[string]any{"id": s.ID, "date": s.Date, "shift": s.Shift, "doctor": person(s.DoctorID, s.Doctor), "specialty": nz(s.Specialty), "role": s.Role, "phone": nz(s.Phone)}
}

func swapBody(s domain.Swap) map[string]any {
	var cover any
	if s.CoverID != "" {
		cover = person(s.CoverID, s.Cover)
	}
	return map[string]any{"id": s.ID, "kind": s.Kind, "requester": person(s.RequestID, s.Requester), "cover": cover, "date": s.Date, "shift": nz(s.Shift),
		"reason": s.Reason, "status": s.Status, "note": nz(s.Note)}
}

func bad(w http.ResponseWriter) {
	httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan tidak valid.")
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, 403, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrShiftNotFound):
		httpx.Error(w, 404, "shift_not_found", "Jadwal jaga tidak ditemukan.")
	case errors.Is(err, domain.ErrSwapNotFound):
		httpx.Error(w, 404, "swap_not_found", "Permintaan tidak ditemukan.")
	case errors.Is(err, domain.ErrAlreadyOnShift):
		httpx.Error(w, 409, "already_on_shift", "Dokter sudah terjadwal pada shift itu.")
	case errors.Is(err, domain.ErrRestRule):
		httpx.Error(w, 409, "rest_rule_violation", "Dokter jaga membutuhkan waktu istirahat setelah shift malam.")
	case errors.Is(err, domain.ErrNotOnThatShift):
		httpx.Error(w, 422, "not_on_that_shift", "Anda tidak terjadwal pada shift itu.")
	case errors.Is(err, domain.ErrCoverRequired):
		httpx.Error(w, 422, "cover_required", "Pilih dokter pengganti.")
	case errors.Is(err, domain.ErrBadTransition):
		httpx.Error(w, 409, "invalid_status_transition", "Status tidak dapat diubah dari kondisi saat ini.")
	case errors.Is(err, domain.ErrRequestClosed):
		httpx.Error(w, 409, "request_closed", "Permintaan sudah diputuskan.")
	case errors.Is(err, domain.ErrWaitingForColleague):
		httpx.Error(w, 409, "waiting_for_colleague", "Menunggu persetujuan dokter pengganti.")
	case errors.Is(err, domain.ErrRequesterNotOnShift):
		httpx.Error(w, 409, "requester_not_on_shift", "Pemohon tidak lagi terjadwal pada shift itu.")
	case errors.Is(err, domain.ErrCoverAlreadyOnShift):
		httpx.Error(w, 409, "cover_already_on_shift", "Dokter pengganti sudah terjadwal pada shift itu.")
	default:
		slog.Error("roster request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	ro, err := h.svc.Get(r.Context(), who, q.Get("from"), q.Get("to"))
	if err != nil {
		writeError(w, err)
		return
	}
	shifts := make([]map[string]any, len(ro.Shifts))
	for i, s := range ro.Shifts {
		shifts[i] = shiftBody(s)
	}
	swaps := make([]map[string]any, len(ro.Swaps))
	for i, s := range ro.Swaps {
		swaps[i] = swapBody(s)
	}
	open := make([]map[string]any, len(ro.Open))
	for i, o := range ro.Open {
		open[i] = map[string]any{"date": o.Date, "shift": o.Shift}
	}
	var now any
	if ro.Now != nil {
		now = map[string]any{"date": ro.Now.Date, "shift": ro.Now.Shift, "doctors": ro.Now.Doctors}
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, map[string]any{"shifts": shifts, "swaps": swaps, "open_shifts": open, "on_duty_now": now})
}

func (h *Handler) addShift(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var raw struct {
		Date      string `json:"date"`
		Shift     string `json:"shift"`
		DoctorID  string `json:"doctor_user_id"`
		Specialty string `json:"specialty"`
		Role      string `json:"role"`
		Phone     string `json:"phone"`
	}
	if err := httpx.DecodeJSON(w, r, &raw); err != nil {
		bad(w)
		return
	}
	sh, err := h.svc.AddShift(r.Context(), who, service.ShiftInput{Date: raw.Date, Shift: raw.Shift, DoctorID: raw.DoctorID, Specialty: raw.Specialty, Role: raw.Role, Phone: raw.Phone})
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, shiftBody(sh))
}

func (h *Handler) deleteShift(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.DeleteShift(r.Context(), who, r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) requestSwap(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Kind    string  `json:"kind"`
		Date    string  `json:"date"`
		Shift   *string `json:"shift"`
		CoverID *string `json:"cover_user_id"`
		Reason  string  `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	in := service.SwapInput{Kind: req.Kind, Date: req.Date, Reason: req.Reason}
	if req.Shift != nil {
		in.Shift = *req.Shift
	}
	if req.CoverID != nil {
		in.CoverID = *req.CoverID
	}
	sw, err := h.svc.RequestSwap(r.Context(), who, in)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, swapBody(sw))
}

func (h *Handler) agree(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	sw, err := h.svc.Agree(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, swapBody(sw))
}

func (h *Handler) decide(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Approve *bool   `json:"approve"`
		Note    *string `json:"note"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || req.Approve == nil {
		bad(w)
		return
	}
	note := ""
	if req.Note != nil {
		note = *req.Note
	}
	sw, err := h.svc.Decide(r.Context(), who, r.PathValue("id"), *req.Approve, note)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, swapBody(sw))
}
