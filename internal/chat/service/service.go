// Package service implements the chat use cases (#36). A conversation has two sides: the patient account that owns the family
// member, and the doctor (staff). Doctors see their own conversations, facility admins all of the facility's. Anyone else gets
// 404. Staff reads are audited (ids only); patient reads of their own chat are not. Message text is never logged, audited or
// put in a notification.
package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/chat/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ReplyTime is what the app shows under a doctor until doctors can set their own.
const ReplyTime = "Biasanya membalas dalam 4 jam"

// Service holds the use cases.
type Service struct {
	store    domain.Store
	doctors  domain.Doctors
	members  domain.Members
	bookings domain.Bookings
	files    domain.Files
	labs     domain.Labs
	notifier domain.Notifier
	events   domain.Events
	staffDoc domain.StaffDoctors
	accounts domain.PatientAccounts
	visits   domain.Visits
	audit    audit.Recorder
	now      func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithFiles allows photo and PDF attachments.
func WithFiles(f domain.Files) Option { return func(s *Service) { s.files = f } }

// WithLabs allows sharing a lab result in a message.
func WithLabs(l domain.Labs) Option { return func(s *Service) { s.labs = l } }

// WithNotifier tells the other side about a new message (ids only).
func WithNotifier(n domain.Notifier) Option { return func(s *Service) { s.notifier = n } }

// WithEvents delivers realtime events to the participants (#37).
func WithEvents(e domain.Events) Option { return func(s *Service) { s.events = e } }

// WithStaffStart lets a doctor open a conversation with a patient of their facility (the patient's app account, and a recent or
// upcoming booking or visit, are required). Without it staff cannot start one.
func WithStaffStart(d domain.StaffDoctors, a domain.PatientAccounts, v domain.Visits) Option {
	return func(s *Service) { s.staffDoc, s.accounts, s.visits = d, a, v }
}

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds a Service.
func New(store domain.Store, doctors domain.Doctors, members domain.Members, bookings domain.Bookings, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, doctors: doctors, members: members, bookings: bookings, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

func isPatient(a authctx.Principal) bool { return a.UserID != "" && !a.HasFacility() }

func isChatStaff(a authctx.Principal) bool {
	return a.HasFacility() && (a.Role == domain.RoleDoctor || a.Role == domain.RoleAdmin)
}

// side is the viewer's side of a conversation.
func side(a authctx.Principal) string {
	if isPatient(a) {
		return domain.SenderPatient
	}
	return domain.SenderDoctor
}

// access loads a conversation the caller takes part in; everything else is ErrConversationNotFound.
func (s *Service) access(ctx context.Context, a authctx.Principal, id string) (domain.Conversation, error) {
	if !isPatient(a) && !isChatStaff(a) {
		return domain.Conversation{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return domain.Conversation{}, domain.ErrConversationNotFound
	}
	c, err := s.store.Get(ctx, id, side(a))
	if err != nil {
		return domain.Conversation{}, err
	}
	switch {
	case isPatient(a) && c.PatientUserID == a.UserID:
	case isChatStaff(a) && c.FacilityID == a.FacilityID && (a.Role == domain.RoleAdmin || c.DoctorUserID == a.UserID):
	default:
		return domain.Conversation{}, domain.ErrConversationNotFound
	}
	return c, nil
}

func (s *Service) auditStaff(ctx context.Context, a authctx.Principal, action string, c *domain.Conversation) error {
	e := audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: action, Resource: "conversation"}
	if c != nil {
		e.ResourceID, e.PatientID = c.ID, c.PatientID
	}
	if err := s.audit.Record(ctx, e); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

// Start returns the conversation of (doctor, family member), creating it on first use. created is false when it existed.
// Only a patient account starts one, and only for a member with a booking with that doctor that is not cancelled.
func (s *Service) Start(ctx context.Context, a authctx.Principal, doctorID, memberID string) (domain.Conversation, bool, error) {
	if !isPatient(a) {
		return domain.Conversation{}, false, domain.ErrForbidden
	}
	if !uuidRe.MatchString(doctorID) {
		return domain.Conversation{}, false, domain.ErrDoctorNotFound
	}
	if !uuidRe.MatchString(memberID) {
		return domain.Conversation{}, false, domain.ErrFamilyMemberNotFound
	}
	m, err := s.members.Member(ctx, a.UserID, memberID)
	if err != nil {
		return domain.Conversation{}, false, err
	}
	d, err := s.doctors.Bookable(ctx, doctorID)
	if err != nil {
		return domain.Conversation{}, false, err
	}
	ok, err := s.bookings.HasBooking(ctx, a.UserID, m.ID, d.ProfileID)
	if err != nil {
		return domain.Conversation{}, false, err
	}
	if !ok {
		return domain.Conversation{}, false, domain.ErrChatNotAllowed
	}
	c, created, err := s.store.GetOrCreate(ctx, domain.Conversation{FacilityID: d.FacilityID, DoctorProfileID: d.ProfileID, DoctorUserID: d.UserID, MemberID: m.ID, PatientUserID: a.UserID})
	return c, created, err
}

// StartAsStaff returns the conversation between the calling doctor and a patient of their facility, creating it on first use
// (created is false when it existed). Privacy rule: only a doctor, only for a record of their own facility that is linked to an
// app account (the patient chose to connect it) and that has a booking or visit there which is not cancelled within the last 90
// days or in the future. The conversation is the same object the patient sees in the app; the patient is notified (ids only)
// when it is created. Nurses and admins cannot start one: they cannot read the conversation afterwards.
func (s *Service) StartAsStaff(ctx context.Context, a authctx.Principal, patientID string) (domain.Conversation, bool, error) {
	if !a.HasFacility() || a.Role != domain.RoleDoctor || s.staffDoc == nil || s.accounts == nil || s.visits == nil {
		return domain.Conversation{}, false, domain.ErrForbidden
	}
	if !uuidRe.MatchString(patientID) {
		return domain.Conversation{}, false, domain.ErrPatientNotFound
	}
	d, err := s.staffDoc.DoctorOf(ctx, a.FacilityID, a.UserID)
	if err != nil {
		return domain.Conversation{}, false, err
	}
	userID, memberID, found, err := s.accounts.AccountOf(ctx, a.FacilityID, patientID)
	if err != nil {
		return domain.Conversation{}, false, err
	}
	if !found {
		return domain.Conversation{}, false, domain.ErrNoPatientAccount
	}
	ok, err := s.visits.HasVisitSince(ctx, a.FacilityID, patientID, memberID, s.now().Add(-domain.StaffStartWindow))
	if err != nil {
		return domain.Conversation{}, false, err
	}
	if !ok {
		return domain.Conversation{}, false, domain.ErrNoRecentBooking
	}
	c, created, err := s.store.GetOrCreate(ctx, domain.Conversation{FacilityID: a.FacilityID, DoctorProfileID: d.ProfileID, DoctorUserID: a.UserID, MemberID: memberID, PatientUserID: userID})
	if err != nil {
		return domain.Conversation{}, false, err
	}
	// The conversation belongs to this facility and doctor, whatever an older row says.
	if c.FacilityID != a.FacilityID || c.DoctorUserID != a.UserID {
		return domain.Conversation{}, false, domain.ErrConversationNotFound
	}
	e := audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: "conversation.start", Resource: "conversation", ResourceID: c.ID, PatientID: patientID,
		Metadata: map[string]any{"created": created}}
	if err := s.audit.Record(ctx, e); err != nil {
		return domain.Conversation{}, false, fmt.Errorf("audit conversation.start: %w", err)
	}
	if created {
		s.notify(ctx, a, c)
	}
	return c, created, nil
}

// ListInput is GET /conversations.
type ListInput struct {
	Query      string
	UnreadOnly bool
	Limit      int
	Cursor     string
}

// Page is a page of conversations.
type Page struct {
	Conversations []domain.Conversation
	Next          string
}

// List returns the caller's conversations: a patient's own, a doctor's own, or a facility admin's whole facility.
func (s *Service) List(ctx context.Context, a authctx.Principal, in ListInput) (Page, error) {
	if !isPatient(a) && !isChatStaff(a) {
		return Page{}, domain.ErrForbidden
	}
	f := map[string]string{}
	q := strings.TrimSpace(in.Query)
	if utf8.RuneCountInString(q) > domain.MaxQueryRunes {
		f["q"] = fmt.Sprintf("must be at most %d characters", domain.MaxQueryRunes)
	}
	if in.Limit < 0 || in.Limit > domain.MaxListLimit {
		f["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxListLimit)
	}
	if len(f) > 0 {
		return Page{}, &domain.ValidationError{Fields: f}
	}
	lf := domain.ListFilter{Query: q, UnreadOnly: in.UnreadOnly, Viewer: side(a), Limit: in.Limit, Cursor: in.Cursor}
	if isPatient(a) {
		lf.PatientUserID = a.UserID
	} else {
		lf.FacilityID = a.FacilityID
		if a.Role == domain.RoleDoctor {
			lf.DoctorUserID = a.UserID
		}
	}
	list, next, err := s.store.List(ctx, lf)
	if errors.Is(err, domain.ErrInvalidCursor) {
		return Page{}, &domain.ValidationError{Fields: map[string]string{"cursor": "invalid"}}
	}
	if err != nil {
		return Page{}, err
	}
	if !isPatient(a) {
		if err := s.auditStaff(ctx, a, "conversation.list", nil); err != nil {
			return Page{}, err
		}
	}
	return Page{Conversations: list, Next: next}, nil
}

// Get returns a conversation the caller takes part in. Staff reads are audited.
func (s *Service) Get(ctx context.Context, a authctx.Principal, id string) (domain.Conversation, error) {
	c, err := s.access(ctx, a, id)
	if err != nil {
		return domain.Conversation{}, err
	}
	if !isPatient(a) {
		if err := s.auditStaff(ctx, a, "conversation.view", &c); err != nil {
			return domain.Conversation{}, err
		}
	}
	return c, nil
}

// SetStatus archives or reopens a conversation. Either side may.
func (s *Service) SetStatus(ctx context.Context, a authctx.Principal, id, status string) (domain.Conversation, error) {
	c, err := s.access(ctx, a, id)
	if err != nil {
		return domain.Conversation{}, err
	}
	if status != domain.StatusOpen && status != domain.StatusArchived {
		return domain.Conversation{}, &domain.ValidationError{Fields: map[string]string{"status": "must be open or archived"}}
	}
	if err := s.store.SetStatus(ctx, c.ID, status); err != nil {
		return domain.Conversation{}, err
	}
	c.Status = status
	return c, nil
}

// ---- messages ----

func encodeSeq(seq int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(`{"seq":` + strconv.FormatInt(seq, 10) + `}`))
}

func decodeSeq(c string) (int64, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	s := string(raw)
	if err != nil || !strings.HasPrefix(s, `{"seq":`) || !strings.HasSuffix(s, "}") {
		return 0, false
	}
	n, err := strconv.ParseInt(s[len(`{"seq":`):len(s)-1], 10, 64)
	return n, err == nil && n > 0
}

// MessagesInput is GET /conversations/{id}/messages. Before and After are cursors or message ids.
type MessagesInput struct {
	Limit  int
	Before string
	After  string
}

// MessagePage is a page of messages, ascending. Next is the cursor to pass as `before` for older messages, or as `after` when the
// request used `after`, and "" when there is nothing more.
type MessagePage struct {
	Messages []domain.Message
	Next     string
	Unread   int
	Viewer   string
}

func (s *Service) seqOf(ctx context.Context, convID, v string) (int64, bool, error) {
	if v == "" {
		return 0, true, nil
	}
	if n, ok := decodeSeq(v); ok {
		return n, true, nil
	}
	if uuidRe.MatchString(v) {
		m, err := s.store.Message(ctx, convID, v)
		if errors.Is(err, domain.ErrMessageNotFound) {
			return 0, false, nil
		}
		if err != nil {
			return 0, false, err
		}
		return m.Seq, true, nil
	}
	return 0, false, nil
}

// Messages returns a page of a conversation's messages. Staff reads are audited.
func (s *Service) Messages(ctx context.Context, a authctx.Principal, id string, in MessagesInput) (MessagePage, error) {
	c, err := s.access(ctx, a, id)
	if err != nil {
		return MessagePage{}, err
	}
	f := map[string]string{}
	if in.Limit < 0 || in.Limit > domain.MaxMessages {
		f["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxMessages)
	}
	if in.Before != "" && in.After != "" {
		f["after"] = "use either before or after"
	}
	before, okB, err := s.seqOf(ctx, c.ID, in.Before)
	if err != nil {
		return MessagePage{}, err
	}
	after, okA, err := s.seqOf(ctx, c.ID, in.After)
	if err != nil {
		return MessagePage{}, err
	}
	if !okB {
		f["before"] = "invalid"
	}
	if !okA {
		f["after"] = "invalid"
	}
	if len(f) > 0 {
		return MessagePage{}, &domain.ValidationError{Fields: f}
	}
	limit := in.Limit
	if limit == 0 {
		limit = domain.DefaultMessages
	}
	msgs, more, err := s.store.Messages(ctx, c.ID, domain.MessageQuery{Limit: limit, BeforeSeq: before, AfterSeq: after})
	if err != nil {
		return MessagePage{}, err
	}
	if !isPatient(a) {
		if err := s.auditStaff(ctx, a, "conversation.view", &c); err != nil {
			return MessagePage{}, err
		}
	}
	page := MessagePage{Messages: msgs, Unread: c.Unread, Viewer: side(a)}
	if more && len(msgs) > 0 {
		if after > 0 {
			page.Next = encodeSeq(msgs[len(msgs)-1].Seq)
		} else {
			page.Next = encodeSeq(msgs[0].Seq)
		}
	}
	return page, nil
}

// Attachment is the file part of a message to send.
type Attachment struct{ FileID, Caption string }

// SendInput is POST /conversations/{id}/messages.
type SendInput struct {
	ClientMessageID string
	Type            string
	Text            string
	Attachment      *Attachment
	LabResultID     string
}

// Sent is the stored message and whether it is new (false for a repeated client_message_id).
type Sent struct {
	Message domain.Message
	Created bool
}

// Send adds a message from the caller's side. Staff, even admins, send as the doctor.
func (s *Service) Send(ctx context.Context, a authctx.Principal, id string, in SendInput) (Sent, error) {
	c, err := s.access(ctx, a, id)
	if err != nil {
		return Sent{}, err
	}
	if c.Status == domain.StatusArchived {
		return Sent{}, domain.ErrConversationArchived
	}
	f := map[string]string{}
	text := strings.TrimSpace(in.Text)
	if utf8.RuneCountInString(text) > domain.MaxTextRunes {
		f["text"] = fmt.Sprintf("must be at most %d characters", domain.MaxTextRunes)
	}
	if in.ClientMessageID != "" && !uuidRe.MatchString(in.ClientMessageID) {
		f["client_message_id"] = "must be a uuid"
	}
	m := domain.Message{ConversationID: c.ID, SenderUserID: a.UserID, SenderRole: side(a), Type: in.Type, Text: text, ClientMessageID: in.ClientMessageID}
	var fileID string
	switch in.Type {
	case domain.TypeText:
		if text == "" {
			f["text"] = "required"
		}
	case domain.TypeImage:
		att, file, err := s.attachment(ctx, a, in.Attachment, f)
		if err != nil {
			return Sent{}, err
		}
		m.Attachment, fileID = att, file
	case domain.TypeLabResult:
		if !isPatient(a) {
			f["type"] = "only the parent can share a lab result"
			break
		}
		if !uuidRe.MatchString(in.LabResultID) {
			f["ref"] = "lab_result_id required"
			break
		}
		if s.labs == nil {
			f["type"] = "sharing lab results is not available"
			break
		}
		ok, err := s.labs.OwnsResult(ctx, a.UserID, c.MemberID, c.FacilityID, in.LabResultID)
		if err != nil {
			return Sent{}, err
		}
		if !ok {
			f["ref"] = "the lab result was not found"
			break
		}
		m.LabResultID = in.LabResultID
		if text == "" {
			m.Text = "Hasil lab"
		}
	default:
		f["type"] = "must be text, image or lab_result"
	}
	if len(f) > 0 {
		return Sent{}, &domain.ValidationError{Fields: f}
	}
	out, created, err := s.store.AddMessage(ctx, m)
	if err != nil {
		return Sent{}, err
	}
	if !created {
		return Sent{Message: out}, nil
	}
	if fileID != "" {
		if err := s.files.Attach(ctx, a.UserID, fileID, out.ID); err != nil {
			if derr := s.store.DeleteMessage(ctx, out.ID); derr != nil {
				slog.Error("remove message whose attachment failed", "message_id", out.ID, "error", derr)
			}
			return Sent{}, &domain.ValidationError{Fields: map[string]string{"attachment": "the file could not be attached"}}
		}
	}
	if m.LabResultID != "" {
		// A lab result shared with a doctor is an access to medical data: audit it, ids only.
		e := audit.Entry{FacilityID: c.FacilityID, ActorID: a.UserID, ActorRole: "patient", Action: "conversation.lab_share", Resource: "lab_result", ResourceID: m.LabResultID, PatientID: c.PatientID,
			Metadata: map[string]any{"conversation_id": c.ID}}
		if err := s.audit.Record(ctx, e); err != nil {
			return Sent{}, fmt.Errorf("audit conversation.lab_share: %w", err)
		}
	}
	s.notify(ctx, a, c)
	s.publishNew(ctx, a, c, out)
	return Sent{Message: out, Created: true}, nil
}

// attachment checks the file of an image message: the sender's own, ready, unattached, of the chat purpose.
func (s *Service) attachment(ctx context.Context, a authctx.Principal, in *Attachment, f map[string]string) (*domain.Attachment, string, error) {
	if in == nil || !uuidRe.MatchString(in.FileID) {
		f["attachment"] = "file_id required"
		return nil, "", nil
	}
	if s.files == nil {
		f["attachment"] = "attachments are not available"
		return nil, "", nil
	}
	caption := strings.TrimSpace(in.Caption)
	if utf8.RuneCountInString(caption) > domain.MaxCaptionRunes {
		f["attachment"] = fmt.Sprintf("caption must be at most %d characters", domain.MaxCaptionRunes)
		return nil, "", nil
	}
	info, ok, err := s.files.Uploaded(ctx, a.UserID, in.FileID)
	if err != nil {
		return nil, "", err
	}
	kind := ""
	switch {
	case !ok || info.Purpose != "chat_attachment":
		f["attachment"] = "the file was not found or is not ready"
	case strings.HasPrefix(info.ContentType, "image/"):
		kind = "image"
	case info.ContentType == "application/pdf":
		kind = "pdf"
	default:
		f["attachment"] = "only images and PDF files can be sent"
	}
	if kind == "" {
		return nil, "", nil
	}
	return &domain.Attachment{FileID: info.ID, Kind: kind, ContentType: info.ContentType, SizeBytes: info.SizeBytes, Caption: caption}, info.ID, nil
}

// notify tells the other side. The text never goes into it, and a failure never fails the send.
func (s *Service) notify(ctx context.Context, a authctx.Principal, c domain.Conversation) {
	if s.notifier == nil {
		return
	}
	n := domain.Notice{ConversationID: c.ID, MemberID: c.MemberID}
	if isPatient(a) {
		n.ToUserID, n.FacilityID = c.DoctorUserID, c.FacilityID
	} else {
		n.ToUserID = c.PatientUserID
	}
	if err := s.notifier.NewMessage(ctx, n); err != nil {
		slog.Warn("chat notification failed", "conversation_id", c.ID, "error", err)
	}
}

// ReadResult is POST /conversations/{id}/read.
type ReadResult struct{ Read, Unread int }

// MarkRead marks the other side's messages up to upTo (a message id or cursor; empty = all) as read, once.
func (s *Service) MarkRead(ctx context.Context, a authctx.Principal, id, upTo string) (ReadResult, error) {
	c, err := s.access(ctx, a, id)
	if err != nil {
		return ReadResult{}, err
	}
	seq, ok, err := s.seqOf(ctx, c.ID, upTo)
	if err != nil {
		return ReadResult{}, err
	}
	if !ok {
		return ReadResult{}, &domain.ValidationError{Fields: map[string]string{"up_to_message_id": "invalid"}}
	}
	n, err := s.store.MarkRead(ctx, c.ID, side(a), seq, s.now().UTC())
	if err != nil {
		return ReadResult{}, err
	}
	left, err := s.store.Unread(ctx, c.ID, side(a))
	if err != nil {
		return ReadResult{}, err
	}
	if n > 0 && s.events != nil {
		upToID := ""
		if uuidRe.MatchString(upTo) {
			upToID = upTo
		} else if c.LastMessage != nil {
			upToID = c.LastMessage.ID
		}
		s.events.MessageRead(s.otherUser(a, c), c.ID, a.UserID, upToID, s.now().UTC())
	}
	return ReadResult{Read: n, Unread: left}, nil
}

// CanReadFile tells whether the caller may download the file of a message: a participant of its conversation.
func (s *Service) CanReadFile(ctx context.Context, a authctx.Principal, messageID string) (bool, error) {
	convID, err := s.store.MessageConversation(ctx, messageID)
	if errors.Is(err, domain.ErrMessageNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := s.access(ctx, a, convID); err != nil {
		if errors.Is(err, domain.ErrConversationNotFound) || errors.Is(err, domain.ErrForbidden) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// AvatarTone is a stable colour for a doctor without a photo.
func AvatarTone(id string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return []string{"purple", "blue", "orange", "teal"}[h.Sum32()%4]
}

// Preview is the one-line text shown in a list: attachments and lab results are named, never their content.
func Preview(m domain.Message) string {
	switch m.Type {
	case domain.TypeImage:
		return "[Foto]"
	case domain.TypeLabResult:
		return "[Hasil lab]"
	}
	r := []rune(strings.Join(strings.Fields(m.Text), " "))
	if len(r) > domain.PreviewRunes {
		return string(r[:domain.PreviewRunes]) + "…"
	}
	return string(r)
}

// otherUser is the participant on the other side of the caller.
func (s *Service) otherUser(a authctx.Principal, c domain.Conversation) string {
	if isPatient(a) {
		return c.DoctorUserID
	}
	return c.PatientUserID
}

// publishNew tells both sides of a conversation (the sender's other devices too) about a message.
func (s *Service) publishNew(ctx context.Context, a authctx.Principal, c domain.Conversation, m domain.Message) {
	if s.events == nil {
		return
	}
	other := side(a)
	rcv := domain.SenderDoctor
	if other == domain.SenderDoctor {
		rcv = domain.SenderPatient
	}
	if n, err := s.store.Unread(ctx, c.ID, rcv); err == nil {
		s.events.MessageNew(s.otherUser(a, c), m, rcv, n)
	}
	if n, err := s.store.Unread(ctx, c.ID, other); err == nil {
		s.events.MessageNew(a.UserID, m, other, n)
	}
}

// Counterpart is the other participant of a conversation the caller takes part in (typing, read frames).
func (s *Service) Counterpart(ctx context.Context, a authctx.Principal, id string) (string, error) {
	c, err := s.access(ctx, a, id)
	if err != nil {
		return "", err
	}
	return s.otherUser(a, c), nil
}

// Counterparts are the users the caller shares a conversation with (presence).
func (s *Service) Counterparts(ctx context.Context, a authctx.Principal) ([]string, error) {
	if !isPatient(a) && !isChatStaff(a) {
		return nil, nil
	}
	f := domain.ListFilter{}
	if isPatient(a) {
		f.PatientUserID = a.UserID
	} else {
		f.FacilityID = a.FacilityID
		if a.Role == domain.RoleDoctor {
			f.DoctorUserID = a.UserID
		}
	}
	return s.store.Counterparts(ctx, f)
}
