// Package domain holds the public doctor directory of the patient app (Phase 2 #26): the listed doctors, their reviews and
// their open slots. Only doctors who opted in (listed_publicly) and are bookable appear; no staff-only data is carried here.
package domain

import (
	"context"
	"errors"
	"time"
)

// Errors. Handlers map them to HTTP statuses.
var (
	ErrNotFound = errors.New("doctor not found")
)

// ValidationError lists invalid fields (field name -> reason). Code overrides the API error code (default validation_failed).
type ValidationError struct {
	Fields map[string]string
	Code   string
}

func (e *ValidationError) Error() string { return "validation failed" }

// Sorts of the directory list.
const (
	SortSoonest = "soonest"
	SortRating  = "rating"
	SortFee     = "fee"
)

// Visit types.
const (
	VisitInPerson = "in_person"
	VisitVideo    = "video"
)

// Limits.
const (
	DefaultLimit      = 20
	MaxLimit          = 50
	DefaultReviews    = 20
	MaxReviews        = 50
	NextSlots         = 4
	LookaheadDays     = 14 // the window next_slots and the app's date picker look at
	MaxSlotDays       = 31
	MaxCandidates     = 200 // listed doctors considered per list call (see Directory.Candidates)
	LatestReviews     = 5
	MaxQueryRunes     = 80
	MaxReviewTextRune = 1000
)

// Specialty is a filter chip.
type Specialty struct{ Code, Label string }

// SpecialtyLabels are the Indonesian labels of the doctors module's specialty codes.
var SpecialtyLabels = map[string]string{
	"pediatrics": "Dokter Anak", "general_practice": "Dokter Umum", "internal_medicine": "Penyakit Dalam", "cardiology": "Jantung",
	"obgyn": "Kandungan", "dentistry": "Dokter Gigi", "dermatology": "Kulit dan Kelamin", "ophthalmology": "Mata",
	"psychiatry": "Kejiwaan", "ent": "THT", "neurology": "Saraf", "orthopedics": "Ortopedi",
}

// Reason is a reason for a visit the patient can pick. POST /bookings (#27) takes the code.
type Reason struct{ Code, Label string }

// Reasons are offered by every doctor.
var Reasons = []Reason{{"vaccination", "Imunisasi"}, {"checkup", "Pemeriksaan rutin"}, {"sick", "Sakit"}}

// FacilityRef is the facility of a listed doctor.
type FacilityRef struct{ ID, Name, Address, Phone, Timezone string }

// Doctor is a listed doctor of one facility. ID is the public id (doctor_profiles.id); the user id and facility id are
// internal and never serialized.
type Doctor struct {
	ID              string
	UserID          string
	Name            string
	Title           string
	Specialty       string
	Facility        FacilityRef
	About           string
	Languages       []string
	YearsExperience *int
	SlotMinutes     int
	FeeInPerson     int64
	FeeVideo        int64 // 0 = no video visits
	LicenceVerified bool
	Rating          *float64 // nil while there are no reviews
	ReviewCount     int
}

// SupportsVideo reports whether the doctor takes video visits.
func (d Doctor) SupportsVideo() bool { return d.FeeVideo > 0 }

// Review is a review as patients see it.
type Review struct {
	ID        string
	Author    string
	Rating    int
	Text      string
	CreatedAt time.Time
}

// Filter selects listed doctors in SQL. The service then computes slots and sorts.
type Filter struct {
	Query      string
	Specialty  string
	FacilityID string
	VideoOnly  bool
	Limit      int
}

// ReviewCursor is a keyset position of the reviews, newest first.
type ReviewCursor struct {
	CreatedAt time.Time
	ID        string
}

// Store is the persistence port.
type Store interface {
	// Candidates returns up to f.Limit listed, bookable doctors of the matching filter ordered by name.
	Candidates(ctx context.Context, f Filter) ([]Doctor, error)
	// Doctor returns one listed, bookable doctor by its public id, or ErrNotFound.
	Doctor(ctx context.Context, id string) (Doctor, error)
	// DoctorByUser returns a doctor of a facility whether or not they are still listed (a booking made earlier must stay
	// readable), or ErrNotFound.
	DoctorByUser(ctx context.Context, facilityID, userID string) (Doctor, error)
	// Specialties returns the specialty codes that currently have a listed doctor.
	Specialties(ctx context.Context) ([]string, error)
	// Reviews returns up to limit+1 reviews newest first after the cursor.
	Reviews(ctx context.Context, doctorID string, cur *ReviewCursor, limit int) ([]Review, error)
}

// Slot is one candidate start time; Available is false once it is booked.
type Slot struct {
	StartsAt, EndsAt time.Time
	Available        bool
}

// SlotDay is one civil date of a doctor's grid.
type SlotDay struct {
	Date  string
	Slots []Slot
}

// Slots is the consumer-side port to the schedule module (adapter in cmd/api). Past slots are omitted, a day without
// working hours has no slots, and no reason for a closed slot is given.
type Slots interface {
	Range(ctx context.Context, facilityID, userID, from, to string) (timezone string, days []SlotDay, err error)
}
