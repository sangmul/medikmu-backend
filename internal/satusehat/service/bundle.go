package service

import (
	"crypto/rand"
	"fmt"
	"time"

	"github.com/sangmul/medikmu-backend/internal/satusehat/domain"
)

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Bundle is the FHIR transaction of a finished visit: its Encounter and one Condition per coded diagnosis, all or nothing. The
// Encounter points at the patient's IHS number and the facility's organisation; free text never goes in.
func Bundle(orgID, ihs string, v domain.Visit) map[string]any {
	period := map[string]any{"start": v.Start.UTC().Format(time.RFC3339)}
	if v.End != nil {
		period["end"] = v.End.UTC().Format(time.RFC3339)
	}
	subject := map[string]any{"reference": "Patient/" + ihs}
	encURL := "urn:uuid:" + newUUID()
	entries := []any{map[string]any{
		"fullUrl": encURL,
		"resource": map[string]any{
			"resourceType": "Encounter", "status": "finished",
			"identifier":      []any{map[string]any{"system": "http://sys-ids.kemkes.go.id/encounter/" + orgID, "value": v.AppointmentID}},
			"class":           map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v3-ActCode", "code": "AMB", "display": "ambulatory"},
			"subject":         subject,
			"period":          period,
			"statusHistory":   []any{map[string]any{"status": "finished", "period": period}},
			"serviceProvider": map[string]any{"reference": "Organization/" + orgID},
		},
		"request": map[string]any{"method": "POST", "url": "Encounter"},
	}}
	for _, dx := range v.Diagnoses {
		entries = append(entries, map[string]any{
			"fullUrl": "urn:uuid:" + newUUID(),
			"resource": map[string]any{
				"resourceType":   "Condition",
				"clinicalStatus": map[string]any{"coding": []any{map[string]any{"system": "http://terminology.hl7.org/CodeSystem/condition-clinical", "code": "active"}}},
				"category":       []any{map[string]any{"coding": []any{map[string]any{"system": "http://terminology.hl7.org/CodeSystem/condition-category", "code": "encounter-diagnosis"}}}},
				"code":           map[string]any{"coding": []any{map[string]any{"system": "http://hl7.org/fhir/sid/icd-10", "code": dx.Code}}},
				"subject":        subject,
				"encounter":      map[string]any{"reference": encURL},
			},
			"request": map[string]any{"method": "POST", "url": "Condition"},
		})
	}
	return map[string]any{"resourceType": "Bundle", "type": "transaction", "entry": entries}
}
