// Package domain holds the chat module (#36): conversations between a parent (a patient account) and a doctor about one family
// member, and their messages. REST only: real-time delivery is a separate gateway, and REST works alone (history, polling).
package domain

import (
	"context"
	"errors"
	"time"
)

// Errors. Handlers map them to HTTP statuses.
var (
	ErrForbidden            = errors.New("forbidden")
	ErrConversationNotFound = errors.New("conversation not found")
	ErrDoctorNotFound       = errors.New("doctor not found")
	ErrFamilyMemberNotFound = errors.New("family member not found")
	ErrChatNotAllowed       = errors.New("chat not allowed")
	ErrConversationArchived = errors.New("conversation archived")
	ErrMessageNotFound      = errors.New("message not found")
	ErrInvalidCursor        = errors.New("invalid cursor")
	ErrPatientNotFound      = errors.New("patient not found")
	ErrNoPatientAccount     = errors.New("patient has no app account")
	ErrNoRecentBooking      = errors.New("no recent booking or visit")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Sides of a conversation.
const (
	SenderPatient = "patient"
	SenderDoctor  = "doctor"
)

// Conversation statuses.
const (
	StatusOpen     = "open"
	StatusArchived = "archived"
)

// Message types a client may send, and the server-made ones.
const (
	TypeText      = "text"
	TypeImage     = "image"
	TypeLabResult = "lab_result"
	TypeBooking   = "booking"
	TypeSystem    = "system"
)

// Limits.
const (
	MaxTextRunes    = 4000
	MaxCaptionRunes = 200
	DefaultLimit    = 20
	DefaultMessages = 30
	MaxMessages     = 100
	MaxListLimit    = 50
	MaxQueryRunes   = 80
	PreviewRunes    = 80
)

// Staff roles that may use chat. Doctors see their own conversations, admins the facility's.
const (
	RoleDoctor = "doctor"
	RoleAdmin  = "admin"
)

// Attachment is a file in a message.
type Attachment struct {
	FileID      string
	Kind        string // image | pdf
	ContentType string
	SizeBytes   int64
	Caption     string
}

// Message is one chat message.
type Message struct {
	ID              string
	Seq             int64
	ConversationID  string
	SenderUserID    string
	SenderRole      string
	SenderName      string
	Type            string
	Text            string
	Attachment      *Attachment
	LabResultID     string
	ClientMessageID string
	SentAt          time.Time
	DeliveredAt     time.Time
	ReadAt          *time.Time
}

// Conversation is a thread, with the names both sides see.
type Conversation struct {
	ID              string
	FacilityID      string
	DoctorProfileID string
	DoctorUserID    string
	DoctorName      string
	MemberID        string
	MemberName      string
	PatientUserID   string
	ParentName      string
	PatientID       string // the member's linked record at the facility, "" when none
	Status          string
	LastMessage     *Message
	Unread          int
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// ListFilter selects conversations. Exactly one of PatientUserID and FacilityID is set; DoctorUserID narrows staff to a doctor.
type ListFilter struct {
	PatientUserID string
	FacilityID    string
	DoctorUserID  string
	Query         string
	UnreadOnly    bool
	Viewer        string // the side that is reading: unread counts the other side's messages
	Limit         int
	Cursor        string
}

// MessageQuery selects a page of messages: the newest Limit, those before BeforeSeq, or those after AfterSeq.
type MessageQuery struct {
	Limit     int
	BeforeSeq int64
	AfterSeq  int64
}

// Store persists conversations and messages.
type Store interface {
	// GetOrCreate returns the conversation of (doctor profile, member), creating it when there is none.
	GetOrCreate(ctx context.Context, c Conversation) (Conversation, bool, error)
	Get(ctx context.Context, id, viewer string) (Conversation, error)
	List(ctx context.Context, f ListFilter) ([]Conversation, string, error)
	SetStatus(ctx context.Context, id, status string) error
	// AddMessage stores a message and moves the conversation up. A repeated client_message_id returns the stored message and
	// created=false.
	AddMessage(ctx context.Context, m Message) (Message, bool, error)
	// DeleteMessage removes a message that could not be completed (an attachment that failed to attach).
	DeleteMessage(ctx context.Context, id string) error
	Message(ctx context.Context, conversationID, id string) (Message, error)
	// Messages returns a page ascending, and whether there are more in the direction of travel (older, or newer for After).
	Messages(ctx context.Context, conversationID string, q MessageQuery) ([]Message, bool, error)
	// MarkRead sets read_at on the other side's unread messages up to uptoSeq (0 = all) and returns how many.
	MarkRead(ctx context.Context, conversationID, viewer string, uptoSeq int64, at time.Time) (int, error)
	Unread(ctx context.Context, conversationID, viewer string) (int, error)
	// Counterparts lists the users the filter's side shares a conversation with (presence).
	Counterparts(ctx context.Context, f ListFilter) ([]string, error)
	// MessageConversation returns the conversation id of a message, for file access.
	MessageConversation(ctx context.Context, messageID string) (string, error)
}

// Doctor is a bookable doctor of the public directory.
type Doctor struct {
	ProfileID  string
	UserID     string
	FacilityID string
	Name       string
}

// Doctors is the consumer-side port to the directory.
type Doctors interface {
	Bookable(ctx context.Context, profileID string) (Doctor, error)
}

// Member is a family member the caller owns.
type Member struct{ ID, Name string }

// Members is the access rule: ErrFamilyMemberNotFound for a member the user does not own.
type Members interface {
	Member(ctx context.Context, userID, memberID string) (Member, error)
}

// Bookings tells whether the member has a booking with the doctor that is not cancelled.
type Bookings interface {
	HasBooking(ctx context.Context, userID, memberID, doctorProfileID string) (bool, error)
}

// StaffDoctors resolves the calling doctor's directory profile at their facility, for a staff-initiated chat.
type StaffDoctors interface {
	DoctorOf(ctx context.Context, facilityID, userID string) (Doctor, error)
}

// PatientAccounts resolves a facility's patient record to the app account and family member it is linked to. found is false
// when the record has no active link.
type PatientAccounts interface {
	AccountOf(ctx context.Context, facilityID, patientID string) (userID, memberID string, found bool, err error)
}

// Visits tells whether the patient has a booking or visit at the facility that is not cancelled and starts at or after since.
type Visits interface {
	HasVisitSince(ctx context.Context, facilityID, patientID, memberID string, since time.Time) (bool, error)
}

// StaffStartWindow is how far back a past booking or visit still allows staff to open a chat; future ones always allow it.
const StaffStartWindow = 90 * 24 * time.Hour

// FileInfo is an uploaded, ready, unattached file of the sender.
type FileInfo struct {
	ID, Purpose, ContentType string
	SizeBytes                int64
}

// Files is the consumer-side port to the files module. Uploaded returns ErrMessageNotFound-free errors: any failure to find
// the file is reported as ok=false.
type Files interface {
	Uploaded(ctx context.Context, userID, fileID string) (FileInfo, bool, error)
	Attach(ctx context.Context, userID, fileID, messageID string) error
}

// Labs tells whether a lab result belongs to the member's record at the conversation's facility, where the doctor can already
// read it. Results of other facilities cannot be shared in chat.
type Labs interface {
	OwnsResult(ctx context.Context, userID, memberID, facilityID, resultID string) (bool, error)
}

// Notice is what a recipient is told: a new message, with ids only and no text.
type Notice struct {
	ToUserID       string
	FacilityID     string // set for a staff recipient
	ConversationID string
	MemberID       string
}

// Notifier tells the other side about a new message. It never carries message text.
type Notifier interface {
	NewMessage(ctx context.Context, n Notice) error
}

// Events delivers realtime events (#37) to participants. The chat service has decided who the participants are; the other side
// is a gateway that only delivers. Nothing here is required: without it REST still works.
type Events interface {
	// MessageNew tells a participant about a stored message; viewer is that participant's side and unread their unread count.
	MessageNew(toUserID string, m Message, viewer string, unread int)
	// MessageRead tells the sender that the other side read messages up to a message.
	MessageRead(toUserID, conversationID, readerUserID, upToMessageID string, at time.Time)
}
