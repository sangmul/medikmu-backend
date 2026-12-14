package domain

import (
	"context"
	"errors"
)

// Reference data of prescribing (Phase 2 #23). The tables behind it are GLOBAL, a documented exception to the tenant
// rule: they hold no patient or facility data and are read-only for the API. Doctor-owned templates carry a facility.

// Formulary query limits.
const (
	DefaultFormularyLimit = 20
	MaxFormularyLimit     = 50
	DefaultFrequentLimit  = 4
	MaxFrequentLimit      = 20
	MaxQueryRunes         = 80
)

// Frequent periods.
const (
	PeriodWeek  = "week"
	PeriodMonth = "month"
	PeriodYear  = "year"
)

// Issue codes of the safety engine (stable, English snake_case).
const (
	CodePenicillinAllergy       = "penicillin_allergy"
	CodeMinAge                  = "min_age"
	CodeDuplicateTherapy        = "duplicate_therapy"
	CodeCompoundEmpty           = "compound_empty"
	CodeAmountMissing           = "amount_missing"
	CodeMaxDoseExceeded         = "max_dose_exceeded"
	CodeIngredientAlsoPrescribe = "ingredient_also_prescribed"
	CodeWeightUnknown           = "weight_unknown"
)

// Names of the checks that can run clean (SafetyResult.Passed).
const (
	CheckAllergy = "allergy_checked"
	CheckAge     = "age_checked"
	CheckDoses   = "doses_in_range"
)

// NotChecked lists what the engine does not do. It is returned with every live check so a client never claims it.
var NotChecked = []string{"interactions"}

// FormularyMedicine is one medicine with its prescribing defaults.
type FormularyMedicine struct {
	Code               string
	Name               string
	Strength           string
	Group              string
	Form               string
	ActiveIngredient   string // lines with the same value are duplicate therapy
	DefaultDose        string
	DefaultFrequency   string
	DefaultDosesPerDay *int
	DefaultDuration    string
	DefaultQuantity    string
	DefaultInstruction string
	Penicillin         bool
	MinAgeYears        *int
}

// FormularyQuery filters the formulary. Empty fields do not filter.
type FormularyQuery struct {
	Q     string
	Group string
	Limit int
}

// CompoundDefaults are the wording defaults of a compound form.
type CompoundDefaults struct {
	Dose, Frequency, Duration, Quantity, Instructions string
}

// CompoundForm is a form a compound can take.
type CompoundForm struct {
	Code     string
	Label    string
	Unit     string
	Counted  bool // the total is counted in whole units (packets, capsules)
	Topical  bool // no dose per kg check
	Defaults CompoundDefaults
}

// CompoundAgent is an ingredient a pharmacist can mix into a compound.
type CompoundAgent struct {
	Code          string
	Name          string
	Group         string
	Topical       bool
	MaxMgPerKgDay *float64
	TypicalAmount string
	MinAgeYears   *int
	Penicillin    bool
}

// Template is a starting point of a prescription: a set of medicines.
type Template struct {
	ID            string // global:<slug> or the id of a doctor's template
	Name          string
	Description   string
	MedicineCodes []string
	Scope         string // global | doctor
}

// FrequentMedicine is a medicine a doctor signs often.
type FrequentMedicine struct {
	Name         string
	MedicineCode string
	Count        int
}

// Reference reads the prescribing reference data and the doctor's own history. Everything except Frequent and
// Templates is global; those two are scoped to the facility and the doctor.
type Reference interface {
	// Medicines returns the medicines with these codes (unknown codes are skipped).
	Medicines(ctx context.Context, codes []string) ([]FormularyMedicine, error)
	// Formulary searches the catalog by name and group, ordered by name.
	Formulary(ctx context.Context, q FormularyQuery) ([]FormularyMedicine, error)
	CompoundForms(ctx context.Context) ([]CompoundForm, error)
	CompoundAgents(ctx context.Context) ([]CompoundAgent, error)
	// Templates returns the global templates and the doctor's own ones.
	Templates(ctx context.Context, facilityID, doctorID string) ([]Template, error)
	// Frequent counts the doctor's signed, not void prescription lines (compound lines excluded) since the period
	// started, most used first.
	Frequent(ctx context.Context, facilityID, doctorID, period string, limit int) ([]FrequentMedicine, error)
}

// Stock is the optional port to an in-house pharmacy's inventory (pharmacy module). It returns a display string
// ("60 strips") per medicine code for the facility; codes without stock are absent.
type Stock interface {
	Stock(ctx context.Context, facilityID string, codes []string) (map[string]string, error)
}

// ErrReferenceDown is returned when the reference data is not wired.
var ErrReferenceDown = errors.New("prescribing reference data is not available")

// Annotation explains why a formulary item is hidden (blocked) or disabled (unsuitable) for a patient.
type Annotation struct{ Code, Message string }

// FormularyItem is a formulary medicine as shown to a doctor, optionally annotated for a patient.
type FormularyItem struct {
	FormularyMedicine
	Blocked    *Annotation
	Unsuitable *Annotation
	Stock      string // empty when the facility has no in-house pharmacy
}

// CheckInput is the stateless live safety check: the draft as the web composes it, nothing is saved.
type CheckInput struct {
	PatientID string
	WeightKg  *float64
	Items     []Item // Item.ID is the client's own line id
}

// CheckResult is what the live check answers.
type CheckResult struct {
	OK         bool
	Issues     []SafetyIssue
	Passed     []string
	NotChecked []string
}
