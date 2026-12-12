// Package safety is the prescription safety engine (Phase 2 #23): allergy, age, duplicate therapy and compound dose
// per kg. It is pure (no I/O, no clock) so the live check endpoint and signing run exactly the same function, and a
// client cannot bypass it. Drug-drug interactions are NOT checked and the result never claims they were.
//
// Port of medikmu-web Compose.tsx and domain/compound.ts. Paediatric maximum doses come from the web seed and need a
// clinical pharmacist's review before production.
package safety

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

// Reference is the data the rules need, indexed by the caller.
type Reference struct {
	Medicines map[string]domain.FormularyMedicine // by code
	Agents    []domain.CompoundAgent
	Forms     map[string]domain.CompoundForm // by code
}

// Patient is what the rules need to know about the patient.
type Patient struct {
	AgeYears  int
	Allergies []string
}

// Input is one check.
type Input struct {
	Patient  Patient
	WeightKg *float64
	Items    []domain.Item
}

// Result is the outcome of a check.
type Result = domain.SafetyResult

// PenicillinAllergy reports whether an allergy list names penicillin (case-insensitive substring, as the web). A coded
// allergy catalog is a follow-up.
func PenicillinAllergy(allergies []string) bool {
	for _, a := range allergies {
		if strings.Contains(strings.ToLower(a), "penicillin") {
			return true
		}
	}
	return false
}

// MedicineBlocked is the formulary annotation for a patient: a penicillin-class medicine for a patient with a
// penicillin allergy is hidden.
func MedicineBlocked(m domain.FormularyMedicine, p Patient) (code, message string, blocked bool) {
	if m.Penicillin && PenicillinAllergy(p.Allergies) {
		return domain.CodePenicillinAllergy, "Hidden: penicillin allergy", true
	}
	return "", "", false
}

// MedicineUnsuitable is the formulary annotation for the patient's age: shown, but disabled.
func MedicineUnsuitable(m domain.FormularyMedicine, p Patient) (code, message string, unsuitable bool) {
	if m.MinAgeYears != nil && *m.MinAgeYears > p.AgeYears {
		return domain.CodeMinAge, fmt.Sprintf("Not suitable under %d years", *m.MinAgeYears), true
	}
	return "", "", false
}

// AgeYears is the age in completed years on a day (birth date as YYYY-MM-DD); 0 for an unreadable date, which makes
// the age rules the safe way round only for items with a minimum age, so callers pass a valid date.
func AgeYears(birthDate string, on time.Time) int {
	b, err := time.Parse("2006-01-02", birthDate)
	if err != nil {
		return 0
	}
	y := on.Year() - b.Year()
	if on.Month() < b.Month() || (on.Month() == b.Month() && on.Day() < b.Day()) {
		y--
	}
	if y < 0 {
		return 0
	}
	return y
}

var (
	timesRe  = regexp.MustCompile(`(\d+)\s*(?:times|kali|x)`)
	amountRe = regexp.MustCompile(`^\d{1,7}([.,]\d{1,4})?$`)
)

// DosesPerDay reads how many doses a day a frequency text means ("once", "twice", "3 times a day"), 0 when it is not
// a fixed number ("When wheezing"). Port of the web dosesPerDay.
func DosesPerDay(frequency string) int {
	f := strings.ToLower(strings.TrimSpace(frequency))
	switch {
	case strings.HasPrefix(f, "once"), strings.HasPrefix(f, "sekali"):
		return 1
	case strings.HasPrefix(f, "twice"), strings.HasPrefix(f, "dua kali"):
		return 2
	}
	if m := timesRe.FindStringSubmatch(f); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && n <= 24 {
			return n
		}
	}
	return 0
}

// perDay is the structured doses per day of a line, else parsed from the frequency text.
func perDay(it domain.Item) int {
	if it.DosesPerDay != nil && *it.DosesPerDay > 0 {
		return *it.DosesPerDay
	}
	return DosesPerDay(it.Frequency)
}

// Amount reads an ingredient amount typed as a decimal string ("120", "2.5", "2,5"); 0 when it is not positive.
func Amount(s string) float64 {
	s = strings.TrimSpace(s)
	if !amountRe.MatchString(s) {
		return 0
	}
	v, err := strconv.ParseFloat(strings.Replace(s, ",", ".", 1), 64)
	if err != nil || !(v > 0) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// MgPerKgDay is the dose of one ingredient per kg and day, rounded to one decimal, ok false when it cannot be worked
// out (no weight, no fixed dosing, no amount).
func MgPerKgDay(amount float64, dosesPerDay int, weightKg float64) (float64, bool) {
	if dosesPerDay <= 0 || amount <= 0 || weightKg <= 0 {
		return 0, false
	}
	return math.Round(amount*float64(dosesPerDay)/weightKg*10) / 10, true
}

func (r Reference) agent(code, name string) (domain.CompoundAgent, bool) {
	for _, a := range r.Agents {
		if code != "" && a.Code == code {
			return a, true
		}
	}
	if name = strings.TrimSpace(name); name != "" {
		for _, a := range r.Agents {
			if strings.EqualFold(a.Name, name) {
				return a, true
			}
		}
	}
	return domain.CompoundAgent{}, false
}

func firstWord(s string) string {
	f := strings.Fields(strings.ToLower(s))
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

// Check runs every rule. Issues are ordered by line, then by rule. Each issue is stop (blocks signing) or warning.
func Check(in Input, ref Reference) Result {
	var issues []domain.SafetyIssue
	add := func(level string, i int, it domain.Item, code, ingredient, msg string) {
		issues = append(issues, domain.SafetyIssue{ItemIndex: i, Level: level, Code: code, Message: msg, ItemID: it.ID, Ingredient: ingredient})
	}
	penAllergy := PenicillinAllergy(in.Patient.Allergies)
	weight := 0.0
	if in.WeightKg != nil {
		weight = *in.WeightKg
	}
	var (
		stopAllergy, stopAge bool
		dosesChecked         bool
		doseExceeded         bool
		weightNeeded         bool
		groups               = map[string]int{} // active ingredient -> first line
	)

	for i, it := range in.Items {
		if m, ok := ref.Medicines[it.MedicineCode]; ok && it.Compound == nil {
			if m.Penicillin && penAllergy {
				add(domain.LevelStop, i, it, domain.CodePenicillinAllergy, "", "A penicillin-class medicine is on the list for a patient with penicillin allergy.")
				stopAllergy = true
			}
			if m.MinAgeYears != nil && *m.MinAgeYears > in.Patient.AgeYears {
				add(domain.LevelStop, i, it, domain.CodeMinAge, "", fmt.Sprintf("%s is not suitable under %d years.", m.Name, *m.MinAgeYears))
				stopAge = true
			}
			if g := strings.ToLower(m.ActiveIngredient); g != "" {
				if _, dup := groups[g]; dup {
					add(domain.LevelStop, i, it, domain.CodeDuplicateTherapy, "", fmt.Sprintf("Two %s products are on the list. Keep only one.", m.ActiveIngredient))
				} else {
					groups[g] = i
				}
			}
		}
		c := it.Compound
		if c == nil {
			continue
		}
		if len(c.Ingredients) == 0 {
			add(domain.LevelStop, i, it, domain.CodeCompoundEmpty, "", "Add at least one ingredient to the compound.")
			continue
		}
		topical := ref.Forms[c.Form].Topical
		for _, ing := range c.Ingredients {
			agent, known := ref.agent(ing.AgentCode, ing.Name)
			code := ing.AgentCode
			if known {
				code = agent.Code
			}
			amount := Amount(ing.Amount)
			if amount == 0 {
				add(domain.LevelStop, i, it, domain.CodeAmountMissing, code, fmt.Sprintf("%s needs an amount.", ing.Name))
				continue
			}
			if !known {
				continue
			}
			if agent.Penicillin && penAllergy {
				add(domain.LevelStop, i, it, domain.CodePenicillinAllergy, code, fmt.Sprintf("%s is a penicillin-class medicine and the patient is allergic.", ing.Name))
				stopAllergy = true
			}
			if agent.MinAgeYears != nil && *agent.MinAgeYears > in.Patient.AgeYears {
				add(domain.LevelStop, i, it, domain.CodeMinAge, code, fmt.Sprintf("%s is not suitable under %d years.", ing.Name, *agent.MinAgeYears))
				stopAge = true
			}
			if topical || agent.MaxMgPerKgDay == nil {
				continue
			}
			weightNeeded = true
			perKg, ok := MgPerKgDay(amount, perDay(it), weight)
			if !ok {
				continue
			}
			dosesChecked = true
			if perKg > *agent.MaxMgPerKgDay {
				add(domain.LevelStop, i, it, domain.CodeMaxDoseExceeded, code, fmt.Sprintf("%s comes to %s mg/kg a day, above the usual maximum of %s mg/kg.", ing.Name, num(perKg), num(*agent.MaxMgPerKgDay)))
				doseExceeded = true
			}
		}
		// An ingredient that is also a standalone line (the web matches the first word of the name).
		for _, ing := range c.Ingredients {
			w := firstWord(ing.Name)
			if w == "" {
				continue
			}
			for j, other := range in.Items {
				if j == i || other.Compound != nil || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(other.Name)), w) {
					continue
				}
				add(domain.LevelStop, i, it, domain.CodeIngredientAlsoPrescribe, ing.AgentCode, fmt.Sprintf("%s is in the compound and also prescribed on its own (%s).", ing.Name, other.Name))
				break
			}
		}
	}
	if weightNeeded && weight <= 0 {
		issues = append(issues, domain.SafetyIssue{ItemIndex: -1, Level: domain.LevelWarning, Code: domain.CodeWeightUnknown,
			Message: "No weight is recorded, so the dose per kg cannot be checked."})
	}

	var passed []string
	if !stopAllergy {
		passed = append(passed, domain.CheckAllergy)
	}
	if !stopAge {
		passed = append(passed, domain.CheckAge)
	}
	if dosesChecked && !doseExceeded {
		passed = append(passed, domain.CheckDoses)
	}
	return Result{Issues: issues, Passed: passed}
}

// num prints a number without a trailing ".0" (190.7, 60, 1.6).
func num(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
