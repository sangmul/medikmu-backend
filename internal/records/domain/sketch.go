package domain

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Sketches (Phase 2 #18): the doctor's annotated drawing on a template, kept as a flattened image (a file of the files
// module) plus numbered pins. Only doctors reach sketches; removing one is also open to the facility admin.

// CanUseSketches reports whether a role may create and read sketches and the odontogram.
func CanUseSketches(role string) bool { return role == roleDoctor }

// CanRemoveAnySketch reports whether a role may remove a sketch somebody else made (the facility admin).
func CanRemoveAnySketch(role string) bool { return role == roleAdmin }

// Limits.
const (
	MaxPins             = 50
	MaxPinTitleRunes    = 100
	MaxPinNoteRunes     = 500
	MaxSketchSide       = 5000
	MaxSketchImageBytes = 2 << 20
	DefaultSketchList   = 20
	MaxSketchList       = 100
)

// sketchTemplates are the template ids of the web app (drawTemplates.tsx).
var sketchTemplates = []string{
	"face-front", "face-left", "face-right", "body", "body-back", "abdomen", "hand", "foot", "blank", "teeth-adult",
	"teeth-child", "jaw-upper", "jaw-lower", "xray", "eye-front", "optic-nerve", "retina", "cornea", "eyelid", "fetal",
	"pelvis", "cervix", "placenta", "breast", "ent", "throat", "nose", "larynx", "sinus", "neuro", "dermatomes", "brain",
	"knee", "shoulder", "hip", "spine", "chest", "chest-back", "lung-zones", "airway", "chest-xray",
}

// ValidSketchTemplate reports whether id is a known template.
func ValidSketchTemplate(id string) bool { return slices.Contains(sketchTemplates, id) }

// SketchImageTypes are the media types a sketch image may have.
var SketchImageTypes = []string{"image/png", "image/jpeg"}

var pinColorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// Pin is a numbered mark on the image (x and y in pixels of the image).
type Pin struct {
	N     int
	X, Y  float64
	Color string
	Title string
	Note  string
}

// ValidatePins checks the pins against the image size and returns the failing fields. "pins" holds the count rule,
// "pins.<index>.<field>" the others.
func ValidatePins(pins []Pin, width, height int) map[string]string {
	if len(pins) > MaxPins {
		return map[string]string{"pins": fmt.Sprintf("at most %d pins", MaxPins)}
	}
	fields := map[string]string{}
	seen := map[int]bool{}
	for i, p := range pins {
		f := func(name string) string { return fmt.Sprintf("pins.%d.%s", i, name) }
		switch {
		case p.N < 1 || p.N > MaxPins:
			fields[f("n")] = fmt.Sprintf("must be between 1 and %d", MaxPins)
		case seen[p.N]:
			fields[f("n")] = "duplicate pin number"
		}
		seen[p.N] = true
		if p.X < 0 || p.X > float64(width) {
			fields[f("x")] = "must be between 0 and the image width"
		}
		if p.Y < 0 || p.Y > float64(height) {
			fields[f("y")] = "must be between 0 and the image height"
		}
		if !pinColorRe.MatchString(p.Color) {
			fields[f("color")] = "must be a #rrggbb color"
		}
		if utf8.RuneCountInString(p.Title) > MaxPinTitleRunes {
			fields[f("title")] = fmt.Sprintf("must be %d characters or less", MaxPinTitleRunes)
		}
		if utf8.RuneCountInString(p.Note) > MaxPinNoteRunes {
			fields[f("note")] = fmt.Sprintf("must be %d characters or less", MaxPinNoteRunes)
		}
	}
	if len(fields) == 0 {
		return nil
	}
	return fields
}

// ValidSketchTitle reports whether the title is non-blank and within the limit.
func ValidSketchTitle(t string) bool {
	return strings.TrimSpace(t) != "" && utf8.RuneCountInString(t) <= MaxTitleRunes
}

// Sketch is a saved drawing.
type Sketch struct {
	ID         string
	PatientID  string
	VisitID    string // empty for a sketch without a visit
	RecordID   string // empty for a draft sketch not attached to a note
	TemplateID string
	Title      string
	FileID     string
	Width      int
	Height     int
	Pins       []Pin
	CreatedBy  Person
	CreatedAt  time.Time
}

// SketchFilter selects a patient's sketches.
type SketchFilter struct {
	VisitID, RecordID, TemplateID string
	Cursor                        *Cursor
	Limit                         int
}

// ErrFilesUnavailable is returned when sketches are used without a files module wired in.
var ErrFilesUnavailable = errors.New("files module not available")

// SketchStore is the persistence port for sketches. Every method is scoped to a facility.
type SketchStore interface {
	// CreateSketch inserts a sketch (the store sets ID). The row must stay inside the facility: the patient, visit and
	// record are checked in the statement. Errors: ErrNotFound, ErrRecordSigned (the record is signed).
	CreateSketch(ctx context.Context, facilityID string, s Sketch, createdBy string, at time.Time) (Sketch, error)
	// DiscardSketch hard-deletes a sketch whose image could not be attached (before anyone saw it).
	DiscardSketch(ctx context.Context, facilityID, id string) error
	// GetSketch returns a sketch that is not removed, or ErrNotFound.
	GetSketch(ctx context.Context, facilityID, id string) (Sketch, error)
	// ListSketches returns up to f.Limit+1 sketches newest first (created_at, id), removed ones excluded.
	ListSketches(ctx context.Context, facilityID, patientID string, f SketchFilter) ([]Sketch, error)
	// RemoveSketch marks a sketch removed (entered in error). ErrNotFound when missing or already removed.
	RemoveSketch(ctx context.Context, facilityID, id, actorID string, at time.Time) error
	// SketchIDsForVisit returns the ids of the visit's sketches, oldest first.
	SketchIDsForVisit(ctx context.Context, facilityID, visitID string) ([]string, error)
}

// FileInfo is what the records module needs to know about an uploaded image.
type FileInfo struct {
	ID          string
	Purpose     string
	ContentType string
	SizeBytes   int64
}

// SketchFiles is the consumer-side port to the files module (adapter in cmd/api). Every method answers ErrNotFound for a
// file the user may not use, so file ids cannot be probed.
type SketchFiles interface {
	// Uploaded returns a ready, still unattached file that userID uploaded.
	Uploaded(ctx context.Context, userID, fileID string) (FileInfo, error)
	// Attach binds the file to the sketch. ErrNotFound when it was taken or is not the user's.
	Attach(ctx context.Context, userID, fileID, sketchID string) error
	// URL signs a short-lived download URL (the files module audits the download).
	URL(ctx context.Context, facilityID, userID, role, fileID string) (url string, expiresAt time.Time, err error)
}
