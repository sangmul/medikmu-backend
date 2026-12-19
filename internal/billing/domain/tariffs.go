package domain

import (
	"context"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Fee codes of a doctor's consultation list.
const (
	FeeConsultation = "consultation"
	FeeFollowUp     = "follow_up"
	FeeVaccination  = "vaccination"
	FeeHomeVisit    = "home_visit"
	FeeOther        = "other"
)

// Fee limits (rupiah, minutes, characters).
const (
	MinFeeAmount   = 10_000
	MinLabAmount   = 1_000
	MaxDocumentFee = 10_000_000
	MaxRecapDays   = 366
	RecapZone      = "Asia/Jakarta"
)

// ValidFeeCode reports whether c is a known fee code.
func ValidFeeCode(c string) bool {
	switch c {
	case FeeConsultation, FeeFollowUp, FeeVaccination, FeeHomeVisit, FeeOther:
		return true
	}
	return false
}

// DocumentKinds are the letters with a fee.
var DocumentKinds = []string{"sick_leave", "health_cert", "referral", "control"}

// ValidDocumentKind reports whether k is a letter kind.
func ValidDocumentKind(k string) bool {
	for _, d := range DocumentKinds {
		if d == k {
			return true
		}
	}
	return false
}

// Fee is one row of a doctor's consultation fee list.
type Fee struct {
	ID            string
	Code          string
	Name          string
	LengthMinutes int
	Amount        int64
}

// DoctorFees is a doctor's list. IsDefault is true while the doctor never saved one.
type DoctorFees struct {
	UserID     string
	DoctorName string
	IsDefault  bool
	Fees       []Fee
	UpdatedAt  *time.Time
}

// DefaultFees is the standard list a doctor starts with.
func DefaultFees() []Fee {
	return []Fee{
		{ID: "default-consultation", Code: FeeConsultation, Name: "In-person consultation", LengthMinutes: 30, Amount: 150000},
		{ID: "default-follow_up", Code: FeeFollowUp, Name: "Follow-up within 14 days", LengthMinutes: 15, Amount: 75000},
		{ID: "default-vaccination", Code: FeeVaccination, Name: "Vaccination visit", LengthMinutes: 15, Amount: 100000},
		{ID: "default-home_visit", Code: FeeHomeVisit, Name: "Home visit", LengthMinutes: 60, Amount: 350000},
	}
}

// LabTest is one catalogue test with its clinic price.
type LabTest struct {
	Code           string
	Name           string
	Amount         int64
	StandardAmount int64
	BPJSCovered    bool
}

// LabPrice is a clinic price override.
type LabPrice struct {
	Code   string
	Amount int64
}

// Tariffs are the clinic's lab prices and letter fees.
type Tariffs struct {
	Labs         []LabTest
	DocumentFees map[string]int64
	UpdatedAt    *time.Time
}

// RecapRow is one doctor's line of the recap. DoctorID is the key of the row.
type RecapRow struct {
	DoctorID, DoctorName                                          string
	Visits                                                        int
	Consultation, Lab, Medicines, Other, Collected, Covered, Open int64
}

// Recap is the recap of a range.
type Recap struct {
	From, To string
	Rows     []RecapRow
	Total    RecapRow
}

// TariffStore persists fees and tariffs. Every method filters by facility.
type TariffStore interface {
	DoctorFees(ctx context.Context, facilityID, userID string) (DoctorFees, bool, error)
	AllDoctorFees(ctx context.Context, facilityID string) (map[string]DoctorFees, error)
	ReplaceDoctorFees(ctx context.Context, facilityID, userID string, fees []Fee) error
	LabPrices(ctx context.Context, facilityID string) (map[string]int64, *time.Time, error)
	DocumentFees(ctx context.Context, facilityID string) (map[string]int64, *time.Time, error)
	ReplaceTariffs(ctx context.Context, facilityID string, labs []LabPrice, docs map[string]int64) error
	// Recap aggregates by doctor; rows hold only doctors with activity.
	Recap(ctx context.Context, facilityID, from, to, doctorID string) ([]RecapRow, error)
}

// DoctorRef is a doctor of the facility.
type DoctorRef struct{ UserID, Name string }

// Doctors is the port to the doctors module.
type Doctors interface {
	Doctors(ctx context.Context, who authctx.Principal) ([]DoctorRef, error)
}

// LabCatalog is the port to the labs module.
type LabCatalog interface {
	Tests(ctx context.Context, facilityID string) ([]LabTest, error)
}
