package domain

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Surgery errors.
var (
	ErrSurgeryNotFound   = errors.New("surgery not found")
	ErrChecklistClosed   = errors.New("checklist closed")
	ErrBadTransition     = errors.New("invalid status transition")
	ErrAnaesthetistReq   = errors.New("anaesthetist required")
	ErrRoomInUse         = errors.New("operating room in use")
	ErrChecklistNotReady = errors.New("checklist incomplete")
)

// RoomBusyError names the case that holds the operating room.
type RoomBusyError struct {
	Room        int
	PatientName string
	From, To    time.Time
}

func (e *RoomBusyError) Error() string { return "operating room busy" }

// ChecklistIncompleteError carries the checklist count.
type ChecklistIncompleteError struct{ Done, Total int }

func (e *ChecklistIncompleteError) Error() string { return "checklist incomplete" }

// Surgery statuses.
const (
	SurgeryPlanned    = "planned"
	SurgeryInProgress = "in_progress"
	SurgeryDone       = "done"
	SurgeryCancelled  = "cancelled"
	SurgeryRefused    = "cannot_be_done"
)

// MaxASAGeneral is the highest ASA class the clinic operates under general anaesthesia (Klinik Utama standard).
const MaxASAGeneral = 2

// Refusal codes of the clinic standard.
const (
	RefusedASATooHigh      = "asa_too_high"
	RefusedMajorSurgeryOff = "major_surgery_disabled"
)

// ChecklistItems is the seven-item pre-operative checklist, in display order.
var ChecklistItems = []string{"consent", "fasting", "labs", "anaesthesia", "site", "blood", "sterile"}

// ValidChecklistItem reports whether s is a checklist item.
func ValidChecklistItem(s string) bool {
	for _, i := range ChecklistItems {
		if i == s {
			return true
		}
	}
	return false
}

// Anaesthesia kinds.
func ValidAnaesthesia(s string) bool {
	switch s {
	case "general", "spinal", "local", "sedation":
		return true
	}
	return false
}

// NeedsAnaesthetist reports whether the kind requires an anaesthetist on the team.
func NeedsAnaesthetist(kind string) bool { return kind == "general" || kind == "spinal" }

// Refusal applies the clinic standard to a booking: it returns the refusal code and message, or "" when the case may go ahead.
func Refusal(anaesthesia string, asa int, majorSurgery bool) (code, message string) {
	if anaesthesia != "general" {
		return "", ""
	}
	if asa > MaxASAGeneral {
		return RefusedASATooHigh, "General anaesthesia above ASA 2 cannot be done here. Refer the patient to a hospital."
	}
	if !majorSurgery {
		return RefusedMajorSurgeryOff, "Major surgery is not enabled for this clinic. Refer the patient to a hospital."
	}
	return "", ""
}

// SurgeryCheck is a ticked checklist item.
type SurgeryCheck struct {
	At   time.Time
	By   string
	Note string
}

// Surgery is an operating-room case.
type Surgery struct {
	ID               string
	AdmissionID      string
	PatientName, Age string
	Operation        string
	SurgeonID        string
	Surgeon          string
	AnaesthetistID   string
	Anaesthetist     string
	Anaesthesia      string
	ASA, Room        int
	Start, End       time.Time
	Minutes          int
	Status           string
	RefusedCode      string
	Note             string
	Scrub            string
	Circulating      string
	StartedAt        *time.Time
	DoneAt           *time.Time
	Checks           map[string]SurgeryCheck
}

// Progress is how many checklist items are done.
func (s Surgery) Progress() int { return len(s.Checks) }

// NewSurgery is a booking record.
type NewSurgery struct {
	AdmissionID      string
	PatientName, Age string
	Operation        string
	SurgeonID        string
	Surgeon          string
	AnaesthetistID   string
	Anaesthetist     string
	Anaesthesia      string
	ASA, Room        int
	Start            time.Time
	Minutes          int
	RefusedCode      string
	Note             string
	CreatedBy        string
}

// SurgeryInput is the request of POST /inpatient/surgeries.
type SurgeryInput struct {
	AdmissionID      string
	PatientName, Age string
	Operation        string
	SurgeonID        string
	AnaesthetistID   string
	Anaesthesia      string
	ASA, Room        int
	Start            time.Time
	Minutes          int
}

// Validate checks the booking fields that need no lookup.
func (in SurgeryInput) Validate() map[string]string {
	f := map[string]string{}
	if n := len([]rune(strings.TrimSpace(in.Operation))); n < 3 || n > 120 {
		f["operation"] = "3-120 karakter"
	}
	if !uuidLike(in.SurgeonID) {
		f["surgeon_user_id"] = "wajib diisi"
	}
	if in.AnaesthetistID != "" && !uuidLike(in.AnaesthetistID) {
		f["anaesthetist_user_id"] = "tidak valid"
	}
	if in.ASA < 1 || in.ASA > 5 {
		f["asa"] = "harus 1-5"
	}
	if in.Minutes < 10 || in.Minutes > 480 {
		f["minutes"] = "harus 10-480"
	}
	if in.Start.IsZero() {
		f["start"] = "wajib diisi"
	}
	if !ValidAnaesthesia(in.Anaesthesia) {
		f["anaesthesia"] = "harus general, spinal, local atau sedation"
	}
	if in.Room != 1 && in.Room != 2 {
		f["room"] = "harus 1 atau 2"
	}
	if in.AdmissionID == "" && strings.TrimSpace(in.PatientName) == "" {
		f["patient_name"] = "wajib diisi tanpa rawat inap"
	}
	if len(in.PatientName) > 120 {
		f["patient_name"] = "terlalu panjang"
	}
	if len(in.Age) > 30 {
		f["age"] = "terlalu panjang"
	}
	return f
}

func uuidLike(s string) bool { return len(s) == 36 }

// SurgeryFilter selects cases.
type SurgeryFilter struct {
	Date        string // local date YYYY-MM-DD
	Status      string
	Room        int
	AdmissionID string
	From, To    *time.Time
	Limit       int
	Cursor      string
}

// SurgeryStore persists cases. Every method filters by facility.
type SurgeryStore interface {
	BookSurgery(ctx context.Context, facilityID string, n NewSurgery) (Surgery, error)
	Surgery(ctx context.Context, facilityID, id string) (Surgery, error)
	ListSurgeries(ctx context.Context, facilityID string, f SurgeryFilter, loc *time.Location) ([]Surgery, string, error)
	NextSurgery(ctx context.Context, facilityID string, now time.Time) (*Surgery, error)
	TickCheck(ctx context.Context, facilityID, id, item string, on bool, by, note string, now time.Time) (Surgery, error)
	StartSurgery(ctx context.Context, facilityID, id string, now time.Time) (Surgery, error)
	FinishSurgery(ctx context.Context, facilityID, id string, now time.Time) (Surgery, error)
	CancelSurgery(ctx context.Context, facilityID, id, reason string) (Surgery, error)
	SetTeam(ctx context.Context, facilityID, id, scrub, circulating string) (Surgery, error)
}
