// Package domain holds the audit log read model: entries, filters and the store port. No HTTP or SQL here.
package domain

import (
	"context"
	"errors"
	"time"
)

// FormerMember is shown as the actor's name when the user is no longer a member of the facility.
const FormerMember = "Mantan anggota"

// Roles that may appear in the feed (the same set the facilities module hands out).
var Roles = map[string]bool{"admin": true, "doctor": true, "nurse": true, "pharmacist": true, "finance": true, "staff": true}

// Limits.
const (
	DefaultLimit   = 50
	MaxLimit       = 100
	MaxExportRows  = 100_000
	MaxRangeDays   = 366
	MaxQueryLength = 80
)

var (
	ErrForbidden     = errors.New("forbidden")
	ErrInvalidAction = errors.New("invalid action")
	ErrRangeTooLarge = errors.New("export range too large")
)

// ValidationError lists invalid fields (name -> reason). Code overrides the API error code (default invalid_request).
type ValidationError struct {
	Fields map[string]string
	Code   string
}

func (e *ValidationError) Error() string { return "validation failed" }

// Actor is who did it, resolved when the feed is read.
type Actor struct {
	UserID string // empty when unknown (system or unauthenticated)
	Name   string
	Role   string
}

// Entry is one row of the feed. Metadata holds IDs, enums and amounts only.
type Entry struct {
	ID           string
	At           time.Time
	Actor        Actor
	Action       string
	ResourceType string
	ResourceID   string
	PatientID    string // empty when none
	Metadata     map[string]any
	IP           string
}

// Filter narrows the feed. From is inclusive and To exclusive (the service converts the caller's calendar days).
type Filter struct {
	FacilityID   string
	From, To     *time.Time
	ActorID      string
	Role         string
	Action       string // exact code, or a prefix when it ends with "."
	PatientID    string
	ResourceType string
	Q            string
}

// Cursor is the keyset position: entries strictly older than (At, ID) come next.
type Cursor struct {
	At time.Time
	ID string
}

// NewEvent is a client-originated event to append.
type NewEvent struct {
	FacilityID   string
	ActorID      string
	ActorRole    string
	IP           string
	Action       string
	ResourceType string
	ResourceID   string
	PatientID    string
	Metadata     map[string]any
}

// Store is the persistence port. Every method filters by facility.
type Store interface {
	// List returns up to limit entries, newest first, after the cursor (nil: from the newest).
	List(ctx context.Context, f Filter, after *Cursor, limit int) ([]Entry, error)
	// Count returns how many entries match, stopping at max+1.
	Count(ctx context.Context, f Filter, max int) (int, error)
	// Stream calls fn for up to max matching entries, newest first.
	Stream(ctx context.Context, f Filter, max int, fn func(Entry) error) error
	// Insert appends a client event and returns its id.
	Insert(ctx context.Context, e NewEvent) (string, error)
}
