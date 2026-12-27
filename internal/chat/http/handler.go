// Package chathttp serves the chat endpoints for the patient app and the doctors of the web app.
package chathttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/chat/domain"
	"github.com/sangmul/medikmu-backend/internal/chat/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Chat is the subset of the service the HTTP layer needs.
type Chat interface {
	Start(ctx context.Context, a authctx.Principal, doctorID, memberID string) (domain.Conversation, bool, error)
	StartAsStaff(ctx context.Context, a authctx.Principal, patientID string) (domain.Conversation, bool, error)
	List(ctx context.Context, a authctx.Principal, in service.ListInput) (service.Page, error)
	Get(ctx context.Context, a authctx.Principal, id string) (domain.Conversation, error)
	SetStatus(ctx context.Context, a authctx.Principal, id, status string) (domain.Conversation, error)
	Messages(ctx context.Context, a authctx.Principal, id string, in service.MessagesInput) (service.MessagePage, error)
	Send(ctx context.Context, a authctx.Principal, id string, in service.SendInput) (service.Sent, error)
	MarkRead(ctx context.Context, a authctx.Principal, id, upTo string) (service.ReadResult, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc       Chat
	verify    httpx.TokenVerifier
	sendLimit *httpx.Limiter
}

// Option customises a Handler.
type Option func(*Handler)

// WithSendLimiter limits messages per account (30 a minute).
func WithSendLimiter(l *httpx.Limiter) Option { return func(h *Handler) { h.sendLimit = l } }

// New returns a Handler.
func New(svc Chat, verify httpx.TokenVerifier, opts ...Option) *Handler {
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
	route("POST /api/v1/conversations", h.start)
	route("GET /api/v1/conversations", h.list)
	route("GET /api/v1/conversations/{id}", h.get)
	route("PATCH /api/v1/conversations/{id}", h.patch)
	route("GET /api/v1/conversations/{id}/messages", h.messages)
	route("POST /api/v1/conversations/{id}/messages", h.send)
	route("POST /api/v1/conversations/{id}/read", h.read)
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func tsp(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ts(*t)
}

func MessageBody(m domain.Message, viewer string) map[string]any {
	body := map[string]any{
		"id": m.ID, "conversation_id": m.ConversationID, "type": m.Type, "text": m.Text,
		"sender": map[string]any{"role": m.SenderRole, "name": m.SenderName}, "mine": m.SenderRole == viewer,
		"sent_at": ts(m.SentAt), "delivered_at": ts(m.DeliveredAt), "read_at": tsp(m.ReadAt),
		"attachment": nil, "lab_result_id": nil, "client_message_id": nil,
	}
	if a := m.Attachment; a != nil {
		body["attachment"] = map[string]any{"file_id": a.FileID, "kind": a.Kind, "content_type": a.ContentType, "size_bytes": a.SizeBytes,
			"caption": a.Caption, "download_path": "/api/v1/files/" + a.FileID}
	}
	if m.LabResultID != "" {
		body["lab_result_id"] = m.LabResultID
	}
	if m.ClientMessageID != "" {
		body["client_message_id"] = m.ClientMessageID
	}
	return body
}

func lastMessageBody(m *domain.Message) any {
	if m == nil {
		return nil
	}
	return map[string]any{"id": m.ID, "sender_role": m.SenderRole, "type": m.Type, "preview": service.Preview(*m), "sent_at": ts(m.SentAt)}
}

// conversationBody is the shape of both the list items and the single conversation; the side decides who is described.
func conversationBody(c domain.Conversation, patientSide bool) map[string]any {
	body := map[string]any{
		"id": c.ID, "status": c.Status, "can_send": c.Status == domain.StatusOpen, "unread_count": c.Unread,
		"last_message": lastMessageBody(c.LastMessage), "updated_at": ts(c.UpdatedAt), "created_at": ts(c.CreatedAt),
	}
	if patientSide {
		body["doctor"] = map[string]any{"id": c.DoctorProfileID, "name": c.DoctorName, "avatar_tone": service.AvatarTone(c.DoctorProfileID)}
		body["family_member"] = map[string]any{"id": c.MemberID, "name": c.MemberName}
		body["reply_time"] = service.ReplyTime
		return body
	}
	body["patient"] = map[string]any{"id": nilIfEmpty(c.PatientID), "user_id": c.PatientUserID, "parent_name": c.ParentName, "child_name": c.MemberName}
	return body
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func isPatient(a authctx.Principal) bool { return a.UserID != "" && !a.HasFacility() }

func (h *Handler) start(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		DoctorID       string `json:"doctor_id"`
		FamilyMemberID string `json:"family_member_id"`
		PatientID      string `json:"patient_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	if !isPatient(a) {
		if in.PatientID == "" {
			writeError(w, &domain.ValidationError{Fields: map[string]string{"patient_id": "wajib diisi"}})
			return
		}
		c, created, err := h.svc.StartAsStaff(r.Context(), a, in.PatientID)
		if err != nil {
			writeError(w, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		respond(w, status, conversationBody(c, false))
		return
	}
	f := map[string]string{}
	if in.DoctorID == "" {
		f["doctor_id"] = "wajib diisi"
	}
	if in.FamilyMemberID == "" {
		f["family_member_id"] = "wajib diisi"
	}
	if len(f) > 0 {
		writeError(w, &domain.ValidationError{Fields: f})
		return
	}
	c, created, err := h.svc.Start(r.Context(), a, in.DoctorID, in.FamilyMemberID)
	if err != nil {
		writeError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	respond(w, status, conversationBody(c, true))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.ListInput{Query: q.Get("q"), UnreadOnly: q.Get("unread") == "true", Cursor: q.Get("cursor")}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeError(w, &domain.ValidationError{Fields: map[string]string{"limit": "harus berupa angka"}})
			return
		}
		in.Limit = n
	}
	page, err := h.svc.List(r.Context(), a, in)
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(page.Conversations))
	for i, c := range page.Conversations {
		items[i] = conversationBody(c, isPatient(a))
	}
	var next any
	if page.Next != "" {
		next = page.Next
	}
	respond(w, http.StatusOK, map[string]any{"conversations": items, "next_cursor": next})
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	c, err := h.svc.Get(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, conversationBody(c, isPatient(a)))
}

func (h *Handler) patch(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Status string `json:"status"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	c, err := h.svc.SetStatus(r.Context(), a, r.PathValue("id"), in.Status)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, conversationBody(c, isPatient(a)))
}

func (h *Handler) messages(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.MessagesInput{Before: q.Get("before"), After: q.Get("after")}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeError(w, &domain.ValidationError{Fields: map[string]string{"limit": "harus berupa angka"}})
			return
		}
		in.Limit = n
	}
	page, err := h.svc.Messages(r.Context(), a, r.PathValue("id"), in)
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(page.Messages))
	for i, m := range page.Messages {
		items[i] = MessageBody(m, page.Viewer)
	}
	var next any
	if page.Next != "" {
		next = page.Next
	}
	respond(w, http.StatusOK, map[string]any{"messages": items, "next_cursor": next, "unread_count": page.Unread})
}

func (h *Handler) send(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Type            string `json:"type"`
		Text            string `json:"text"`
		ClientMessageID string `json:"client_message_id"`
		LabResultID     string `json:"lab_result_id"`
		Attachment      *struct {
			FileID  string `json:"file_id"`
			Caption string `json:"caption"`
		} `json:"attachment"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	if h.sendLimit != nil {
		if ok, retry := h.sendLimit.Allow(a.UserID); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			httpx.Error(w, http.StatusTooManyRequests, "rate_limited", "Terlalu banyak pesan. Coba lagi sebentar.")
			return
		}
	}
	si := service.SendInput{Type: in.Type, Text: in.Text, ClientMessageID: in.ClientMessageID, LabResultID: in.LabResultID}
	if si.Type == "" {
		si.Type = domain.TypeText
	}
	if in.Attachment != nil {
		si.Attachment = &service.Attachment{FileID: in.Attachment.FileID, Caption: in.Attachment.Caption}
	}
	out, err := h.svc.Send(r.Context(), a, r.PathValue("id"), si)
	if err != nil {
		writeError(w, err)
		return
	}
	status := http.StatusCreated
	if !out.Created {
		status = http.StatusOK
	}
	viewer := domain.SenderDoctor
	if isPatient(a) {
		viewer = domain.SenderPatient
	}
	respond(w, status, MessageBody(out.Message, viewer))
}

func (h *Handler) read(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		UpTo string `json:"up_to_message_id"`
	}
	if r.ContentLength != 0 {
		if err := httpx.DecodeJSON(w, r, &in); err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
			return
		}
	}
	res, err := h.svc.MarkRead(r.Context(), a, r.PathValue("id"), in.UpTo)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"read_count": res.Read, "unread_count": res.Unread})
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrConversationNotFound):
		httpx.Error(w, http.StatusNotFound, "conversation_not_found", "Percakapan tidak ditemukan.")
	case errors.Is(err, domain.ErrDoctorNotFound):
		httpx.Error(w, http.StatusNotFound, "doctor_not_found", "Dokter tidak ditemukan.")
	case errors.Is(err, domain.ErrFamilyMemberNotFound):
		httpx.Error(w, http.StatusNotFound, "family_member_not_found", "Anggota keluarga tidak ditemukan.")
	case errors.Is(err, domain.ErrChatNotAllowed):
		httpx.Error(w, http.StatusForbidden, "chat_not_allowed", "Chat dengan dokter ini baru bisa dimulai setelah ada janji temu.")
	case errors.Is(err, domain.ErrPatientNotFound):
		httpx.Error(w, http.StatusNotFound, "patient_not_found", "Pasien tidak ditemukan.")
	case errors.Is(err, domain.ErrNoPatientAccount):
		httpx.Error(w, http.StatusUnprocessableEntity, "no_patient_account", "Pasien ini belum menghubungkan akun aplikasi Medikmu, jadi chat belum bisa dimulai.")
	case errors.Is(err, domain.ErrNoRecentBooking):
		httpx.Error(w, http.StatusForbidden, "no_recent_booking", "Chat hanya bisa dimulai dengan pasien yang punya janji temu atau kunjungan di fasilitas ini dalam 90 hari terakhir atau yang akan datang.")
	case errors.Is(err, domain.ErrConversationArchived):
		httpx.Error(w, http.StatusConflict, "conversation_archived", "Percakapan sudah diarsipkan. Buka kembali untuk mengirim pesan.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("chat request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
