package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/documents/domain"
)

// The content of each type. Unknown fields are rejected, so a client cannot smuggle data into a legal letter.
type sickLeave struct {
	Diagnosis     string `json:"diagnosis"`
	ShowDiagnosis bool   `json:"show_diagnosis"`
	StartDate     string `json:"start_date"`
	Days          int    `json:"days"`
	Note          string `json:"note"`
}

type healthCert struct {
	Purpose        string `json:"purpose"`
	HeightCM       string `json:"height_cm"`
	WeightKG       string `json:"weight_kg"`
	BP             string `json:"bp"`
	Findings       string `json:"findings"`
	Conclusion     string `json:"conclusion"`
	ConclusionNote string `json:"conclusion_note"`
	ValidDays      int    `json:"valid_days"`
}

type referral struct {
	Facility   string `json:"facility"`
	Unit       string `json:"unit"`
	Urgency    string `json:"urgency"`
	Diagnosis  string `json:"diagnosis"`
	Summary    string `json:"summary"`
	Therapy    string `json:"therapy"`
	Reason     string `json:"reason"`
	IncludeLab bool   `json:"include_labs"`
}

type control struct {
	Date              string `json:"date"`
	Time              string `json:"time"`
	Unit              string `json:"unit"`
	Reason            string `json:"reason"`
	Instructions      string `json:"instructions"`
	CreateAppointment bool   `json:"create_appointment"`
}

var (
	dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	timeRe = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)
)

func newContent(t string) any {
	switch t {
	case domain.TypeSickLeave:
		return &sickLeave{}
	case domain.TypeHealthCert:
		return &healthCert{}
	case domain.TypeReferral:
		return &referral{}
	case domain.TypeControl:
		return &control{}
	}
	return nil
}

// parseContent decodes raw into the type's struct (unknown fields and wrong shapes are errors), checks lengths and enums, and
// returns the normalised JSON. This is the draft check; validateForIssue is the full one.
func parseContent(t string, raw json.RawMessage) (any, []byte, error) {
	v := newContent(t)
	if v == nil {
		return nil, nil, &domain.ValidationError{Fields: map[string]string{"type": "unknown type"}}
	}
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return nil, nil, &domain.ValidationError{Fields: map[string]string{"content": describe(err)}}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, &domain.ValidationError{Fields: map[string]string{"content": "must be one JSON object"}}
	}
	f := map[string]string{}
	long := func(name, s string) {
		if utf8.RuneCountInString(s) > domain.MaxText {
			f["content."+name] = fmt.Sprintf("must be at most %d characters", domain.MaxText)
		}
	}
	switch c := v.(type) {
	case *sickLeave:
		long("diagnosis", c.Diagnosis)
		long("note", c.Note)
	case *healthCert:
		for k, s := range map[string]string{"purpose": c.Purpose, "height_cm": c.HeightCM, "weight_kg": c.WeightKG, "bp": c.BP, "findings": c.Findings, "conclusion_note": c.ConclusionNote} {
			long(k, s)
		}
		if c.Conclusion != "" && c.Conclusion != "healthy" && c.Conclusion != "healthy_with_notes" && c.Conclusion != "not_fit" {
			f["content.conclusion"] = "must be healthy, healthy_with_notes or not_fit"
		}
	case *referral:
		for k, s := range map[string]string{"facility": c.Facility, "unit": c.Unit, "diagnosis": c.Diagnosis, "summary": c.Summary, "therapy": c.Therapy, "reason": c.Reason} {
			long(k, s)
		}
		if c.Urgency != "" && c.Urgency != "Routine" && c.Urgency != "Urgent" && c.Urgency != "Emergency" {
			f["content.urgency"] = "must be Routine, Urgent or Emergency"
		}
	case *control:
		for k, s := range map[string]string{"unit": c.Unit, "reason": c.Reason, "instructions": c.Instructions} {
			long(k, s)
		}
	}
	if len(f) > 0 {
		return nil, nil, &domain.ValidationError{Fields: f}
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal content: %w", err)
	}
	return v, out, nil
}

func describe(err error) string {
	var ute *json.UnmarshalTypeError
	switch {
	case errors.As(err, &ute):
		return "field " + ute.Field + " has the wrong type"
	case strings.HasPrefix(err.Error(), "json: unknown field"):
		return strings.TrimPrefix(err.Error(), "json: ")
	}
	return "must be a JSON object with this document type's fields"
}

func blank(s string) bool { return strings.TrimSpace(s) == "" }

// validateForIssue runs the full rules of a type. today is the local date.
func validateForIssue(v any, today string) map[string]string {
	f := map[string]string{}
	req := func(name, s string) {
		if blank(s) {
			f["content."+name] = "required"
		}
	}
	switch c := v.(type) {
	case *sickLeave:
		if !validDate(c.StartDate) {
			f["content.start_date"] = "must be a valid date, YYYY-MM-DD"
		}
		if c.Days < 1 || c.Days > 30 {
			f["content.days"] = "must be between 1 and 30"
		}
		if c.ShowDiagnosis {
			req("diagnosis", c.Diagnosis)
		}
	case *healthCert:
		req("purpose", c.Purpose)
		req("findings", c.Findings)
		if c.Conclusion == "" {
			f["content.conclusion"] = "required"
		} else if c.Conclusion != "healthy" {
			req("conclusion_note", c.ConclusionNote)
		}
		if c.ValidDays < 1 || c.ValidDays > 365 {
			f["content.valid_days"] = "must be between 1 and 365"
		}
	case *referral:
		req("facility", c.Facility)
		req("unit", c.Unit)
		req("diagnosis", c.Diagnosis)
		req("reason", c.Reason)
		req("summary", c.Summary)
	case *control:
		if !validDate(c.Date) {
			f["content.date"] = "must be a valid date, YYYY-MM-DD"
		} else if c.Date < today {
			f["content.date"] = "must be today or later"
		}
		if !timeRe.MatchString(c.Time) {
			f["content.time"] = "must be HH:MM"
		}
		req("unit", c.Unit)
		req("reason", c.Reason)
	}
	return f
}

func validDate(s string) bool {
	if !dateRe.MatchString(s) {
		return false
	}
	_, err := time.Parse(domain.DateLayout, s)
	return err == nil
}
