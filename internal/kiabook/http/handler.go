// Package kiabookhttp serves the digital Buku KIA endpoints the mother uses herself.
package kiabookhttp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/kiabook/domain"
	"github.com/sangmul/medikmu-backend/internal/kiabook/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

// Book is the subset of the service the HTTP layer needs.
type Book interface {
	BirthPlan(ctx context.Context, a authctx.Principal, memberID string) (service.BirthPlan, error)
	SetPlanItem(ctx context.Context, a authctx.Principal, memberID, itemID string, done bool) (service.BirthPlan, error)
	Movements(ctx context.Context, a authctx.Principal, memberID, date string, loc *time.Location) (service.MovementView, error)
	AddMovement(ctx context.Context, a authctx.Principal, memberID string, loc *time.Location) (service.MovementView, error)
	Milestones(ctx context.Context, a authctx.Principal, memberID string) (service.Milestones, error)
	Answer(ctx context.Context, a authctx.Principal, memberID, questionID string, answer *bool) (service.Milestones, error)
	Share(ctx context.Context, a authctx.Principal, memberID string) (service.Share, error)
	Book(ctx context.Context, a authctx.Principal, memberID string, parts []string) (pdf.File, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc       Book
	verify    httpx.TokenVerifier
	tapLimit  *httpx.Limiter
	bookLimit *httpx.Limiter
}

// Option customises a Handler.
type Option func(*Handler)

// WithTapLimiter limits baby movement taps per member (the app taps once per movement: 1 a second).
func WithTapLimiter(l *httpx.Limiter) Option { return func(h *Handler) { h.tapLimit = l } }

// WithBookLimiter limits PDF generation per account.
func WithBookLimiter(l *httpx.Limiter) Option { return func(h *Handler) { h.bookLimit = l } }

// New returns a Handler.
func New(svc Book, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the routes. Authorization lives in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(p string, f http.HandlerFunc) { mux.Handle(p, auth(f)) }
	route("GET /api/v1/kia/birth-plan", h.plan)
	route("PUT /api/v1/kia/birth-plan/items/{itemId}", h.setItem)
	route("GET /api/v1/kia/movement-counts", h.movements)
	route("POST /api/v1/kia/movement-counts", h.addMovement)
	route("GET /api/v1/kia/milestones", h.milestones)
	route("PUT /api/v1/kia/milestones/answers", h.answer)
	route("GET /api/v1/kia/share", h.share)
	route("GET /api/v1/kia/book/pdf", h.pdf)
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func memberQuery(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.URL.Query().Get("family_member_id")
	if id == "" {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"family_member_id": "wajib diisi"})
		return "", false
	}
	return id, true
}

// zone reads X-Timezone (an IANA name); anything else is Asia/Jakarta.
func zone(r *http.Request) *time.Location {
	if name := strings.TrimSpace(r.Header.Get("X-Timezone")); name != "" && len(name) <= 64 {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc
		}
	}
	return service.DefaultZone
}

func limited(w http.ResponseWriter, l *httpx.Limiter, key string) bool {
	if l == nil {
		return false
	}
	ok, retry := l.Allow(key)
	if ok {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
	httpx.Error(w, http.StatusTooManyRequests, "rate_limited", "Terlalu banyak permintaan. Coba lagi nanti.")
	return true
}

func planBody(p service.BirthPlan) map[string]any {
	items := make([]map[string]any, len(p.Items))
	for i, it := range p.Items {
		var detail any
		if it.Detail != nil {
			detail = *it.Detail
		}
		items[i] = map[string]any{"id": it.ID, "title": it.Title, "detail": detail, "done": it.Done}
	}
	var due, updated any
	if p.DueDate != nil {
		due = *p.DueDate
	}
	if p.UpdatedAt != nil {
		updated = p.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return map[string]any{"family_member_id": p.MemberID, "due_date": due, "birth_place_note": p.Note, "items": items, "done_count": p.DoneCount, "updated_at": updated}
}

func (h *Handler) plan(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	id, ok := memberQuery(w, r)
	if !ok {
		return
	}
	p, err := h.svc.BirthPlan(r.Context(), a, id)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, planBody(p))
}

func (h *Handler) setItem(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		MemberID string `json:"family_member_id"`
		Done     *bool  `json:"done"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	f := map[string]string{}
	if in.MemberID == "" {
		f["family_member_id"] = "wajib diisi"
	}
	if in.Done == nil {
		f["done"] = "wajib diisi (true atau false)"
	}
	if len(f) > 0 {
		writeError(w, &domain.ValidationError{Fields: f})
		return
	}
	p, err := h.svc.SetPlanItem(r.Context(), a, in.MemberID, r.PathValue("itemId"), *in.Done)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, planBody(p))
}

func movementBody(m service.MovementView) map[string]any {
	var since, completed, elapsed any
	if m.Since != nil {
		since = m.Since.Format(time.RFC3339)
	}
	if m.CompletedAt != nil {
		completed = m.CompletedAt.UTC().Format(time.RFC3339)
	}
	if m.ElapsedMinutes != nil {
		elapsed = *m.ElapsedMinutes
	}
	return map[string]any{"date": m.Date, "count": m.Count, "goal": m.Goal, "since": since, "elapsed_minutes": elapsed, "completed_at": completed}
}

func (h *Handler) movements(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	id, ok := memberQuery(w, r)
	if !ok {
		return
	}
	m, err := h.svc.Movements(r.Context(), a, id, r.URL.Query().Get("date"), zone(r))
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, movementBody(m))
}

func (h *Handler) addMovement(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		MemberID string `json:"family_member_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	if in.MemberID == "" {
		writeError(w, &domain.ValidationError{Fields: map[string]string{"family_member_id": "wajib diisi"}})
		return
	}
	if limited(w, h.tapLimit, a.UserID+":"+in.MemberID) {
		return
	}
	m, err := h.svc.AddMovement(r.Context(), a, in.MemberID, zone(r))
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, movementBody(m))
}

func milestonesBody(m service.Milestones) map[string]any {
	qs := make([]map[string]any, len(m.Questions))
	for i, q := range m.Questions {
		var ans any
		if q.Answer != nil {
			ans = *q.Answer
		}
		qs[i] = map[string]any{"id": q.ID, "question": q.Text, "answer": ans}
	}
	var band, label any
	if m.AgeBand != nil {
		band, label = *m.AgeBand, *m.AgeBandLabel
	}
	return map[string]any{"family_member_id": m.MemberID, "age_band": band, "age_band_label": label, "content_available": m.ContentAvailable, "bank_version": m.Version,
		"questions": qs, "yes_count": m.YesCount, "answered": m.Answered, "total": m.Total}
}

func (h *Handler) milestones(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	id, ok := memberQuery(w, r)
	if !ok {
		return
	}
	m, err := h.svc.Milestones(r.Context(), a, id)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, milestonesBody(m))
}

func (h *Handler) answer(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		MemberID   string          `json:"family_member_id"`
		QuestionID string          `json:"question_id"`
		Answer     json.RawMessage `json:"answer"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	f := map[string]string{}
	if in.MemberID == "" {
		f["family_member_id"] = "wajib diisi"
	}
	if in.QuestionID == "" {
		f["question_id"] = "wajib diisi"
	}
	var ans *bool
	switch string(in.Answer) {
	case "":
		f["answer"] = "wajib diisi (true, false atau null)"
	case "null":
	case "true", "false":
		v := string(in.Answer) == "true"
		ans = &v
	default:
		f["answer"] = "harus true, false atau null"
	}
	if len(f) > 0 {
		writeError(w, &domain.ValidationError{Fields: f})
		return
	}
	m, err := h.svc.Answer(r.Context(), a, in.MemberID, in.QuestionID, ans)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, milestonesBody(m))
}

func (h *Handler) share(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	id, ok := memberQuery(w, r)
	if !ok {
		return
	}
	s, err := h.svc.Share(r.Context(), a, id)
	if err != nil {
		writeError(w, err)
		return
	}
	grants := make([]map[string]any, len(s.Grants))
	for i, g := range s.Grants {
		grants[i] = map[string]any{"id": g.ID, "grantee": map[string]any{"type": "facility", "id": g.FacilityID, "name": g.FacilityName}, "scope": g.Scope, "access": g.Access,
			"allowed": g.Allowed, "locked": g.Locked, "updated_at": g.UpdatedAt.UTC().Format(time.RFC3339)}
	}
	var last any
	if s.LastUpdated != nil {
		last = map[string]any{"date": s.LastUpdated.Date, "by": s.LastUpdated.By}
	}
	respond(w, http.StatusOK, map[string]any{"grants": grants, "last_updated": last})
}

func (h *Handler) pdf(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	id, ok := memberQuery(w, r)
	if !ok {
		return
	}
	if limited(w, h.bookLimit, a.UserID) {
		return
	}
	var parts []string
	if p := r.URL.Query().Get("parts"); p != "" {
		parts = strings.Split(p, ",")
	}
	f, err := h.svc.Book(r.Context(), a, id, parts)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	pdf.Serve(w, f, r.URL.Query().Get("download") == "1")
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrFamilyMemberNotFound):
		httpx.Error(w, http.StatusNotFound, "family_member_not_found", "Anggota keluarga tidak ditemukan.")
	case errors.Is(err, domain.ErrItemNotFound):
		httpx.Error(w, http.StatusNotFound, "item_not_found", "Butir tidak ditemukan.")
	case errors.Is(err, domain.ErrQuestionNotFound):
		httpx.Error(w, http.StatusNotFound, "question_not_found", "Pertanyaan tidak ditemukan untuk usia anak saat ini.")
	case errors.Is(err, domain.ErrNoActivePregnancy):
		httpx.Error(w, http.StatusConflict, "no_active_pregnancy", "Belum ada kehamilan yang aktif.")
	case errors.Is(err, domain.ErrPDFNotReady):
		httpx.Error(w, http.StatusConflict, "pdf_not_ready", "Belum ada data untuk dicetak.")
	case errors.Is(err, domain.ErrMemberSexNotFemale):
		httpx.Error(w, http.StatusUnprocessableEntity, "member_sex_not_female", "Fitur ini hanya untuk anggota keluarga perempuan.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("kia book request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
