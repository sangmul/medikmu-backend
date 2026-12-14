package service

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

var (
	codeRe   = regexp.MustCompile(`^[A-Z0-9_]{1,40}$`)
	amountRe = regexp.MustCompile(`^\d{1,7}([.,]\d{1,4})?$`)
)

// validateDraft trims and checks a draft. Errors are keyed like the clients show them: items[1].compound.ingredients.
func validateDraft(in *domain.DraftInput, create bool) error {
	f := map[string]string{}
	in.VisitID = strings.TrimSpace(in.VisitID)
	in.WeightSource = strings.TrimSpace(in.WeightSource)
	if create {
		switch {
		case in.PatientID == "":
			f["patient_id"] = "required"
		case !uuidRe.MatchString(in.PatientID):
			f["patient_id"] = "must be a valid id"
		}
	}
	if in.VisitID != "" && !uuidRe.MatchString(in.VisitID) {
		f["visit_id"] = "must be a valid id"
	}
	if in.WeightKg != nil {
		kg := *in.WeightKg
		switch {
		case math.IsNaN(kg) || kg < domain.MinWeightKg || kg > domain.MaxWeightKg:
			f["weight_kg"] = fmt.Sprintf("must be between %g and %g", domain.MinWeightKg, domain.MaxWeightKg)
		default:
			rounded := math.Round(kg*10) / 10
			in.WeightKg = &rounded
		}
		if !contains(domain.WeightSources, in.WeightSource) {
			f["weight_source"] = "must be measured, estimated or manual"
		}
	} else {
		in.WeightSource = "" // a source without a weight means nothing
	}
	switch {
	case len(in.Items) == 0:
		f["items"] = "add at least one medicine"
	case len(in.Items) > domain.MaxItems:
		f["items"] = fmt.Sprintf("at most %d medicines per prescription", domain.MaxItems)
	default:
		for i := range in.Items {
			validateItem(&in.Items[i], i, f)
		}
	}
	if len(f) > 0 {
		return invalid(f)
	}
	return nil
}

func validateItem(it *domain.Item, i int, f map[string]string) {
	key := func(field string) string { return fmt.Sprintf("items[%d].%s", i, field) }
	it.MedicineCode = strings.TrimSpace(it.MedicineCode)
	it.Name = strings.TrimSpace(it.Name)
	it.Strength = strings.TrimSpace(it.Strength)
	it.Dose = strings.TrimSpace(it.Dose)
	it.Frequency = strings.TrimSpace(it.Frequency)
	it.Duration = strings.TrimSpace(it.Duration)
	it.Quantity = strings.TrimSpace(it.Quantity)
	it.Instructions = strings.TrimSpace(it.Instructions)
	it.ID = "" // ids are assigned by the store

	if it.MedicineCode != "" && !codeRe.MatchString(it.MedicineCode) {
		f[key("medicine_code")] = "must be uppercase letters, digits and underscores"
	}
	text := func(field, v string, required bool, max int) {
		switch {
		case v == "" && required:
			f[key(field)] = "required"
		case runes(v) > max:
			f[key(field)] = fmt.Sprintf("must be at most %d characters", max)
		case hasControl(v):
			f[key(field)] = "must not contain control characters"
		}
	}
	text("name", it.Name, true, domain.MaxNameRunes)
	text("strength", it.Strength, false, domain.MaxStrengthRunes)
	text("dose", it.Dose, true, domain.MaxDoseRunes)
	text("frequency", it.Frequency, true, domain.MaxFrequencyRunes)
	text("duration", it.Duration, true, domain.MaxDurationRunes)
	text("quantity", it.Quantity, false, domain.MaxQuantityRunes)
	if runes(it.Instructions) > domain.MaxInstructionRunes {
		f[key("instructions")] = fmt.Sprintf("must be at most %d characters", domain.MaxInstructionRunes)
	}
	if it.DosesPerDay != nil && (*it.DosesPerDay < 1 || *it.DosesPerDay > 24) {
		f[key("doses_per_day")] = "must be between 1 and 24"
	}
	if it.QuantityCount != nil && (*it.QuantityCount < 1 || *it.QuantityCount > domain.MaxQuantityCount) {
		f[key("quantity_count")] = fmt.Sprintf("must be between 1 and %d", domain.MaxQuantityCount)
	}
	if it.Compound != nil {
		validateCompound(it.Compound, i, f)
	}
}

func validateCompound(c *domain.Compound, i int, f map[string]string) {
	key := func(field string) string { return fmt.Sprintf("items[%d].compound.%s", i, field) }
	if !contains(domain.CompoundForms, c.Form) {
		f[key("form")] = "must be powder_packets, capsules, syrup_mix or ointment_or_cream"
	}
	switch {
	case len(c.Ingredients) == 0:
		f[key("ingredients")] = "add at least one ingredient"
		return
	case len(c.Ingredients) > domain.MaxIngredients:
		f[key("ingredients")] = fmt.Sprintf("at most %d ingredients", domain.MaxIngredients)
		return
	}
	for j := range c.Ingredients {
		ing := &c.Ingredients[j]
		ik := func(field string) string { return fmt.Sprintf("items[%d].compound.ingredients[%d].%s", i, j, field) }
		ing.AgentCode = strings.TrimSpace(ing.AgentCode)
		ing.Name = strings.TrimSpace(ing.Name)
		ing.Amount = strings.TrimSpace(ing.Amount)
		if ing.AgentCode != "" && !codeRe.MatchString(ing.AgentCode) {
			f[ik("agent_code")] = "must be uppercase letters, digits and underscores"
		}
		switch {
		case ing.Name == "":
			f[ik("name")] = "required"
		case runes(ing.Name) > domain.MaxIngredientRunes:
			f[ik("name")] = fmt.Sprintf("must be at most %d characters", domain.MaxIngredientRunes)
		case hasControl(ing.Name):
			f[ik("name")] = "must not contain control characters"
		}
		amt, ok := ParseAmount(ing.Amount)
		switch {
		case !ok:
			f[ik("amount")] = "must be a positive number"
		case c.Form == domain.FormOintment && amt > 100:
			f[ik("amount")] = "must be at most 100 percent"
		case amt > domain.MaxAmount:
			f[ik("amount")] = "is too large"
		}
	}
}

// ParseAmount reads an ingredient amount typed as a decimal string ("120", "2.5", "2,5") into a positive number.
func ParseAmount(s string) (float64, bool) {
	if !amountRe.MatchString(s) {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.Replace(s, ",", ".", 1), 64)
	if err != nil || !(v > 0) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// validateCheck is the lenient validation of the live check: the draft is still being composed, so an empty compound or
// a missing amount are findings of the engine (compound_empty, amount_missing), not request errors. Only the shape and
// the limits are checked here.
func validateCheck(in *domain.CheckInput) error {
	f := map[string]string{}
	switch {
	case in.PatientID == "":
		f["patient_id"] = "required"
	case !uuidRe.MatchString(in.PatientID):
		f["patient_id"] = "must be a valid id"
	}
	if in.WeightKg != nil {
		if kg := *in.WeightKg; math.IsNaN(kg) || kg < domain.MinWeightKg || kg > domain.MaxWeightKg {
			f["weight_kg"] = fmt.Sprintf("must be between %g and %g", domain.MinWeightKg, domain.MaxWeightKg)
		}
	}
	if len(in.Items) > domain.MaxItems {
		f["items"] = fmt.Sprintf("at most %d medicines per prescription", domain.MaxItems)
	}
	for i := range in.Items {
		it := &in.Items[i]
		key := func(field string) string { return fmt.Sprintf("items[%d].%s", i, field) }
		it.ID = strings.TrimSpace(it.ID)
		it.MedicineCode = strings.TrimSpace(it.MedicineCode)
		it.Name = strings.TrimSpace(it.Name)
		it.Frequency = strings.TrimSpace(it.Frequency)
		if runes(it.ID) > 64 || hasControl(it.ID) {
			f[key("id")] = "must be at most 64 characters"
		}
		if it.MedicineCode != "" && !codeRe.MatchString(it.MedicineCode) {
			f[key("medicine_code")] = "must be uppercase letters, digits and underscores"
		}
		if runes(it.Name) > domain.MaxNameRunes || hasControl(it.Name) {
			f[key("name")] = fmt.Sprintf("must be at most %d characters", domain.MaxNameRunes)
		}
		if runes(it.Frequency) > domain.MaxFrequencyRunes || hasControl(it.Frequency) {
			f[key("frequency")] = fmt.Sprintf("must be at most %d characters", domain.MaxFrequencyRunes)
		}
		if it.DosesPerDay != nil && (*it.DosesPerDay < 1 || *it.DosesPerDay > 24) {
			f[key("doses_per_day")] = "must be between 1 and 24"
		}
		c := it.Compound
		if c == nil {
			continue
		}
		if !contains(domain.CompoundForms, c.Form) {
			f[key("compound.form")] = "must be powder_packets, capsules, syrup_mix or ointment_or_cream"
		}
		if len(c.Ingredients) > domain.MaxIngredients {
			f[key("compound.ingredients")] = fmt.Sprintf("at most %d ingredients", domain.MaxIngredients)
			continue
		}
		for j := range c.Ingredients {
			ing := &c.Ingredients[j]
			ing.AgentCode = strings.TrimSpace(ing.AgentCode)
			ing.Name = strings.TrimSpace(ing.Name)
			ing.Amount = strings.TrimSpace(ing.Amount)
			ik := func(field string) string { return fmt.Sprintf("items[%d].compound.ingredients[%d].%s", i, j, field) }
			if ing.AgentCode != "" && !codeRe.MatchString(ing.AgentCode) {
				f[ik("agent_code")] = "must be uppercase letters, digits and underscores"
			}
			if runes(ing.Name) > domain.MaxIngredientRunes || hasControl(ing.Name) {
				f[ik("name")] = fmt.Sprintf("must be at most %d characters", domain.MaxIngredientRunes)
			}
			if runes(ing.Amount) > 12 || hasControl(ing.Amount) {
				f[ik("amount")] = "is too long"
			}
		}
	}
	if len(f) > 0 {
		return invalid(f)
	}
	return nil
}
