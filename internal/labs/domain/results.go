package domain

import (
	"context"
	"errors"
	"math"
	"time"
)

// Results and review (Phase 2 #21). A result is the row of one ordered test (see Item): it starts as waiting for a
// sample (internal) or sent to an outside lab and becomes resulted when the nurse enters the numbers or uploads the
// outside lab's document. The server computes every flag; the client never sends one.

// Role rules.

// CanReadResults reports whether a role may list and read results: no clinical values for the front desk.
func CanReadResults(role string) bool {
	return role == roleDoctor || role == roleNurse || role == roleAdmin
}

// CanEnterResult reports whether a role may enter the result of an internal test (the nurse; admin as a fallback).
func CanEnterResult(role string) bool { return role == roleNurse || role == roleAdmin }

// CanUploadExternal reports whether a role may record the document an outside lab returned: the front desk may too.
func CanUploadExternal(role string) bool {
	return role == roleNurse || role == roleStaff || role == roleAdmin
}

// CanReview reports whether a role may review a result: doctors only.
func CanReview(role string) bool { return role == roleDoctor }

// CanReadValues reports whether a role may read the value series of a patient.
func CanReadValues(role string) bool { return role == roleDoctor || role == roleNurse }

// Flags. The result flag is normal or abnormal (or none); a value is low, normal or high.
const (
	FlagNormal   = "normal"
	FlagAbnormal = "abnormal"
	FlagLow      = "low"
	FlagHigh     = "high"

	// Result list filters (the web's tabs).
	FilterAll      = "all"
	FilterPending  = "pending"
	FilterToReview = "to_review"
	FilterAbnormal = "abnormal"
	FilterReviewed = "reviewed"

	// ResultFilePurpose is the files module purpose of an outside lab's document.
	ResultFilePurpose = "lab_result"
)

// Limits.
const (
	MaxCommentRunes        = 2000
	MaxInterpretationRunes = 2000
	MaxResultFileBytes     = 5 << 20
	DefaultResultLimit     = 20
	MaxResultLimit         = 100
	DefaultValuesLimit     = 24
	MaxValuesLimit         = 200
	ChartRecentResults     = 5
)

// ResultFilters and ResultFileTypes are the accepted values.
var (
	ResultFilters   = []string{FilterAll, FilterPending, FilterToReview, FilterAbnormal, FilterReviewed}
	Assessments     = []string{FlagNormal, FlagAbnormal}
	ResultFileTypes = []string{"application/pdf", "image/jpeg", "image/png"}
)

// Errors of results.
var (
	ErrAlreadyReviewed  = errors.New("result already reviewed")
	ErrResultCancelled  = errors.New("result cancelled")
	ErrResultPending    = errors.New("result not entered yet")
	ErrFilesUnavailable = errors.New("files module not available")
)

// InputError is a rejected result entry that has its own stable error code (values_incomplete, file_required,
// assessment_required); Fields are the per-field reasons.
type InputError struct {
	Code   string
	Fields map[string]string
}

func (e *InputError) Error() string { return e.Code }

// Codes of InputError.
const (
	CodeValuesIncomplete   = "values_incomplete"
	CodeFileRequired       = "file_required"
	CodeAssessmentRequired = "assessment_required"
)

// ValueFlag classifies one value against its reference range. The limits are inclusive normal.
func ValueFlag(value, low, high float64) string {
	switch {
	case value < low:
		return FlagLow
	case value > high:
		return FlagHigh
	default:
		return FlagNormal
	}
}

// ResultFlag is the flag of a whole result: abnormal when any value is not normal, else normal when there are values,
// else the assessment (normal or abnormal), else "" (no reading: an outside document uploaded as is).
func ResultFlag(values []Value, assessment string) string {
	for _, v := range values {
		if v.Flag != FlagNormal {
			return FlagAbnormal
		}
	}
	if len(values) > 0 {
		return FlagNormal
	}
	return assessment
}

// ValidNumber reports whether a client value is acceptable: finite and not negative.
func ValidNumber(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }

// Value is one analyte value with the range and unit of the day it was entered (a snapshot).
type Value struct {
	AnalyteCode string  `json:"analyte_code"`
	Name        string  `json:"name"`
	Value       float64 `json:"value"`
	Unit        string  `json:"unit"`
	RefLow      float64 `json:"ref_low"`
	RefHigh     float64 `json:"ref_high"`
	Flag        string  `json:"flag"`
}

// ResultPatient is the patient shown on a result.
type ResultPatient struct {
	ID, FullName, MRN, BirthDate, Sex string
}

// Result is one ordered test with what was found. Pointer times are nil until they happen.
type Result struct {
	ID, Accession, OrderID, OrderNumber string
	Patient                             ResultPatient
	VisitID                             string // empty when the order is not tied to a visit
	TestCode, TestName                  string
	Status                              string // waiting_for_sample | sent_external | resulted | cancelled
	Flag                                string // normal | abnormal | "" (only when resulted)
	Priority, Destination               string
	ExternalLabName                     string
	WaitForVisit                        bool
	Reason                              string
	OrderedBy                           Person
	OrderStatus                         string
	Analytes                            []Analyte // the catalog analytes of the test (empty: read by eye); set by GetResult
	Values                              []Value
	Comment                             string
	FileID                              string
	EnteredBy                           *Person
	EnteredAt                           *time.Time
	ReviewedBy                          *Person
	ReviewedAt                          *time.Time
	Interpretation                      string
	CollectedAt, ResultedAt             *time.Time
	Day                                 string // facility-local day of ResultedAt ("" while pending)
	CreatedAt                           time.Time
}

// External reports whether the test went to an outside lab.
func (r Result) External() bool { return r.Destination == DestExternal }

// Pending reports whether the result is still waited for.
func (r Result) Pending() bool {
	return r.Status == ItemWaitingForSample || r.Status == ItemSentExternal
}

// Reviewed reports whether a doctor has reviewed the result.
func (r Result) Reviewed() bool { return r.ReviewedAt != nil }

// ToReview reports whether the result is in and waits for a doctor.
func (r Result) ToReview() bool { return r.Status == ItemResulted && !r.Reviewed() }

// SortAt is the time results are ordered by: when it came in, else when it was ordered.
func (r Result) SortAt() time.Time {
	if r.ResultedAt != nil {
		return *r.ResultedAt
	}
	return r.CreatedAt
}

// Matches reports whether the result is in the list tab (cancelled results are in none).
func (r Result) Matches(filter string) bool {
	if r.Status == ItemCancelled {
		return false
	}
	switch filter {
	case FilterPending:
		return r.Pending()
	case FilterToReview:
		return r.ToReview()
	case FilterAbnormal:
		return r.ToReview() && r.Flag == FlagAbnormal
	case FilterReviewed:
		return r.Reviewed()
	default:
		return true
	}
}

// ResultFilter selects results. Empty fields do not filter. From and To are facility-local days (To inclusive).
type ResultFilter struct {
	Status                                    string // one of ResultFilters, "" = all
	PatientID, OrderID, Destination, TestCode string
	From, To                                  string
	Limit                                     int
	Cursor                                    *Cursor
	// ResultedOnly keeps only resulted tests (the chart's recent results).
	ResultedOnly bool
}

// ResultCounts are the tab counters of a filtered list (they ignore the status filter and the page).
type ResultCounts struct{ All, Pending, ToReview, Abnormal, Reviewed int }

// ResultSave is a validated entry the store writes: the values already carry their snapshot and flags.
type ResultSave struct {
	Values     []Value
	Flag       string // "" = none
	Comment    string
	FileID     string // empty: none (internal results)
	EnteredBy  string
	At         time.Time
	SetCollect bool // internal result: set collected_at when it is empty
}

// Saved is what a write tells the service: the stored result and whether it was the last pending result that held its
// visit at the lab (decided under the same lock as the write).
type Saved struct {
	Result Result
	// LastHeld is true when the result's order holds its visit and no other held result of that visit is still pending.
	LastHeld bool
	// WasResulted and PrevFlag describe the row before the write (a correction of an abnormal result does not notify again).
	WasResulted bool
	PrevFlag    string
}

// ValueQuery selects a patient's analyte values. Code is an upper-case analyte code; Latest returns one (the newest)
// per analyte instead of a series. From and To are facility-local days.
type ValueQuery struct {
	Code     string
	Latest   bool
	From, To string
	Limit    int
}

// ValuePoint is one stored value with the facility-local day of the result.
type ValuePoint struct {
	Date                    string
	AnalyteCode, Name, Unit string
	Value, RefLow, RefHigh  float64
	Flag, ResultID          string
}

// ResultStore is the persistence of results. Every method is scoped to the facility.
type ResultStore interface {
	// ListResults returns up to Limit+1 results, newest first, cancelled ones excluded.
	ListResults(ctx context.Context, facilityID string, f ResultFilter) ([]Result, error)
	ResultCounts(ctx context.Context, facilityID string, f ResultFilter) (ResultCounts, error)
	// GetResult returns a result with the catalog analytes of its test.
	GetResult(ctx context.Context, facilityID, id string) (Result, error)
	// SaveResult stores an entry in one transaction: it locks the order (and serializes the holders of the visit),
	// refuses a cancelled (ErrResultCancelled) or reviewed (ErrAlreadyReviewed) result, marks the result resulted, completes
	// the order when every test is in and reports whether this was the last held result of the visit.
	SaveResult(ctx context.Context, facilityID, id string, in ResultSave) (Saved, error)
	// ReviewResult marks a resulted result reviewed. ErrResultPending, ErrResultCancelled, ErrAlreadyReviewed.
	ReviewResult(ctx context.Context, facilityID, id, reviewerID, interpretation string, at time.Time) (Result, error)
	// PatientValues lists analyte values of resulted tests (a series oldest first, or the latest per analyte).
	PatientValues(ctx context.Context, facilityID, patientID string, q ValueQuery) ([]ValuePoint, error)
	// PendingForPatient counts the patient's tests still waiting for a result.
	PendingForPatient(ctx context.Context, facilityID, patientID string) (int, error)
}

// FileInfo is what the labs module needs to know about an uploaded file.
type FileInfo struct {
	ID          string
	Purpose     string
	ContentType string
	SizeBytes   int64
}

// FileLink is a stored file with a short-lived download URL.
type FileLink struct {
	FileID    string
	Name      string
	Size      int64
	URL       string
	ExpiresAt time.Time
}

// Files is the optional consumer-side port to the files module (adapter in cmd/api). Without it an outside lab's
// document cannot be stored. Uploaded and Attach answer ErrNotFound for a file the user may not use.
type Files interface {
	// Uploaded returns a ready, still unattached file that userID uploaded.
	Uploaded(ctx context.Context, userID, fileID string) (FileInfo, error)
	// Attach binds the file to the result.
	Attach(ctx context.Context, userID, fileID, resultID string) error
	// Link signs a download URL (the files module audits the download).
	Link(ctx context.Context, facilityID, userID, role, fileID string) (FileLink, error)
}
