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

// Refs are the SATUSEHAT ids a visit's bundle points at.
type Refs struct{ OrgID, PatientIHS, PractitionerIHS, LocationID, LocationName string }

// Bundle is the FHIR transaction of a finished visit: its Encounter (the patient, the doctor as attender, the facility's Location and a
// pointer to each diagnosis) and one Condition per coded diagnosis, all or nothing. Free text never goes in.
func Bundle(r Refs, v domain.Visit) map[string]any {
	// SATUSEHAT rejects a period that ends before it starts (a patient seen ahead of the booked slot), so the end never precedes the start.
	period := map[string]any{"start": v.Start.UTC().Format(time.RFC3339)}
	if v.End != nil {
		end := *v.End
		if end.Before(v.Start) {
			end = v.Start
		}
		period["end"] = end.UTC().Format(time.RFC3339)
	}
	subject := map[string]any{"reference": "Patient/" + r.PatientIHS}
	encURL := "urn:uuid:" + newUUID()
	condURLs := make([]string, len(v.Diagnoses))
	diagnosis := make([]any, 0, len(v.Diagnoses))
	for i := range v.Diagnoses {
		condURLs[i] = "urn:uuid:" + newUUID()
		diagnosis = append(diagnosis, map[string]any{
			"condition": map[string]any{"reference": condURLs[i]},
			"use":       map[string]any{"coding": []any{map[string]any{"system": "http://terminology.hl7.org/CodeSystem/diagnosis-role", "code": "DD", "display": "Discharge diagnosis"}}},
			"rank":      i + 1,
		})
	}
	enc := map[string]any{
		"resourceType": "Encounter", "status": "finished",
		"identifier": []any{map[string]any{"system": "http://sys-ids.kemkes.go.id/encounter/" + r.OrgID, "value": v.AppointmentID}},
		"class":      map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v3-ActCode", "code": "AMB", "display": "ambulatory"},
		"subject":    subject,
		"participant": []any{map[string]any{
			"type":       []any{map[string]any{"coding": []any{map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v3-ParticipationType", "code": "ATND", "display": "attender"}}}},
			"individual": map[string]any{"reference": "Practitioner/" + r.PractitionerIHS},
		}},
		"period":          period,
		"location":        []any{map[string]any{"location": map[string]any{"reference": "Location/" + r.LocationID, "display": r.LocationName}}},
		"statusHistory":   []any{map[string]any{"status": "finished", "period": period}},
		"serviceProvider": map[string]any{"reference": "Organization/" + r.OrgID},
	}
	if len(diagnosis) > 0 {
		enc["diagnosis"] = diagnosis
	}
	entries := []any{map[string]any{"fullUrl": encURL, "resource": enc, "request": map[string]any{"method": "POST", "url": "Encounter"}}}
	for i, dx := range v.Diagnoses {
		entries = append(entries, map[string]any{
			"fullUrl": condURLs[i],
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
