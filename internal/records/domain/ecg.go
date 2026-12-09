package domain

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// ECG recordings (Phase 2 #19): five measures, the doctor's interpretation, an optional device file and a one-shot
// "reviewed" flag. Doctors only. The web draws the waveform from the measures; the file is for a real device printout.

// CanUseEcg reports whether a role may record, read and review ECGs.
func CanUseEcg(role string) bool { return role == roleDoctor }

// Limits.
const (
	MaxRhythmRunes         = 40
	MaxInterpretationRunes = 2000
	DefaultEcgList         = 20
	MaxEcgList             = 100
	// MaxEcgFutureSkew is how far ahead of the server clock recorded_at may be (device clocks drift a little).
	MaxEcgFutureSkew = 5 * time.Minute
)

// Measure ranges (inclusive); the database repeats them as check constraints.
var (
	RateRange = [2]int{20, 300}
	PRRange   = [2]int{50, 400}
	QRSRange  = [2]int{40, 250}
	QTcRange  = [2]int{250, 700}
)

// EcgLeads are the twelve leads an inverted T wave can be reported on.
var EcgLeads = []string{"I", "II", "III", "aVR", "aVL", "aVF", "V1", "V2", "V3", "V4", "V5", "V6"}

// ErrAlreadyReviewed is returned when an ECG is reviewed a second time.
var ErrAlreadyReviewed = errors.New("ecg already reviewed")

// Ecg is a saved recording.
type Ecg struct {
	ID             string
	PatientID      string
	VisitID        string // empty when not tied to a visit
	RecordedAt     time.Time
	RateBpm        int
	PRMs           int
	QRSMs          int
	QTcMs          int
	Rhythm         string
	InvertedTLeads []string
	Interpretation string
	SourceFileID   string // empty without a device file
	ReviewedBy     *Person
	ReviewedAt     *time.Time
	CreatedBy      Person
	CreatedAt      time.Time
}

// Reviewed reports whether a doctor has reviewed the recording.
func (e Ecg) Reviewed() bool { return e.ReviewedAt != nil }

// EcgInput is an ECG as submitted. Measures arrive as float64 so a fractional value is reported, not rounded.
type EcgInput struct {
	VisitID        string
	RecordedAt     *time.Time
	RateBpm        *float64
	PRMs           *float64
	QRSMs          *float64
	QTcMs          *float64
	Rhythm         string
	InvertedTLeads []string
	Interpretation string
	SourceFileID   string
}

// ValidateEcg checks the input (ids are checked by the service) and returns the normalized recording. recorded_at
// defaults to now. Errors are keyed by field; list items as "inverted_t_leads[0]".
func ValidateEcg(in EcgInput, now time.Time) (Ecg, map[string]string) {
	f := map[string]string{}
	e := Ecg{VisitID: in.VisitID, SourceFileID: in.SourceFileID, Rhythm: strings.TrimSpace(in.Rhythm), Interpretation: strings.TrimSpace(in.Interpretation)}
	measure := func(field string, p *float64, r [2]int, dst *int) {
		switch {
		case p == nil:
			f[field] = "is required"
		case math.IsNaN(*p) || *p != math.Trunc(*p) || *p < float64(r[0]) || *p > float64(r[1]):
			f[field] = fmt.Sprintf("must be %d to %d", r[0], r[1])
		default:
			*dst = int(*p)
		}
	}
	measure("rate_bpm", in.RateBpm, RateRange, &e.RateBpm)
	measure("pr_ms", in.PRMs, PRRange, &e.PRMs)
	measure("qrs_ms", in.QRSMs, QRSRange, &e.QRSMs)
	measure("qtc_ms", in.QTcMs, QTcRange, &e.QTcMs)
	if e.Rhythm == "" || utf8.RuneCountInString(e.Rhythm) > MaxRhythmRunes {
		f["rhythm"] = fmt.Sprintf("must be 1 to %d characters", MaxRhythmRunes)
	}
	if utf8.RuneCountInString(e.Interpretation) > MaxInterpretationRunes {
		f["interpretation"] = fmt.Sprintf("must be %d characters or less", MaxInterpretationRunes)
	}
	e.InvertedTLeads = []string{}
	for i, l := range in.InvertedTLeads {
		switch {
		case !slices.Contains(EcgLeads, l):
			f[fmt.Sprintf("inverted_t_leads[%d]", i)] = "unknown lead"
		case slices.Contains(e.InvertedTLeads, l):
			f[fmt.Sprintf("inverted_t_leads[%d]", i)] = "duplicate lead"
		default:
			e.InvertedTLeads = append(e.InvertedTLeads, l)
		}
	}
	e.RecordedAt = now.UTC().Truncate(time.Microsecond)
	if in.RecordedAt != nil {
		e.RecordedAt = in.RecordedAt.UTC().Truncate(time.Microsecond)
		if e.RecordedAt.After(now.Add(MaxEcgFutureSkew)) {
			f["recorded_at"] = "must not be in the future"
		}
	}
	if len(f) > 0 {
		return Ecg{}, f
	}
	return e, nil
}

// ValidateInterpretation checks a replacement interpretation (blank is allowed: the doctor clears it).
func ValidateInterpretation(s string) (string, map[string]string) {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > MaxInterpretationRunes {
		return "", map[string]string{"interpretation": fmt.Sprintf("must be %d characters or less", MaxInterpretationRunes)}
	}
	return s, nil
}

// EcgStore is the persistence port for ECG recordings. Every method is scoped to a facility.
type EcgStore interface {
	// CreateEcg inserts a recording (the store sets ID, CreatedBy, CreatedAt). The patient and visit are checked in the
	// statement. Errors: ErrNotFound.
	CreateEcg(ctx context.Context, facilityID string, e Ecg, createdBy string, at time.Time) (Ecg, error)
	// DiscardEcg hard-deletes a recording whose device file could not be attached (before anyone saw it).
	DiscardEcg(ctx context.Context, facilityID, id string) error
	// GetEcg returns a recording or ErrNotFound.
	GetEcg(ctx context.Context, facilityID, id string) (Ecg, error)
	// ListEcg returns up to limit+1 recordings of the patient, newest first by (recorded_at, id).
	ListEcg(ctx context.Context, facilityID, patientID string, cursor *Cursor, limit int) ([]Ecg, error)
	// UpdateEcgInterpretation replaces the interpretation and keeps the reviewed flag. ErrNotFound when missing.
	UpdateEcgInterpretation(ctx context.Context, facilityID, id, interpretation string) (Ecg, error)
	// ReviewEcg sets reviewed_by and reviewed_at in one guarded UPDATE (WHERE reviewed_at IS NULL): of two simultaneous
	// reviews exactly one wins, the other gets ErrAlreadyReviewed. ErrNotFound when missing.
	ReviewEcg(ctx context.Context, facilityID, id, actorID string, at time.Time) (Ecg, error)
}

// EcgFiles is the consumer-side port to the files module for the device printout (adapter in cmd/api). Every method
// answers ErrNotFound for a file the user may not use, so file ids cannot be probed.
type EcgFiles interface {
	// Uploaded returns a ready, still unattached file that userID uploaded.
	Uploaded(ctx context.Context, userID, fileID string) (FileInfo, error)
	// Attach binds the file to the recording. ErrNotFound when it was taken or is not the user's.
	Attach(ctx context.Context, userID, fileID, ecgID string) error
	// URL signs a short-lived download URL (the files module audits the download).
	URL(ctx context.Context, facilityID, userID, role, fileID string) (url string, expiresAt time.Time, err error)
}
