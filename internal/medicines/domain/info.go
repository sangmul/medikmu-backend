package domain

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Interaction is one plain-language "do not combine with" note.
type Interaction struct {
	With string `json:"with"`
	Note string `json:"note"`
}

// Info is the patient-facing text of a medicine, from a reviewed source. Plain language only: no dosing tables.
type Info struct {
	BrandExamples     []string
	Indications       string
	HowToTake         string
	Warnings          []string
	SideEffects       []string
	Interactions      []Interaction
	Storage           string
	PregnancyCategory string // A, B, C, D, X or ""
	PrescriptionOnly  *bool
	Source            string // the licensed or reviewed source, e.g. "Fornas 2023"
}

// InfoImport is one record of an import file.
type InfoImport struct {
	Code              string        `json:"code"`
	BrandExamples     []string      `json:"brand_examples"`
	Indications       string        `json:"indications"`
	HowToTake         string        `json:"how_to_take"`
	Warnings          []string      `json:"warnings"`
	SideEffects       []string      `json:"side_effects"`
	Interactions      []Interaction `json:"interactions"`
	Storage           string        `json:"storage"`
	PregnancyCategory string        `json:"pregnancy_category"`
	PrescriptionOnly  *bool         `json:"prescription_only"`
	Source            string        `json:"source"`
}

var codeRe = regexp.MustCompile(`^[A-Z0-9_]{1,40}$`)

const (
	maxText  = 1000
	maxItems = 20
	maxItem  = 300
)

func checkList(f map[string]string, key string, v []string) {
	if len(v) > maxItems {
		f[key] = fmt.Sprintf("at most %d items", maxItems)
		return
	}
	for i, s := range v {
		if strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > maxItem {
			f[fmt.Sprintf("%s[%d]", key, i)] = fmt.Sprintf("1 to %d characters", maxItem)
		}
	}
}

// Validate returns the invalid fields of one record, empty when it is acceptable.
func (i InfoImport) Validate() map[string]string {
	f := map[string]string{}
	if !codeRe.MatchString(i.Code) {
		f["code"] = "must be a formulary code"
	}
	if s := strings.TrimSpace(i.Source); s == "" || utf8.RuneCountInString(s) > 120 {
		f["source"] = "required, at most 120 characters"
	}
	for k, v := range map[string]string{"indications": i.Indications, "how_to_take": i.HowToTake} {
		if utf8.RuneCountInString(v) > maxText {
			f[k] = fmt.Sprintf("at most %d characters", maxText)
		}
	}
	if utf8.RuneCountInString(i.Storage) > 500 {
		f["storage"] = "at most 500 characters"
	}
	switch i.PregnancyCategory {
	case "", "A", "B", "C", "D", "X":
	default:
		f["pregnancy_category"] = "one of A, B, C, D, X"
	}
	checkList(f, "brand_examples", i.BrandExamples)
	checkList(f, "warnings", i.Warnings)
	checkList(f, "side_effects", i.SideEffects)
	if len(i.Interactions) > maxItems {
		f["interactions"] = fmt.Sprintf("at most %d items", maxItems)
	}
	for n, x := range i.Interactions {
		if strings.TrimSpace(x.With) == "" || strings.TrimSpace(x.Note) == "" ||
			utf8.RuneCountInString(x.With) > 120 || utf8.RuneCountInString(x.Note) > maxItem {
			f[fmt.Sprintf("interactions[%d]", n)] = "with and note are required"
		}
	}
	return f
}
