// Package domain holds MyTax's types and ports: a practitioner's own yearly tax-return worksheet. It is personal data: it is keyed by
// user, never by facility, and nothing here can name another user.
package domain

import (
	"context"
	"errors"
	"time"
)

// Errors.
var (
	ErrForbidden       = errors.New("forbidden")
	ErrVersionConflict = errors.New("version conflict")
	ErrNotFound        = errors.New("worksheet not found")
	ErrNoEncryptionKey = errors.New("encryption key not configured")
	ErrTooLarge        = errors.New("worksheet too large")
)

// ValidationError lists invalid fields by path, for example "income[0].amount" or "family.spouse".
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Sections.
var (
	IncomeSections = []string{"salary", "freelance", "rent", "abroad"}
	AssetSections  = []string{"cash", "invest", "land", "vehicle"}
	Steps          = []string{"income", "assets", "debts", "family", "tax", "review"}
	SourceKeys     = []string{"income", "valuation", "debts", "untaxed", "dependants", "rates"}
)

// IncomeItem is a line of income. Counted lines enter the calculation; DocNeeded is a paper the accountant will want.
type IncomeItem struct {
	ID        string  `json:"id"`
	Section   string  `json:"section"`
	Label     string  `json:"label"`
	Amount    int64   `json:"amount"`
	Counted   bool    `json:"counted"`
	DocNeeded *string `json:"doc_needed"`
}

// AssetItem is a line of assets.
type AssetItem struct {
	ID      string `json:"id"`
	Section string `json:"section"`
	Label   string `json:"label"`
	Amount  int64  `json:"amount"`
}

// DebtItem is a line of debts. Check marks one to confirm with the accountant.
type DebtItem struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Amount int64  `json:"amount"`
	Check  bool   `json:"check"`
}

// Dependant is a person the practitioner supports.
type Dependant struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Relation string `json:"relation"`
	Born     string `json:"born"`
	NoIncome bool   `json:"no_income"`
	Counts   bool   `json:"counts"`
}

// Family is the household.
type Family struct {
	Marital      string      `json:"marital"`
	TaxID        string      `json:"tax_id"`
	Spouse       string      `json:"spouse"`
	SpouseReturn string      `json:"spouse_return"`
	Dependants   []Dependant `json:"dependants"`
	Bank         string      `json:"bank"`
	MainSource   string      `json:"main_source"`
}

// Layer is one step of the tax scale: UpTo is the cumulative upper limit (nil for the last, unlimited one); Rate is a percent.
type Layer struct {
	UpTo *int64  `json:"up_to"`
	Rate float64 `json:"rate"`
}

// Rules are the practitioner's own figures. They are samples until a source is written next to them.
type Rules struct {
	UntaxedBase         int64             `json:"untaxed_base"`
	UntaxedMarried      int64             `json:"untaxed_married"`
	UntaxedPerDependant int64             `json:"untaxed_per_dependant"`
	MaxDependants       int               `json:"max_dependants"`
	Deductions          int64             `json:"deductions"`
	Layers              []Layer           `json:"layers"`
	Sources             map[string]string `json:"sources"`
}

// Instalments is the tax the practitioner already paid this year.
type Instalments struct {
	Label  string `json:"label"`
	Amount int64  `json:"amount"`
}

// Worksheet is what the practitioner types in (the clinic's fees are added by the server, never stored here).
type Worksheet struct {
	Income         []IncomeItem      `json:"income"`
	Assets         []AssetItem       `json:"assets"`
	Debts          []DebtItem        `json:"debts"`
	Family         Family            `json:"family"`
	Instalments    Instalments       `json:"instalments"`
	LastYearAssets *int64            `json:"last_year_assets"`
	AssetNote      string            `json:"asset_note"`
	Documents      map[string]string `json:"documents"`
	Done           map[string]bool   `json:"done"`
	Rules          Rules             `json:"rules"`
}

// Record is a stored worksheet: the sealed data and what stays readable.
type Record struct {
	Sealed       []byte
	Version      int
	HandedOverAt *time.Time
	UpdatedAt    time.Time
}

// Store persists worksheets. Every method takes the owner's user id and returns only that user's rows.
type Store interface {
	// Get returns the record; ok is false when there is none.
	Get(ctx context.Context, userID string, year int) (rec Record, ok bool, err error)
	// Save stores the sealed worksheet when the stored version equals expected (0 when none exists yet) and returns the new record;
	// ErrVersionConflict otherwise.
	Save(ctx context.Context, userID string, year, expected int, sealed []byte, at time.Time) (Record, error)
	// Handover records the date; ErrNotFound when there is no worksheet.
	Handover(ctx context.Context, userID string, year int, on time.Time) error
}

// Membership is a place where the user works.
type Membership struct{ FacilityID, Role, Kind string }

// Directory is who the caller is: their memberships and name.
type Directory interface {
	Memberships(ctx context.Context, userID string) ([]Membership, error)
	Name(ctx context.Context, userID string) (string, error)
	// TaxID returns the user's own tax ID as kept by accounting (empty when none).
	TaxID(ctx context.Context, userID string) (string, error)
}

// Honor is what a facility's books say the practitioner earned from 1 January to the end of ThroughMonth, and the tax it holds back.
type Honor struct {
	Fee, Held int64
	RateBP    int
}

// Books is the clinic side, read through accounting's service.
type Books interface {
	Honor(ctx context.Context, facilityID, userID string, year, throughMonth int) (Honor, error)
}

// Facility kinds and roles that make a practitioner.
const (
	RoleDoctor      = "doctor"
	RoleAdmin       = "admin"
	KindSoloDoctor  = "solo_doctor"
	DateLayout      = "2006-01-02"
	MaxItemsPerList = 200
)
