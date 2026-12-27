// Package domain holds the maternal-child module (#34): pregnancies, antenatal (ANC), postnatal (KF) and newborn (KN)
// visits, and care at birth. The rules and thresholds come from the web's antenatal/postnatal/neonatal domain files and now
// live here so staff and the patient app agree. Weeks, due dates, windows and states are computed, never stored.
package domain

import (
	"context"
	"errors"
	"time"
)

// Staff roles.
const (
	roleAdmin  = "admin"
	roleDoctor = "doctor"
	roleNurse  = "nurse"
)

// CanCare reports whether a staff role may read and write maternal records.
func CanCare(role string) bool { return role == roleAdmin || role == roleDoctor || role == roleNurse }

// Errors. Handlers map them to HTTP statuses.
var (
	ErrForbidden            = errors.New("forbidden")
	ErrPatientNotFound      = errors.New("patient not found")
	ErrPregnancyNotFound    = errors.New("pregnancy not found")
	ErrPregnancyActive      = errors.New("pregnancy active exists")
	ErrPregnancyClosed      = errors.New("pregnancy closed")
	ErrDateBeforeLMP        = errors.New("date before lmp")
	ErrNotDelivered         = errors.New("not delivered")
	ErrNotLiveBirth         = errors.New("not live birth")
	ErrAfterPostnatalPeriod = errors.New("after postnatal period")
	ErrAfterNeonatalPeriod  = errors.New("after neonatal period")
	ErrVisitExistsForDay    = errors.New("visit exists for day")
	ErrFamilyMemberNotFound = errors.New("family member not found")
	ErrMemberSexNotFemale   = errors.New("member sex not female")
)

// Limits.
const MaxNoteRunes = 300

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Pregnancy statuses.
const (
	StatusActive    = "active"
	StatusDelivered = "delivered"
	StatusEnded     = "ended"
)

// Outcomes a pregnancy can be closed with, and the status each one gives.
var Outcomes = map[string]string{
	"Live birth, normal":          StatusDelivered,
	"Live birth, caesarean":       StatusDelivered,
	"Stillbirth":                  StatusDelivered,
	"Miscarriage":                 StatusEnded,
	"Referred, outcome not known": StatusEnded,
}

// Outcome closes a pregnancy.
type Outcome struct{ Date, Kind, Note string }

// Pregnancy is a booked pregnancy.
type Pregnancy struct {
	ID, FacilityID, FacilityName, PatientID, PatientName string
	LMP                                                  string // YYYY-MM-DD
	Gravida, Para                                        int
	Risks                                                []string
	PreWeightKg, HeightCm                                *float64
	Status                                               string
	Outcome                                              *Outcome
	CreatedBy                                            string
	CreatedAt, UpdatedAt                                 time.Time
}

// Check is a structured antenatal check (blood tests, ultrasound, ...), with an optional result text.
type Check struct {
	Key    string `json:"key"`
	Status string `json:"status"` // done | abnormal
	Value  string `json:"value,omitempty"`
}

// Visit is one antenatal visit.
type Visit struct {
	ID, PregnancyID, FacilityID, FacilityName, PatientID string
	Date                                                 string
	Weeks                                                int
	WeightKg, LilaCm, FundalCm, Hb                       *float64
	BPSys, BPDia, FHR                                    *int
	Td                                                   bool
	Checks                                               []Check
	Note, SharedNote                                     string
	By                                                   string
	CreatedBy                                            string
}

// Postnatal is one mother visit after birth (KF).
type Postnatal struct {
	ID, PregnancyID, FacilityID, FacilityName, PatientID string
	Date, Window                                         string
	BPSys, BPDia                                         int
	TempC                                                *float64
	Lochia, Fundus, Feeding                              string
	VitaminA                                             bool
	FamilyPlanning                                       string
	Signs                                                []string
	Note, By, CreatedBy                                  string
}

// Neonatal is one newborn visit (KN).
type Neonatal struct {
	ID, PregnancyID, FacilityID, FacilityName, PatientID string
	Date, Window                                         string
	WeightG, BreathsPerMin                               *int
	LengthCm, HeadCm, TempC                              *float64
	Feeding, Cord                                        string
	Signs, GivenNow                                      []string
	Counselled, Referred                                 bool
	Note, By, CreatedBy                                  string
}

// BirthCare is the care at birth of a baby born alive, plus the baby's measurements and screenings.
type BirthCare struct {
	PregnancyID, FacilityID, PatientID, FacilityName string
	Date                                             string
	Done                                             map[string]bool
	Hepb0BatchNo                                     string
	BirthWeightG                                     *int
	BirthLengthCm, BirthHeadCm                       *float64
	Screenings                                       map[string]string // thyroid | heart -> done | pending
	Note, By, SavedBy                                string
}

// Subject is the patient a pregnancy belongs to.
type Subject struct{ ID, Name string }

// Patients is the consumer-side port to the patients module (an adapter in cmd/api).
type Patients interface {
	Subject(ctx context.Context, facilityID, patientID string) (Subject, error)
}

// Store persists maternal records. Every method is scoped to a facility.
type Store interface {
	// CreatePregnancy inserts it. ErrPregnancyActive when the patient already has an active one.
	CreatePregnancy(ctx context.Context, p Pregnancy) (Pregnancy, error)
	GetPregnancy(ctx context.Context, facilityID, id string) (Pregnancy, error)
	// ListPregnancies returns the patient's pregnancies of the facility, newest first.
	ListPregnancies(ctx context.Context, facilityID, patientID string) ([]Pregnancy, error)
	// ClosePregnancy sets the outcome of an active pregnancy. ErrPregnancyClosed otherwise.
	ClosePregnancy(ctx context.Context, facilityID, id, status string, o Outcome) (Pregnancy, error)
	// Delivered returns the facility's delivered pregnancies with an outcome on or after since, with the patient name.
	Delivered(ctx context.Context, facilityID, since string) ([]Pregnancy, error)

	// AddVisit inserts an antenatal visit of an active pregnancy. ErrPregnancyClosed otherwise.
	AddVisit(ctx context.Context, v Visit) (Visit, error)
	ListVisits(ctx context.Context, facilityID, pregnancyID string) ([]Visit, error)
	// AddPostnatal / AddNeonatal return ErrVisitExistsForDay for a second visit on the same day.
	AddPostnatal(ctx context.Context, v Postnatal) (Postnatal, error)
	ListPostnatal(ctx context.Context, facilityID, pregnancyID string) ([]Postnatal, error)
	AddNeonatal(ctx context.Context, v Neonatal) (Neonatal, error)
	ListNeonatal(ctx context.Context, facilityID, pregnancyID string) ([]Neonatal, error)
	// SaveBirthCare creates or replaces the record of the pregnancy.
	SaveBirthCare(ctx context.Context, b BirthCare) (BirthCare, error)
	// GetBirthCare returns nil when none was saved.
	GetBirthCare(ctx context.Context, facilityID, pregnancyID string) (*BirthCare, error)

	// ActivePregnancies returns the facility's active pregnancies (patients not archived) with their antenatal visit count and last visit
	// date, ordered by (lmp, id) after the key (exclusive) when afterID is not empty, at most limit.
	ActivePregnancies(ctx context.Context, facilityID, afterLMP, afterID string, limit int) ([]ActiveRow, error)
	// AncRegister returns the antenatal visits from the first date to the second (both included), oldest first.
	AncRegister(ctx context.Context, facilityID, from, to string) ([]AncRegisterRow, error)
}

// ActiveRow is an active pregnancy with its antenatal follow-up.
type ActiveRow struct {
	Pregnancy
	Visits    int
	LastVisit string // "" when none
}

// AncRegisterRow is one antenatal visit of the register with who it was for.
type AncRegisterRow struct {
	Date, MRN, PatientName, BirthDate, LMP string
	Gravida, Para, VisitNo, Weeks          int
	Risks                                  []string
	WeightKg, LilaCm, FundalCm, Hb         *float64
	BPSys, BPDia, FHR                      *int
	Td                                     bool
}

// Link is one facility record of a family member.
type Link struct{ PatientID, FacilityID, FacilityName string }

// Member is a family member of the caller with the records they are linked to.
type Member struct {
	ID, Name, Sex string
	Links         []Link
}

// Members is the access rule of the patient app. ErrFamilyMemberNotFound for a member the user does not own.
type Members interface {
	Member(ctx context.Context, userID, memberID string) (Member, error)
}
