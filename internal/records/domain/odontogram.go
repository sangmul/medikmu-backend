package domain

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"
)

// Odontogram (Phase 2 #18): one current chart per patient, kept as append-only revisions. A tooth that is not listed is
// healthy. The chart is plain data and needs no files.

// Tooth conditions. "healthy" is accepted on input and dropped (an unlisted tooth is healthy).
const (
	ToothHealthy = "healthy"
	ToothCavity  = "cavity"
	ToothFilling = "filling"
	ToothCrown   = "crown"
	ToothMissing = "missing"
	ToothPlanned = "planned"
)

var toothConditions = []string{ToothHealthy, ToothCavity, ToothFilling, ToothCrown, ToothMissing, ToothPlanned}

// Limits.
const (
	MaxToothNoteRunes = 200
	DefaultRevisions  = 20
	MaxRevisions      = 100
)

// ValidToothCondition reports whether c is a known condition.
func ValidToothCondition(c string) bool { return slices.Contains(toothConditions, c) }

// ValidFDI reports whether s is an FDI tooth number: adult 11-18, 21-28, 31-38, 41-48, primary 51-55, 61-65, 71-75, 81-85.
func ValidFDI(s string) bool {
	if len(s) != 2 || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
		return false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return false
	}
	quadrant, pos := n/10, n%10
	switch {
	case quadrant >= 1 && quadrant <= 4:
		return pos >= 1 && pos <= 8
	case quadrant >= 5 && quadrant <= 8:
		return pos >= 1 && pos <= 5
	}
	return false
}

// Tooth is the state of one tooth.
type Tooth struct {
	Condition string
	Note      string
}

// ValidateTeeth checks the chart and returns the failing fields ("teeth.19" -> reason, "teeth.24.condition" -> reason).
func ValidateTeeth(teeth map[string]Tooth) map[string]string {
	var fields map[string]string
	fail := func(k, why string) {
		if fields == nil {
			fields = map[string]string{}
		}
		fields[k] = why
	}
	for id, t := range teeth {
		if !ValidFDI(id) {
			fail("teeth."+id, "not a valid FDI tooth number")
			continue
		}
		if !ValidToothCondition(t.Condition) {
			fail("teeth."+id+".condition", "unknown condition")
		}
		if utf8.RuneCountInString(t.Note) > MaxToothNoteRunes {
			fail("teeth."+id+".note", fmt.Sprintf("must be %d characters or less", MaxToothNoteRunes))
		}
	}
	return fields
}

// Normalize drops healthy teeth: an unlisted tooth is healthy, so the stored chart only holds findings.
func Normalize(teeth map[string]Tooth) map[string]Tooth {
	out := make(map[string]Tooth, len(teeth))
	for id, t := range teeth {
		if t.Condition != ToothHealthy {
			out[id] = t
		}
	}
	return out
}

// ChangedTeeth lists (sorted) the teeth whose state differs between two charts, a missing tooth counting as healthy.
func ChangedTeeth(before, after map[string]Tooth) []string {
	out := []string{}
	for id, a := range after {
		if b, ok := before[id]; !ok || b != a {
			out = append(out, id)
		}
	}
	for id := range before {
		if _, ok := after[id]; !ok {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// Odontogram is the current chart. An empty chart is revision 0 with no teeth, no time and no author.
type Odontogram struct {
	PatientID string
	Revision  int
	UpdatedAt *time.Time
	UpdatedBy *Person
	Teeth     map[string]Tooth
}

// OdontogramRevision is one saved state in the history.
type OdontogramRevision struct {
	ID           string
	Revision     int
	SavedAt      time.Time
	SavedBy      Person
	VisitID      string
	ChangedTeeth []string
}

// OdontogramSave is a new revision to append on top of BaseRevision.
type OdontogramSave struct {
	PatientID    string
	BaseRevision int
	VisitID      string
	Teeth        map[string]Tooth
	Changed      []string
	ActorID      string
	At           time.Time
}

// RevisionConflictError is returned when the chart moved on since the client loaded it.
type RevisionConflictError struct{ Current int }

func (e *RevisionConflictError) Error() string { return "revision conflict" }

// OdontogramStore is the persistence port of the chart. Every method is scoped to a facility.
type OdontogramStore interface {
	// CurrentOdontogram returns the latest revision, or revision 0 with no teeth.
	CurrentOdontogram(ctx context.Context, facilityID, patientID string) (Odontogram, error)
	// SaveOdontogram appends revision BaseRevision+1 only while BaseRevision is still the latest. Errors:
	// ErrNotFound (patient or visit), *RevisionConflictError.
	SaveOdontogram(ctx context.Context, facilityID string, in OdontogramSave) (Odontogram, error)
	// ListOdontogramRevisions returns up to limit+1 revisions newest first, after the cursor row (its ID).
	ListOdontogramRevisions(ctx context.Context, facilityID, patientID string, cursor *Cursor, limit int) ([]OdontogramRevision, error)
}
