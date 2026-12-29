// Package domain holds the files module's types, rules and storage port. No HTTP or SQL here.
package domain

import (
	"context"
	"errors"
	"time"
)

// Purposes. Facility-owned purposes carry a facility once attached; the rest belong to the uploader until a
// module attaches them to a parent resource.
const (
	PurposePermitDocument    = "permit_document"
	PurposeFacilityLogo      = "facility_logo"
	PurposePractitionerPhoto = "practitioner_photo"
	PurposeLabResult         = "lab_result"
	PurposeSketch            = "sketch"
	PurposeReportPDF         = "report_pdf"
	PurposeAvatar            = "avatar"
	PurposeChatAttachment    = "chat_attachment"
	PurposeMedicalDocument   = "medical_document"
	PurposeLabReport         = "lab_report"
)

// Statuses.
const (
	StatusPending     = "pending"
	StatusReady       = "ready"
	StatusQuarantined = "quarantined" // hook for malware scanning; never downloadable
	StatusDeleted     = "deleted"
)

// Rule is what a purpose allows.
type Rule struct {
	Types   []string
	MaxSize int64
	// Medical means downloads are audited (IDs only).
	Medical bool
}

const mib = 1 << 20

var (
	images = []string{"image/jpeg", "image/png", "image/webp"}
	docs   = []string{"application/pdf", "image/jpeg", "image/png"}
)

// Rules maps each purpose to its limits.
var Rules = map[string]Rule{
	PurposePermitDocument:    {Types: docs, MaxSize: 10 * mib},
	PurposeFacilityLogo:      {Types: images, MaxSize: 2 * mib},
	PurposePractitionerPhoto: {Types: images, MaxSize: 2 * mib},
	PurposeAvatar:            {Types: images, MaxSize: 5 * mib},
	PurposeChatAttachment:    {Types: append(append([]string{}, images...), "application/pdf"), MaxSize: 10 * mib, Medical: true},
	PurposeMedicalDocument:   {Types: docs, MaxSize: 20 * mib, Medical: true},
	PurposeLabReport:         {Types: docs, MaxSize: 20 * mib, Medical: true},
	PurposeLabResult:         {Types: docs, MaxSize: 20 * mib, Medical: true},
	PurposeSketch:            {Types: docs, MaxSize: 20 * mib, Medical: true},
	PurposeReportPDF:         {Types: docs, MaxSize: 20 * mib, Medical: true},
}

// File is the metadata of an uploaded object.
type File struct {
	ID             string
	OwnerUserID    string
	FacilityID     string // empty until attached to a facility
	Purpose        string
	StorageKey     string
	FileName       string
	ContentType    string
	SizeBytes      int64
	SHA256         string // lowercase hex
	Status         string
	AttachedToType string // empty while unattached
	AttachedToID   string
	CreatedAt      time.Time
}

// Attached reports whether a module or facility has claimed the file.
func (f File) Attached() bool { return f.AttachedToType != "" || f.FacilityID != "" }

// Sentinel errors. Visibility failures are always ErrNotFound so files cannot be probed.
var (
	ErrNotFound         = errors.New("file not found")
	ErrTooLarge         = errors.New("file too large")
	ErrUnsupportedType  = errors.New("unsupported media type")
	ErrNotUploaded      = errors.New("file not uploaded")
	ErrMismatch         = errors.New("file does not match what was declared")
	ErrNotReady         = errors.New("file not ready")
	ErrInUse            = errors.New("file in use")
	ErrForbidden        = errors.New("forbidden")
	ErrStorageUnsetup   = errors.New("storage not configured")
	ErrAlreadyAttached  = errors.New("file already attached")
	ErrPurposeMismatch  = errors.New("file purpose does not fit")
	ErrNotAttachableNow = errors.New("file not ready to attach")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Store is the persistence port.
type Store interface {
	Insert(ctx context.Context, f File) (File, error)
	ByID(ctx context.Context, id string) (File, error)
	// MarkReady sets status ready only from pending; it reports whether it changed the row.
	MarkReady(ctx context.Context, id string) (bool, error)
	MarkDeleted(ctx context.Context, id string) error
	// Attach claims an unattached ready file for a parent resource; ErrAlreadyAttached if claimed.
	Attach(ctx context.Context, id, ownerUserID, attachedType, attachedID string) error
	// AttachToFacility claims the owner's ready, unattached files of the given purpose for a facility, all or
	// nothing. Files already attached to that same facility are accepted again (idempotent).
	AttachToFacility(ctx context.Context, ownerUserID, facilityID, purpose string, fileIDs []string) error
	// CheckAttachable is AttachToFacility without writing: ErrNotFound unless every id would be accepted.
	CheckAttachable(ctx context.Context, ownerUserID, facilityID, purpose string, fileIDs []string) error
	// Stale returns files to garbage-collect: pending older than pendingBefore, or ready, unattached and
	// older than readyBefore (avatars excluded).
	Stale(ctx context.Context, pendingBefore, readyBefore time.Time, limit int) ([]File, error)
}
