package domain

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Specialty data (Phase 2 #19): append-only structured panels of the specialty chart tabs. `kind` selects the shape of
// `data`; the validators below are the contract (api/openapi.yaml repeats them as a oneOf per kind). A new kind is an
// additive change: add a validator to specialtyKinds. The kind is not tied to the doctor's specialty.

// CanUseSpecialty reports whether a role may append and read specialty entries.
func CanUseSpecialty(role string) bool { return role == roleDoctor }

// Limits.
const (
	MaxSpecialtyBytes    = 32 << 10
	DefaultSpecialtyList = 10
	MaxSpecialtyList     = 100
)

// Kinds of specialty data.
const (
	KindLesionMap     = "lesion_map"
	KindEyeExam       = "eye_exam"
	KindTestsOrdered  = "tests_ordered"
	KindMentalStatus  = "mental_status"
	KindSafetyPlan    = "safety_plan"
	KindRiskScores    = "risk_scores"
	KindCarePlan      = "care_plan"
	KindTreatmentPlan = "treatment_plan"
)

// SpecialtyEntry is one saved panel.
type SpecialtyEntry struct {
	ID        string
	PatientID string
	VisitID   string // empty when not tied to a visit
	Kind      string
	Data      json.RawMessage
	CreatedBy Person
	CreatedAt time.Time
}

// SpecialtyFilter selects a patient's entries of one kind, newest first. From and To bound created_at ([From, To)).
type SpecialtyFilter struct {
	Kind     string
	Cursor   *Cursor
	Limit    int
	From, To *time.Time
}

// SpecialtyStore is the persistence port for specialty entries. Every method is scoped to a facility.
type SpecialtyStore interface {
	// CreateSpecialty inserts an entry (the store sets ID, CreatedBy, CreatedAt). The patient and visit are checked in
	// the statement. Errors: ErrNotFound.
	CreateSpecialty(ctx context.Context, facilityID string, e SpecialtyEntry, createdBy string, at time.Time) (SpecialtyEntry, error)
	// ListSpecialty returns up to f.Limit+1 entries newest first (created_at, id).
	ListSpecialty(ctx context.Context, facilityID, patientID string, f SpecialtyFilter) ([]SpecialtyEntry, error)
}

// ValidSpecialtyKind reports whether kind is a known specialty kind.
func ValidSpecialtyKind(kind string) bool { _, ok := specialtyKinds[kind]; return ok }

// SpecialtyKinds returns the known kinds, sorted.
func SpecialtyKinds() []string {
	out := make([]string, 0, len(specialtyKinds))
	for k := range specialtyKinds {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// ValidateSpecialty checks data against the schema of kind and returns it compacted. Errors are keyed like
// "kind" or "data.lesions[0].severity". Unknown keys are rejected, so what is stored is what was specified.
func ValidateSpecialty(kind string, raw json.RawMessage) (json.RawMessage, map[string]string) {
	check, ok := specialtyKinds[kind]
	if !ok {
		return nil, map[string]string{"kind": "unknown kind"}
	}
	if len(raw) == 0 {
		return nil, map[string]string{"data": "is required"}
	}
	if len(raw) > MaxSpecialtyBytes {
		return nil, map[string]string{"data": fmt.Sprintf("must be %d KB or less", MaxSpecialtyBytes>>10)}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return nil, map[string]string{"data": "must be a JSON object"}
	}
	c := &checker{f: map[string]string{}}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, map[string]string{"data": "must be a JSON object"}
	}
	check(c, "data", obj)
	if len(c.f) > 0 {
		return nil, c.f
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, map[string]string{"data": "must be a JSON object"}
	}
	return json.RawMessage(buf.Bytes()), nil
}

var specialtyKinds = map[string]func(c *checker, path string, o map[string]any){
	KindLesionMap: func(c *checker, p string, o map[string]any) {
		c.known(p, o, "lesions", "iga_score", "total_count", "photo_file_ids")
		c.list(p, o, "lesions", true, 50, func(ip string, item any) {
			l := c.object(ip, item, "n", "site", "type", "count", "severity")
			if l == nil {
				return
			}
			c.integer(ip, l, "n", true, 1, 50)
			c.text(ip, l, "site", true, 80)
			c.text(ip, l, "type", true, 120)
			c.integer(ip, l, "count", true, 0, 1000)
			c.enum(ip, l, "severity", true, "mild", "moderate", "severe")
		})
		c.integer(p, o, "iga_score", false, 0, 4)
		c.integer(p, o, "total_count", false, 0, 10000)
		c.list(p, o, "photo_file_ids", false, 20, func(ip string, item any) {
			if s, ok := item.(string); !ok || !uuidPattern.MatchString(s) {
				c.fail(ip, "must be a UUID")
			}
		})
	},
	KindEyeExam: func(c *checker, p string, o map[string]any) {
		c.known(p, o, "od", "os")
		if o["od"] == nil && o["os"] == nil {
			c.fail(p, "needs od or os")
		}
		for _, eye := range []string{"od", "os"} {
			raw, present := o[eye]
			if !present {
				continue
			}
			e := c.object(p+"."+eye, raw, "va_without", "va_with", "pinhole", "iop_mmhg", "cup_disc")
			if e == nil {
				continue
			}
			ep := p + "." + eye
			c.text(ep, e, "va_without", false, 20)
			c.text(ep, e, "va_with", false, 20)
			c.text(ep, e, "pinhole", false, 20)
			c.number(ep, e, "iop_mmhg", false, 0, 80)
			c.number(ep, e, "cup_disc", false, 0, 1)
		}
	},
	KindTestsOrdered: func(c *checker, p string, o map[string]any) {
		c.known(p, o, "items")
		c.list(p, o, "items", true, 50, func(ip string, item any) {
			t := c.object(ip, item, "title", "sub", "status")
			if t == nil {
				return
			}
			c.text(ip, t, "title", true, 120)
			c.text(ip, t, "sub", false, 120)
			c.enum(ip, t, "status", true, "ordered", "scheduled", "done")
		})
	},
	KindMentalStatus: func(c *checker, p string, o map[string]any) {
		c.known(p, o, "areas", "phq9", "gad7")
		c.list(p, o, "areas", true, 30, func(ip string, item any) {
			a := c.object(ip, item, "area", "finding")
			if a == nil {
				return
			}
			c.text(ip, a, "area", true, 60)
			c.text(ip, a, "finding", true, 300)
		})
		c.integer(p, o, "phq9", false, 0, 27)
		c.integer(p, o, "gad7", false, 0, 21)
	},
	KindSafetyPlan: func(c *checker, p string, o map[string]any) {
		c.known(p, o, "risk_level", "updated_on", "emergency_contacts", "crisis_line")
		c.enum(p, o, "risk_level", true, "low", "moderate", "high")
		c.date(p, o, "updated_on", false)
		c.list(p, o, "emergency_contacts", false, 10, func(ip string, item any) {
			e := c.object(ip, item, "name", "phone")
			if e == nil {
				return
			}
			c.text(ip, e, "name", true, 100)
			if ph := c.text(ip, e, "phone", true, 20); ph != "" && !phonePattern.MatchString(ph) {
				c.fail(ip+".phone", "must be a phone number")
			}
		})
		c.text(p, o, "crisis_line", false, 60)
	},
	KindRiskScores: func(c *checker, p string, o map[string]any) {
		c.known(p, o, "heart_risk_10y_pct", "echo_ef_pct", "echo_on")
		if len(o) == 0 {
			c.fail(p, "needs at least one score")
		}
		c.number(p, o, "heart_risk_10y_pct", false, 0, 100)
		c.number(p, o, "echo_ef_pct", false, 0, 100)
		c.date(p, o, "echo_on", false)
	},
	KindCarePlan: func(c *checker, p string, o map[string]any) {
		c.known(p, o, "items")
		c.list(p, o, "items", true, 50, func(ip string, item any) {
			t := c.object(ip, item, "title", "last_done_on", "status")
			if t == nil {
				return
			}
			c.text(ip, t, "title", true, 120)
			c.date(ip, t, "last_done_on", false)
			c.enum(ip, t, "status", true, "ok", "due", "do_today", "order")
		})
	},
	KindTreatmentPlan: func(c *checker, p string, o map[string]any) {
		c.known(p, o, "items")
		c.list(p, o, "items", true, 50, func(ip string, item any) {
			t := c.object(ip, item, "tooth", "treatment", "visit_label", "cost_idr")
			if t == nil {
				return
			}
			c.text(ip, t, "tooth", true, 10)
			c.text(ip, t, "treatment", true, 200)
			c.text(ip, t, "visit_label", true, 40)
			c.integer(ip, t, "cost_idr", true, 0, 1_000_000_000)
		})
	},
}

var (
	uuidPattern  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	phonePattern = regexp.MustCompile(`^\+?[0-9][0-9 ()-]{5,19}$`)
)

// checker collects field errors of one specialty document.
type checker struct {
	f map[string]string
}

func (c *checker) fail(path, msg string) {
	if _, dup := c.f[path]; !dup {
		c.f[path] = msg
	}
}

// known rejects keys that are not in the schema.
func (c *checker) known(path string, o map[string]any, allowed ...string) {
	for k := range o {
		if !slices.Contains(allowed, k) {
			c.fail(path+"."+k, "unknown field")
		}
	}
}

// object returns v as a map after rejecting unknown keys, or nil (with an error) when it is not an object.
func (c *checker) object(path string, v any, allowed ...string) map[string]any {
	o, ok := v.(map[string]any)
	if !ok {
		c.fail(path, "must be an object")
		return nil
	}
	c.known(path, o, allowed...)
	return o
}

// list checks an array under key and calls each for every item with its path ("data.lesions[0]").
func (c *checker) list(path string, o map[string]any, key string, required bool, max int, each func(itemPath string, item any)) {
	v, present := o[key]
	if !present || v == nil {
		if required {
			c.fail(path+"."+key, "is required")
		}
		return
	}
	arr, ok := v.([]any)
	switch {
	case !ok:
		c.fail(path+"."+key, "must be a list")
	case len(arr) > max:
		c.fail(path+"."+key, fmt.Sprintf("at most %d items", max))
	case required && len(arr) == 0:
		c.fail(path+"."+key, "needs at least one item")
	default:
		for i, item := range arr {
			each(fmt.Sprintf("%s.%s[%d]", path, key, i), item)
		}
	}
}

// text checks a string and returns the trimmed value ("" when absent or invalid).
func (c *checker) text(path string, o map[string]any, key string, required bool, max int) string {
	p := path + "." + key
	v, present := o[key]
	if !present || v == nil {
		if required {
			c.fail(p, "is required")
		}
		return ""
	}
	s, ok := v.(string)
	s = strings.TrimSpace(s)
	switch {
	case !ok:
		c.fail(p, "must be text")
	case s == "" && required:
		c.fail(p, "is required")
	case utf8.RuneCountInString(s) > max:
		c.fail(p, fmt.Sprintf("must be %d characters or less", max))
	default:
		return s
	}
	return ""
}

func (c *checker) enum(path string, o map[string]any, key string, required bool, values ...string) {
	p := path + "." + key
	v, present := o[key]
	if !present || v == nil {
		if required {
			c.fail(p, "is required")
		}
		return
	}
	if s, ok := v.(string); !ok || !slices.Contains(values, s) {
		c.fail(p, "must be "+orList(values))
	}
}

func orList(v []string) string {
	if len(v) < 2 {
		return strings.Join(v, "")
	}
	return strings.Join(v[:len(v)-1], ", ") + " or " + v[len(v)-1]
}

func (c *checker) number(path string, o map[string]any, key string, required bool, min, max float64) {
	p := path + "." + key
	v, present := o[key]
	if !present || v == nil {
		if required {
			c.fail(p, "is required")
		}
		return
	}
	n, ok := v.(json.Number)
	var x float64
	if ok {
		var err error
		x, err = n.Float64()
		ok = err == nil && !math.IsInf(x, 0) && !math.IsNaN(x)
	}
	if !ok || x < min || x > max {
		c.fail(p, fmt.Sprintf("must be a number from %v to %v", min, max))
	}
}

func (c *checker) integer(path string, o map[string]any, key string, required bool, min, max int64) {
	p := path + "." + key
	v, present := o[key]
	if !present || v == nil {
		if required {
			c.fail(p, "is required")
		}
		return
	}
	n, ok := v.(json.Number)
	var x int64
	if ok {
		var err error
		x, err = n.Int64()
		ok = err == nil
	}
	if !ok || x < min || x > max {
		c.fail(p, fmt.Sprintf("must be a whole number from %d to %d", min, max))
	}
}

func (c *checker) date(path string, o map[string]any, key string, required bool) {
	p := path + "." + key
	v, present := o[key]
	if !present || v == nil {
		if required {
			c.fail(p, "is required")
		}
		return
	}
	s, ok := v.(string)
	if ok {
		t, err := time.Parse("2006-01-02", s)
		ok = err == nil && t.Format("2006-01-02") == s
	}
	if !ok {
		c.fail(p, "format YYYY-MM-DD")
	}
}
