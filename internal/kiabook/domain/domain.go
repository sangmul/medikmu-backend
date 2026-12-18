// Package domain holds the digital Buku KIA parts the mother fills in herself (#34): the birth plan checklist, the baby movement
// counter and the child development milestones, plus the sharing summary and the PDF of the whole book. It is patient-owned
// data: no facility, readable by staff only through a sharing grant.
package domain

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Errors. Handlers map them to HTTP statuses.
var (
	ErrForbidden            = errors.New("forbidden")
	ErrFamilyMemberNotFound = errors.New("family member not found")
	ErrMemberSexNotFemale   = errors.New("member sex not female")
	ErrItemNotFound         = errors.New("item not found")
	ErrQuestionNotFound     = errors.New("question not found")
	ErrNoActivePregnancy    = errors.New("no active pregnancy")
	ErrPDFNotReady          = errors.New("pdf not ready")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// PlanItem is one line of the birth plan checklist.
type PlanItem struct{ ID, Title string }

// PlanItems are the 10 fixed lines, in display order. The details of `due` and `jkn` are derived.
var PlanItems = []PlanItem{
	{"due", "Asked for my due date"},
	{"family", "Husband or family will come with me"},
	{"money", "Saved money for birth costs"},
	{"jkn", "JKN card ready"},
	{"place", "Birth with a midwife or doctor at a health facility"},
	{"ktp", "KTP and Family Card ready for me and baby"},
	{"donor", "More than one blood donor ready"},
	{"vehicle", "Vehicle ready if needed"},
	{"sticker", "P4K sticker up at the front of the house"},
	{"kb", "Family planning method after birth chosen"},
}

// BirthPlaceNote is shown above the checklist.
const BirthPlaceNote = "Dokter menyarankan klinik (FKTP) atau rumah sakit (FKRTL) pada pemeriksaan minggu 32 sampai 36."

// PlanState is what the mother ticked.
type PlanState struct {
	Done      bool
	UpdatedAt time.Time
}

// MovementGoal is the number of baby movements to count.
const MovementGoal = 10

// Movement is a day's baby movement count.
type Movement struct {
	Day         string
	Count       int
	FirstAt     time.Time
	LastAt      time.Time
	CompletedAt *time.Time
}

// Milestones: KPSP ages in months (Buku KIA). A child is asked the questions of the largest age at or below theirs.
var KPSPAges = []int{3, 6, 9, 12, 15, 18, 21, 24, 30, 36, 42, 48, 54, 60, 66, 72}

// BankVersion identifies the question bank content; answers are kept by question id when it changes.
const BankVersion = "kpsp-2024-1"

// Question is a milestone question.
type Question struct{ ID, Text string }

// bank holds the questions per KPSP age. Only the content that exists in the app today is here (the 24-month age); the other ages
// need the approved KPSP text from its owner and are served as an empty list until then.
var bank = map[int][]Question{
	24: {
		{"m24-01", "Can climb stairs by herself?"},
		{"m24-02", "Can play and kick a small ball?"},
		{"m24-03", "Can scribble with a pencil on paper?"},
		{"m24-04", "Can speak well, using 2 words together?"},
		{"m24-05", "Can point to one or more body parts when asked?"},
		{"m24-06", "Can name 2 or more objects in a picture?"},
		{"m24-07", "Can help pick up her toys or lift a plate?"},
		{"m24-08", "Can eat rice by herself without much spilling?"},
		{"m24-09", "Can take off her own clothes?"},
	},
}

// BandFor is the KPSP age whose questions a child of ageMonths answers: the largest age at or below theirs. 0 when the child is
// younger than 3 months or older than 6 years (72 months up to 83 months is still the 72-month check).
func BandFor(ageMonths int) int {
	if ageMonths > 83 {
		return 0
	}
	band := 0
	for _, a := range KPSPAges {
		if ageMonths >= a {
			band = a
		}
	}
	return band
}

// BandCode is the code of a band, for example "24_months".
func BandCode(band int) string { return fmt.Sprintf("%d_months", band) }

// BandLabel is a readable age: "9 months", "2 years", "2 years 6 months".
func BandLabel(band int) string {
	y, m := band/12, band%12
	switch {
	case y == 0:
		return fmt.Sprintf("%d months", m)
	case m == 0 && y == 1:
		return "1 year"
	case m == 0:
		return fmt.Sprintf("%d years", y)
	}
	return fmt.Sprintf("%d year%s %d months", y, map[bool]string{true: "s", false: ""}[y > 1], m)
}

// QuestionsFor returns the questions of a band (empty when the bank has none yet).
func QuestionsFor(band int) []Question { return bank[band] }

// FindQuestion returns the question and the band it belongs to.
func FindQuestion(id string) (Question, int, bool) {
	for band, qs := range bank {
		for _, q := range qs {
			if q.ID == id {
				return q, band, true
			}
		}
	}
	return Question{}, 0, false
}

// Link is one facility record of a family member.
type Link struct{ PatientID, FacilityID string }

// Member is a family member the caller owns.
type Member struct {
	ID, Name, Sex string
	BirthDate     time.Time
	BPJSNumber    string
	Links         []Link
}

// Members is the access rule: ErrFamilyMemberNotFound for a member the user does not own.
type Members interface {
	Member(ctx context.Context, userID, memberID string) (Member, error)
}

// Store persists what the mother entered. Every method is scoped to a family member.
type Store interface {
	PlanStates(ctx context.Context, memberID string) (map[string]PlanState, error)
	SetPlanItem(ctx context.Context, memberID, itemID string, done bool, at time.Time) error
	Movement(ctx context.Context, memberID, day string) (*Movement, error)
	// AddMovement counts one movement, never above MovementGoal, and returns the row.
	AddMovement(ctx context.Context, memberID, day string, at time.Time) (Movement, error)
	Answers(ctx context.Context, memberID string) (map[string]bool, error)
	// SetAnswer stores an answer, or removes it when answer is nil.
	SetAnswer(ctx context.Context, memberID, questionID string, band int, answer *bool, at time.Time) error
}

// Pregnancies tells whether the member has an active pregnancy and when it is due.
type Pregnancies interface {
	Active(ctx context.Context, userID, memberID string) (dueDate string, ok bool, err error)
}

// Grant is a facility that may open the member's book.
type Grant struct {
	ID, FacilityID, FacilityName, Scope, Access string
	Allowed, Locked                             bool
	UpdatedAt                                   time.Time
}

// Grants lists the sharing grants of a member that cover the book.
type Grants interface {
	KIAGrants(ctx context.Context, userID, memberID string) ([]Grant, error)
}

// Section is a block of the book PDF.
type Section struct {
	Title string
	Lines []string
	Cols  []string
	Rows  [][]string
}

// Book gathers what the other modules know about the member, over the member's linked records only.
type Book interface {
	Mother(ctx context.Context, userID string, m Member) ([]Section, error)
	Child(ctx context.Context, userID string, m Member) ([]Section, error)
	// LastUpdated is the latest clinic entry in the member's book, or nil.
	LastUpdated(ctx context.Context, userID string, m Member) (*Update, error)
}

// Update is the latest clinic entry in a book.
type Update struct{ Date, By string }
