package inpatienthttp

import (
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Surgeries is the part of the service that serves the operating room.
type Surgeries interface {
	BookSurgery(ctx ctx, a authctx.Principal, in domain.SurgeryInput) (domain.Surgery, error)
	Surgeries(ctx ctx, a authctx.Principal, f domain.SurgeryFilter) (service.SurgeryList, error)
	TickChecklist(ctx ctx, a authctx.Principal, id, item string, on bool, note string) (domain.Surgery, error)
	StartSurgery(ctx ctx, a authctx.Principal, id string) (domain.Surgery, error)
	FinishSurgery(ctx ctx, a authctx.Principal, id string) (domain.Surgery, error)
	CancelSurgery(ctx ctx, a authctx.Principal, id, reason string) (domain.Surgery, error)
	SetSurgeryTeam(ctx ctx, a authctx.Principal, id, scrub, circulating string) (domain.Surgery, error)
}

// WithSurgery serves the operating-room endpoints.
func WithSurgery(s Surgeries) Option { return func(h *Handler) { h.sur = s } }

func (h *Handler) mountSurgery(mux *http.ServeMux, auth func(http.Handler) http.Handler) {
	if h.sur == nil {
		return
	}
	f := func(fn http.HandlerFunc) http.Handler { return auth(fn) }
	mux.Handle("POST /api/v1/inpatient/surgeries", f(h.bookSurgery))
	mux.Handle("GET /api/v1/inpatient/surgeries", f(h.listSurgeries))
	mux.Handle("PUT /api/v1/inpatient/surgeries/{id}/checklist/{item}", f(h.tickChecklist))
	mux.Handle("POST /api/v1/inpatient/surgeries/{id}/start", f(h.startSurgery))
	mux.Handle("POST /api/v1/inpatient/surgeries/{id}/finish", f(h.finishSurgery))
	mux.Handle("POST /api/v1/inpatient/surgeries/{id}/cancel", f(h.cancelSurgery))
	mux.Handle("PUT /api/v1/inpatient/surgeries/{id}/team", f(h.setTeam))
}

func surgeryBody(c domain.Surgery) map[string]any {
	checks := map[string]any{}
	for item, k := range c.Checks {
		checks[item] = map[string]any{"at": ts(k.At), "by": k.By, "note": nz(k.Note)}
	}
	var anaes any
	if c.AnaesthetistID != "" {
		anaes = person(c.AnaesthetistID, c.Anaesthetist)
	}
	var refused any
	if c.RefusedCode != "" {
		refused = map[string]any{"code": c.RefusedCode, "message": c.Note}
	}
	return map[string]any{
		"id": c.ID, "admission_id": nz(c.AdmissionID), "patient_name": c.PatientName, "age": nz(c.Age), "operation": c.Operation,
		"surgeon": person(c.SurgeonID, c.Surgeon), "anaesthetist": anaes, "anaesthesia": c.Anaesthesia, "asa": c.ASA, "room": c.Room,
		"start": ts(c.Start), "end": ts(c.End), "minutes": c.Minutes, "status": c.Status, "refused": refused,
		"checks": checks, "progress": c.Progress(), "checks_total": len(domain.ChecklistItems),
		"scrub": nz(c.Scrub), "circulating": nz(c.Circulating), "started_at": tsp(c.StartedAt), "done_at": tsp(c.DoneAt), "note": nz(c.Note),
	}
}

func (h *Handler) bookSurgery(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		AdmissionID    *string   `json:"admission_id"`
		PatientName    *string   `json:"patient_name"`
		Age            *string   `json:"age"`
		Operation      string    `json:"operation"`
		SurgeonID      string    `json:"surgeon_user_id"`
		AnaesthetistID *string   `json:"anaesthetist_user_id"`
		Anaesthesia    string    `json:"anaesthesia"`
		ASA            int       `json:"asa"`
		Room           int       `json:"room"`
		Start          time.Time `json:"start"`
		Minutes        int       `json:"minutes"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	in := domain.SurgeryInput{Operation: req.Operation, SurgeonID: req.SurgeonID, Anaesthesia: req.Anaesthesia, ASA: req.ASA, Room: req.Room, Start: req.Start, Minutes: req.Minutes}
	if req.AdmissionID != nil {
		in.AdmissionID = *req.AdmissionID
	}
	if req.PatientName != nil {
		in.PatientName = *req.PatientName
	}
	if req.Age != nil {
		in.Age = *req.Age
	}
	if req.AnaesthetistID != nil {
		in.AnaesthetistID = *req.AnaesthetistID
	}
	c, err := h.sur.BookSurgery(r.Context(), who, in)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, surgeryBody(c))
}

func (h *Handler) listSurgeries(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	f := domain.SurgeryFilter{Date: q.Get("date"), Status: q.Get("status"), AdmissionID: q.Get("admission_id"), Cursor: q.Get("cursor")}
	fields := map[string]string{}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			fields["limit"] = "harus berupa angka"
		}
		f.Limit = n
	}
	if v := q.Get("room"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || (n != 1 && n != 2) {
			fields["room"] = "harus 1 atau 2"
		}
		f.Room = n
	}
	if f.Date != "" {
		if _, err := time.Parse("2006-01-02", f.Date); err != nil {
			fields["date"] = "format YYYY-MM-DD"
		}
	}
	for key, dst := range map[string]**time.Time{"from": &f.From, "to": &f.To} {
		if v := q.Get(key); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				fields[key] = "format RFC 3339"
				continue
			}
			*dst = &t
		}
	}
	if len(fields) > 0 {
		writeError(w, &domain.ValidationError{Fields: fields})
		return
	}
	page, err := h.sur.Surgeries(r.Context(), who, f)
	if err != nil {
		writeError(w, err)
		return
	}
	var next, nc any
	if page.Next != "" {
		next = page.Next
	}
	if page.Case != nil {
		nc = map[string]any{"id": page.Case.ID, "start": ts(page.Case.Start)}
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": slice(page.Data, surgeryBody), "next_cursor": next, "next_case": nc})
}

func (h *Handler) surgeryResult(w http.ResponseWriter, c domain.Surgery, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, surgeryBody(c))
}

func (h *Handler) tickChecklist(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		On   *bool   `json:"on"`
		Note *string `json:"note"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || req.On == nil {
		bad(w)
		return
	}
	note := ""
	if req.Note != nil {
		note = *req.Note
	}
	c, err := h.sur.TickChecklist(r.Context(), who, r.PathValue("id"), r.PathValue("item"), *req.On, note)
	h.surgeryResult(w, c, err)
}

func (h *Handler) startSurgery(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	c, err := h.sur.StartSurgery(r.Context(), who, r.PathValue("id"))
	h.surgeryResult(w, c, err)
}

func (h *Handler) finishSurgery(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	c, err := h.sur.FinishSurgery(r.Context(), who, r.PathValue("id"))
	h.surgeryResult(w, c, err)
}

func (h *Handler) cancelSurgery(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	c, err := h.sur.CancelSurgery(r.Context(), who, r.PathValue("id"), req.Reason)
	h.surgeryResult(w, c, err)
}

func (h *Handler) setTeam(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Scrub       *string `json:"scrub"`
		Circulating *string `json:"circulating"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	var scrub, circ string
	if req.Scrub != nil {
		scrub = *req.Scrub
	}
	if req.Circulating != nil {
		circ = *req.Circulating
	}
	c, err := h.sur.SetSurgeryTeam(r.Context(), who, r.PathValue("id"), scrub, circ)
	h.surgeryResult(w, c, err)
}
