package domain_test

import (
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

func TestRefusal(t *testing.T) {
	tests := []struct {
		name  string
		kind  string
		asa   int
		major bool
		want  string
	}{
		{"general ASA 2 with major surgery on", "general", 2, true, ""},
		{"general ASA 3 is too high", "general", 3, true, domain.RefusedASATooHigh},
		{"ASA wins over the disabled flag", "general", 4, false, domain.RefusedASATooHigh},
		{"general without major surgery", "general", 1, false, domain.RefusedMajorSurgeryOff},
		{"spinal ASA 4 is not refused by this rule", "spinal", 4, false, ""},
		{"local ASA 5", "local", 5, false, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, msg := domain.Refusal(tc.kind, tc.asa, tc.major)
			if code != tc.want || (code != "" && msg == "") {
				t.Fatalf("refusal = %q %q, want %q", code, msg, tc.want)
			}
		})
	}
}

func TestSurgeryInputValidate(t *testing.T) {
	ok := domain.SurgeryInput{AdmissionID: "0192b200-0000-7000-8000-000000000001", Operation: "Appendectomy", SurgeonID: "0192f000-0000-7000-8000-000000000040",
		Anaesthesia: "general", ASA: 2, Room: 1, Start: time.Now(), Minutes: 90}
	if f := ok.Validate(); len(f) != 0 {
		t.Fatalf("valid input: %v", f)
	}
	tests := map[string]func(*domain.SurgeryInput){
		"operation":    func(i *domain.SurgeryInput) { i.Operation = "ab" },
		"asa":          func(i *domain.SurgeryInput) { i.ASA = 6 },
		"minutes":      func(i *domain.SurgeryInput) { i.Minutes = 9 },
		"room":         func(i *domain.SurgeryInput) { i.Room = 3 },
		"anaesthesia":  func(i *domain.SurgeryInput) { i.Anaesthesia = "gas" },
		"start":        func(i *domain.SurgeryInput) { i.Start = time.Time{} },
		"patient_name": func(i *domain.SurgeryInput) { i.AdmissionID = "" },
	}
	for field, mut := range tests {
		in := ok
		mut(&in)
		if f := in.Validate(); f[field] == "" {
			t.Errorf("%s not reported: %v", field, f)
		}
	}
	in := ok
	in.Minutes = 481
	if in.Validate()["minutes"] == "" {
		t.Error("481 minutes")
	}
}

func TestChecklist(t *testing.T) {
	if len(domain.ChecklistItems) != 7 || !domain.ValidChecklistItem("blood") || domain.ValidChecklistItem("x") {
		t.Fatal("checklist items")
	}
	if !domain.NeedsAnaesthetist("spinal") || domain.NeedsAnaesthetist("local") {
		t.Fatal("anaesthetist rule")
	}
}
