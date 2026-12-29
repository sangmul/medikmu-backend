// Package domain holds the family module: the patient app's own list of people an account manages
// (themselves, children, parents). This data belongs to an account (user_id), not to a facility.
package domain

import (
	"context"
	"crypto/sha256"
	"errors"
	"time"
)

// MaxMembersPerUser caps the list size (abuse guard; far above any real family).
const MaxMembersPerUser = 20

// Relations.
const (
	RelationSelf    = "self"
	RelationSpouse  = "spouse"
	RelationChild   = "child"
	RelationParent  = "parent"
	RelationSibling = "sibling"
	RelationOther   = "other"
)

// Member is a person managed by a patient app account.
type Member struct {
	ID         string
	UserID     string
	FullName   string
	Relation   string
	Sex        string // F | M
	BirthDate  time.Time
	NIK        string // 16 digits, optional
	AvatarTone string // purple | blue | orange | teal

	// BPJS card (optional). Whether the card is active needs BPJS integration and is not stored.
	BPJSNumber     string // 13 digits
	BPJSHolderName string
	BPJSClass      int // 1..3, 0 when unknown

	CreatedAt time.Time
	UpdatedAt time.Time
}

// Sentinel errors.
var (
	ErrNotFound     = errors.New("family member not found")
	ErrNIKTaken     = errors.New("nik already on this account")
	ErrLimitReached = errors.New("family member limit reached")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Store is the persistence port. Every method is scoped to the owning account: another account's member is
// indistinguishable from a missing one (ErrNotFound).
type Store interface {
	List(ctx context.Context, userID string) ([]Member, error)
	Get(ctx context.Context, userID, id string) (Member, error)
	Create(ctx context.Context, userID string, m Member) (Member, error) // ErrNIKTaken, ErrLimitReached
	Update(ctx context.Context, userID string, m Member) (Member, error) // ErrNotFound, ErrNIKTaken
	SetNIK(ctx context.Context, userID, id, nik string) (Member, error)  // ErrNotFound, ErrNIKTaken
	Delete(ctx context.Context, userID, id string) error                 // ErrNotFound
}

// BPJS status (Phase 3 #38). The integration is optional: without a client the card is shown with an unknown status.
var (
	ErrBPJSNotSet      = errors.New("bpjs card not set")
	ErrBPJSUnavailable = errors.New("bpjs integration unavailable")
)

// BPJSSource names where a status came from.
const BPJSSource = "bpjs_vclaim"

// BPJSResult is what the integration answers for a card number.
type BPJSResult struct {
	Active bool
	Text   string // "Aktif", "Tidak aktif", ...
}

// BPJSClient asks BPJS whether a card is active. A fake serves the tests; production credentials are a partnership with BPJS and
// are not configured yet.
type BPJSClient interface {
	Check(ctx context.Context, number string) (BPJSResult, error)
}

// BPJSStatus is a stored check.
type BPJSStatus struct {
	Active    bool
	Text      string
	Source    string
	CheckedAt time.Time
}

// BPJSStore caches checks per member. Save replaces; Get returns nil when there is none for this number hash.
type BPJSStore interface {
	GetBPJS(ctx context.Context, userID, memberID string, numberHash []byte) (*BPJSStatus, error)
	SaveBPJS(ctx context.Context, userID, memberID string, numberHash []byte, st BPJSStatus) error
	// BPJSStatuses returns the caches of all of an account's members whose hash matches the current card (keyed by member id).
	BPJSStatuses(ctx context.Context, userID string) (map[string]BPJSStatus, error)
}

// NumberHash ties a cached status to the card it was checked for without storing the number again.
func NumberHash(number string) []byte {
	h := sha256.Sum256([]byte(number))
	return h[:]
}
