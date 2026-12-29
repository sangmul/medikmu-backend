package domain

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Visit notes (Phase 2 #17). A record (encounter) belongs to one patient and at most one visit. Only doctors reach
// notes: the nurse, the front desk and the admin deliberately do not.

// CanUseNotes reports whether a role may read or write notes and the chart summary.
func CanUseNotes(role string) bool { return role == roleDoctor }

// Record statuses.
const (
	RecordDraft  = "draft"
	RecordSigned = "signed"
)

// Limits.
const (
	MaxSectionRunes   = 4000
	MaxAddendumRunes  = 4000
	DefaultRecordList = 20
	MaxRecordList     = 100
	RecentVisits      = 4
	ChartDiagnoses    = 20
	// RevisionEvery is the autosave revision interval: a revision row is kept whenever the version is a multiple of it
	// (and always on sign).
	RevisionEvery = 10
	TitleRunes    = 80
)

// sectionKeys is the allow-list of note sections per specialty (the keys of the web app's specialties.tsx; the labels
// stay in the client).
var sectionKeys = map[string][]string{
	"pediatrics":        {"s", "o", "a", "p"},
	"general_practice":  {"cc", "ex", "as", "pl"},
	"internal_medicine": {"ih", "as", "pl"},
	"cardiology":        {"pp", "as", "pl"},
	"obgyn":             {"co", "ex", "ap"},
	"dentistry":         {"co", "fi", "dp"},
	"dermatology":       {"hi", "sk", "dp"},
	"ophthalmology":     {"co", "fi", "ap"},
	"psychiatry":        {"pr", "as", "pl"},
	"ent":               {"co", "fi", "ap"},
	"neurology":         {"co", "ex", "ap"},
	"orthopedics":       {"co", "ex", "ap"},
}

// ValidNoteSpecialty reports whether specialty has a note layout.
func ValidNoteSpecialty(specialty string) bool { _, ok := sectionKeys[specialty]; return ok }

// SectionKeys returns the section keys of a specialty (nil when unknown).
func SectionKeys(specialty string) []string { return slices.Clone(sectionKeys[specialty]) }

// ChiefKeys are the chief-complaint sections, in the order the history title looks at them (a specialty has at most
// one of them, so the order only matters for the SQL coalesce).
var ChiefKeys = []string{"cc", "pp", "co", "ih", "hi", "pr", "s"}

// ValidateSections checks every key against the allow-list of the specialty and every text against the length limit,
// and returns the failing fields ("sections.xx" -> reason).
func ValidateSections(specialty string, sections map[string]string) map[string]string {
	allowed, ok := sectionKeys[specialty]
	if !ok {
		return map[string]string{"specialty": "unknown specialty"}
	}
	var fields map[string]string
	fail := func(k, why string) {
		if fields == nil {
			fields = map[string]string{}
		}
		fields["sections."+k] = why
	}
	for k, v := range sections {
		switch {
		case !slices.Contains(allowed, k):
			fail(k, "unknown section for "+specialty)
		case utf8.RuneCountInString(v) > MaxSectionRunes:
			fail(k, fmt.Sprintf("must be %d characters or less", MaxSectionRunes))
		}
	}
	return fields
}

// HasContent reports whether any section has non-blank text.
func HasContent(sections map[string]string) bool {
	for _, v := range sections {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// TitleOf is the one line shown in the visit history: the primary diagnosis title if any, else the first line of the
// chief-complaint text cut to TitleRunes. chief is the raw chief-complaint section (may be empty).
func TitleOf(primaryTitle, chief string) string {
	if primaryTitle != "" {
		return primaryTitle
	}
	line, _, _ := strings.Cut(strings.TrimSpace(chief), "\n")
	line = strings.TrimSpace(line)
	if utf8.RuneCountInString(line) > TitleRunes {
		line = string([]rune(line)[:TitleRunes])
	}
	return line
}

// Addendum is a later, append-only addition to a signed record.
type Addendum struct {
	ID        string
	Text      string
	AddedBy   Person
	CreatedAt time.Time
}

// Record is a visit note.
type Record struct {
	ID        string
	PatientID string
	VisitID   string // empty for a note without a visit
	Specialty string
	Status    string
	Version   int
	Sections  map[string]string
	Doctor    Person // the author
	SignedAt  *time.Time
	SignedBy  *Person
	Addenda   []Addendum
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Signed reports whether the record is signed.
func (r Record) Signed() bool { return r.Status == RecordSigned }

// DiagnosisRef is the primary diagnosis shown in the visit history.
type DiagnosisRef struct{ Code, Title string }

// RecordSummary is one row of the visit history.
type RecordSummary struct {
	ID               string
	VisitID          string
	Date             string // facility-local day of the visit (of the note when there is no visit)
	Specialty        string
	Status           string
	Title            string
	Chief            string // chief-complaint text, input of Title
	Doctor           Person
	PrimaryDiagnosis *DiagnosisRef
	CreatedAt        time.Time
}

// RecordFilter selects a patient's records. From and To are inclusive facility-local days.
type RecordFilter struct {
	From, To string
	Status   string
	Cursor   *Cursor
	Limit    int
}

// DraftCount is the author's unsigned notes.
type DraftCount struct{ Drafts, OlderThanToday int }

// NoteInput is a record to create.
type NoteInput struct {
	PatientID string
	VisitID   string
	DoctorID  string
	Specialty string
	Sections  map[string]string
}

// Sentinel errors of notes.
var (
	ErrRecordSigned      = errors.New("record is signed")
	ErrRecordNotSigned   = errors.New("record is not signed")
	ErrNotAuthor         = errors.New("not the author of the record")
	ErrRecordEmpty       = errors.New("record has no content")
	ErrVisitNotCompleted = errors.New("record signed but the visit could not be completed")
)

// RecordExistsError is returned when the visit already has a record.
type RecordExistsError struct{ RecordID string }

func (e *RecordExistsError) Error() string { return "visit already has a record" }

// VersionConflictError is returned when the client's version is stale.
type VersionConflictError struct{ Current int }

func (e *VersionConflictError) Error() string { return "version conflict" }

// NotesStore is the persistence port for notes. Every method is scoped to a facility.
type NotesStore interface {
	// CreateRecord inserts a draft (version 1). Errors: *RecordExistsError, ErrNotFound (visit or patient mismatch).
	CreateRecord(ctx context.Context, facilityID string, in NoteInput, at time.Time) (Record, error)
	// GetRecord returns the record with its addenda, or ErrNotFound.
	GetRecord(ctx context.Context, facilityID, id string) (Record, error)
	// PatchRecord merges set into the sections and removes the keys in clear, bumps the version and writes a revision
	// when the new version is a multiple of RevisionEvery, all only while the status is draft and the version is
	// current. Errors: ErrNotFound, ErrRecordSigned, *VersionConflictError.
	PatchRecord(ctx context.Context, facilityID, id string, version int, set map[string]string, clear []string, actorID string, at time.Time) (Record, error)
	// SignRecord signs a draft whose version is current, bumps the version and keeps a revision, in one transaction.
	// Errors: ErrNotFound, ErrRecordSigned, *VersionConflictError.
	SignRecord(ctx context.Context, facilityID, id string, version int, actorID string, at time.Time) (Record, error)
	// AddAddendum appends to a signed record. Errors: ErrNotFound, ErrRecordNotSigned.
	AddAddendum(ctx context.Context, facilityID, id, text, actorID string, at time.Time) (Addendum, error)
	// ListRecords returns up to f.Limit+1 summaries newest first (created_at, id).
	ListRecords(ctx context.Context, facilityID, patientID string, f RecordFilter) ([]RecordSummary, error)
	// CountDrafts counts the doctor's unsigned records; "older than today" uses the facility-local day of now.
	CountDrafts(ctx context.Context, facilityID, doctorID string, now time.Time) (DraftCount, error)
	// ClaimUpdateAudit returns true for at most one caller per record per minute (autosave audit throttle).
	ClaimUpdateAudit(ctx context.Context, facilityID, id string, at time.Time) (bool, error)
}

// Doctors is the consumer-side port to the doctors module: the default specialty of a doctor.
type Doctors interface {
	Specialty(ctx context.Context, facilityID, doctorID string) (string, error)
}

// Links are the ids of what other modules attached to a visit (prescriptions, lab orders, sketches). Modules that do
// not exist yet contribute nothing.
type Links struct {
	PrescriptionIDs []string
	LabOrderIDs     []string
	SketchIDs       []string
}

// VisitLinks is the optional port the owners of those modules implement (adapter in cmd/api).
type VisitLinks interface {
	LinksForVisit(ctx context.Context, facilityID, visitID string) (Links, error)
}

// PatientProfile is the patient projection of the chart header.
type PatientProfile struct {
	ID, MRN, FullName, Sex, BirthDate string
	GuardianName, Phone               string
	PaymentType, BPJSNumber           string
	Allergies                         []string
}

// OpenVisit is the visit a patient is currently in (checked in, not done).
type OpenVisit struct {
	VisitID        string
	Status         string
	WaitingForLabs int
}
