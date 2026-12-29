package recordshttp

import (
	"errors"
	"net/http"
	"sort"
	"strconv"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
	"github.com/sangmul/medikmu-backend/internal/records/service"
)

func (h *Handler) mountSketches(mux *http.ServeMux, auth func(http.Handler) http.Handler) {
	mux.Handle("POST /api/v1/patients/{id}/sketches", auth(http.HandlerFunc(h.createSketch)))
	mux.Handle("GET /api/v1/patients/{id}/sketches", auth(http.HandlerFunc(h.listSketches)))
	mux.Handle("GET /api/v1/sketches/{id}", auth(http.HandlerFunc(h.getSketch)))
	mux.Handle("DELETE /api/v1/sketches/{id}", auth(http.HandlerFunc(h.removeSketch)))
	mux.Handle("GET /api/v1/patients/{id}/odontogram", auth(http.HandlerFunc(h.getOdontogram)))
	mux.Handle("PUT /api/v1/patients/{id}/odontogram", auth(http.HandlerFunc(h.putOdontogram)))
	mux.Handle("GET /api/v1/patients/{id}/odontogram/revisions", auth(http.HandlerFunc(h.listOdontogramRevisions)))
}

// --- sketches ---

type pinBody struct {
	N     int     `json:"n"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Color string  `json:"color"`
	Title string  `json:"title"`
	Note  string  `json:"note"`
}

type sketchBody struct {
	ID                string     `json:"id"`
	PatientID         string     `json:"patient_id"`
	VisitID           *string    `json:"visit_id"`
	RecordID          *string    `json:"record_id"`
	TemplateID        string     `json:"template_id"`
	Title             string     `json:"title"`
	ImageURL          string     `json:"image_url"`
	ImageURLExpiresAt string     `json:"image_url_expires_at"`
	Width             int        `json:"width"`
	Height            int        `json:"height"`
	PinCount          int        `json:"pin_count"`
	Pins              []pinBody  `json:"pins"`
	CreatedBy         personBody `json:"created_by"`
	CreatedAt         string     `json:"created_at"`
}

func toSketch(v service.SketchView) sketchBody {
	pins := make([]pinBody, 0, len(v.Pins))
	for _, p := range v.Pins {
		pins = append(pins, pinBody{N: p.N, X: p.X, Y: p.Y, Color: p.Color, Title: p.Title, Note: p.Note})
	}
	return sketchBody{ID: v.ID, PatientID: v.PatientID, VisitID: optional(v.VisitID), RecordID: optional(v.RecordID), TemplateID: v.TemplateID,
		Title: v.Title, ImageURL: v.ImageURL, ImageURLExpiresAt: rfc3339(v.ImageURLExpiresAt), Width: v.Width, Height: v.Height,
		PinCount: len(pins), Pins: pins, CreatedBy: personBody{ID: v.CreatedBy.ID, FullName: v.CreatedBy.FullName}, CreatedAt: rfc3339(v.CreatedAt)}
}

func (h *Handler) createSketch(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		VisitID     string    `json:"visit_id"`
		RecordID    string    `json:"record_id"`
		TemplateID  string    `json:"template_id"`
		Title       string    `json:"title"`
		ImageFileID string    `json:"image_file_id"`
		Width       int       `json:"width"`
		Height      int       `json:"height"`
		Pins        []pinBody `json:"pins"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	pins := make([]domain.Pin, 0, len(req.Pins))
	for _, p := range req.Pins {
		pins = append(pins, domain.Pin{N: p.N, X: p.X, Y: p.Y, Color: p.Color, Title: p.Title, Note: p.Note})
	}
	v, err := h.svc.CreateSketch(r.Context(), who, r.PathValue("id"), service.SketchInput{VisitID: req.VisitID, RecordID: req.RecordID,
		TemplateID: req.TemplateID, Title: req.Title, ImageFileID: req.ImageFileID, Width: req.Width, Height: req.Height, Pins: pins})
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/sketches/"+v.ID)
	writePHI(w, http.StatusCreated, toSketch(v))
}

func (h *Handler) listSketches(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, cursor, ok := paging(w, q.Get("limit"), q.Get("cursor"))
	if !ok {
		return
	}
	res, err := h.svc.SketchesOfPatient(r.Context(), who, r.PathValue("id"), service.SketchQuery{
		VisitID: q.Get("visit_id"), RecordID: q.Get("record_id"), TemplateID: q.Get("template_id"), Limit: limit, Cursor: cursor})
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := page[sketchBody]{Data: make([]sketchBody, 0, len(res.Rows))}
	for _, row := range res.Rows {
		out.Data = append(out.Data, toSketch(row))
	}
	out.NextCursor = nextCursor(res.Next)
	writePHI(w, http.StatusOK, out)
}

func (h *Handler) getSketch(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.svc.GetSketch(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toSketch(v))
}

func (h *Handler) removeSketch(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.RemoveSketch(r.Context(), who, r.PathValue("id")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- odontogram ---

type toothBody struct {
	Condition string `json:"condition"`
	Note      string `json:"note"`
}

type odontogramBody struct {
	PatientID string               `json:"patient_id"`
	Revision  int                  `json:"revision"`
	UpdatedAt *string              `json:"updated_at"`
	UpdatedBy *personBody          `json:"updated_by"`
	Teeth     map[string]toothBody `json:"teeth"`
}

func toOdontogram(o domain.Odontogram) odontogramBody {
	b := odontogramBody{PatientID: o.PatientID, Revision: o.Revision, Teeth: make(map[string]toothBody, len(o.Teeth))}
	if o.UpdatedAt != nil {
		s := rfc3339(*o.UpdatedAt)
		b.UpdatedAt = &s
	}
	if o.UpdatedBy != nil {
		b.UpdatedBy = &personBody{ID: o.UpdatedBy.ID, FullName: o.UpdatedBy.FullName}
	}
	for id, t := range o.Teeth {
		b.Teeth[id] = toothBody{Condition: t.Condition, Note: t.Note}
	}
	return b
}

func (h *Handler) getOdontogram(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	o, err := h.svc.Odontogram(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toOdontogram(o))
}

func (h *Handler) putOdontogram(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		BaseRevision *int                 `json:"base_revision"`
		VisitID      string               `json:"visit_id"`
		Teeth        map[string]toothBody `json:"teeth"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	if req.BaseRevision == nil {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"base_revision": "is required"})
		return
	}
	teeth := make(map[string]domain.Tooth, len(req.Teeth))
	for id, t := range req.Teeth {
		teeth[id] = domain.Tooth{Condition: t.Condition, Note: t.Note}
	}
	o, err := h.svc.SaveOdontogram(r.Context(), who, r.PathValue("id"), service.OdontogramInput{BaseRevision: *req.BaseRevision, VisitID: req.VisitID, Teeth: teeth})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toOdontogram(o))
}

type revisionItem struct {
	Revision     int        `json:"revision"`
	SavedAt      string     `json:"saved_at"`
	SavedBy      personBody `json:"saved_by"`
	VisitID      *string    `json:"visit_id"`
	ChangedTeeth []string   `json:"changed_teeth"`
}

func (h *Handler) listOdontogramRevisions(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, cursor, ok := paging(w, q.Get("limit"), q.Get("cursor"))
	if !ok {
		return
	}
	res, err := h.svc.OdontogramRevisions(r.Context(), who, r.PathValue("id"), limit, cursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := page[revisionItem]{Data: make([]revisionItem, 0, len(res.Rows))}
	for _, rev := range res.Rows {
		changed := append([]string{}, rev.ChangedTeeth...)
		sort.Strings(changed)
		out.Data = append(out.Data, revisionItem{Revision: rev.Revision, SavedAt: rfc3339(rev.SavedAt),
			SavedBy: personBody{ID: rev.SavedBy.ID, FullName: rev.SavedBy.FullName}, VisitID: optional(rev.VisitID), ChangedTeeth: changed})
	}
	out.NextCursor = nextCursor(res.Next)
	writePHI(w, http.StatusOK, out)
}

// writeSketchError answers the errors only sketches and the odontogram produce and reports whether it did.
func writeSketchError(w http.ResponseWriter, err error) bool {
	var conflict *domain.RevisionConflictError
	switch {
	case errors.As(err, &conflict):
		httpx.ErrorDetails(w, http.StatusConflict, "revision_conflict", "Bagan gigi sudah diubah di tempat lain. Muat ulang sebelum menyimpan.",
			map[string]string{"current_revision": strconv.Itoa(conflict.Current)})
	case errors.Is(err, domain.ErrFilesUnavailable):
		httpx.Error(w, http.StatusServiceUnavailable, "files_unavailable", "Penyimpanan gambar belum tersedia.")
	default:
		return false
	}
	return true
}
