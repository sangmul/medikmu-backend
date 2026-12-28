package facilitieshttp_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/facilities/domain"
)

func TestSettingsEndpoints(t *testing.T) {
	e := newEnv(t)
	tok, uid := e.user("owner", "owner@example.com")
	rec := e.do("POST", "/api/v1/facilities", tok, `{"name":"Klinik Utama","kind":"clinic","clinic_class":"utama","operating_permit_number":"IZ-1","services":["UGD"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var fac struct {
		ID          string  `json:"id"`
		ClinicClass *string `json:"clinic_class"`
		Status      string  `json:"verification_status"`
	}
	decode(t, rec, &fac)
	if fac.ClinicClass == nil || *fac.ClinicClass != "utama" || fac.Status != "pending" {
		t.Fatalf("unexpected facility: %+v", fac)
	}
	admin := e.switchTo("owner", uid, fac.ID, domain.RoleAdmin)

	rec = e.do("GET", "/api/v1/facilities/current/settings", admin, "")
	if rec.Code != 200 || !contains(rec.Body.String(), `"pharmacy_billing":"separate"`) {
		t.Fatalf("defaults: %d %s", rec.Code, rec.Body)
	}
	body := `{"pharmacy_billing":"combined","pharmacist_required":true,"accepted_payments":{"cash":true,"qris":false,"card":false,"bpjs":false,"insurance":false}}`
	if rec = e.do("PUT", "/api/v1/facilities/current/settings", admin, body); rec.Code != 200 || !contains(rec.Body.String(), `"combined"`) {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	none := `{"pharmacy_billing":"separate","pharmacist_required":false,"accepted_payments":{"cash":false,"qris":false,"card":false,"bpjs":false,"insurance":false}}`
	if rec = e.do("PUT", "/api/v1/facilities/current/settings", admin, none); rec.Code != 422 || errCode(t, rec) != "no_payment_method" {
		t.Fatalf("no payment: %d %s", rec.Code, rec.Body)
	}
	if rec = e.do("PUT", "/api/v1/facilities/current/settings", admin, `{"pharmacy_billing":"separate","bogus":1}`); rec.Code != 400 {
		t.Fatalf("unknown field: %d", rec.Code)
	}
	if rec = e.do("GET", "/api/v1/facilities/current/settings", tok, ""); rec.Code != 403 {
		t.Fatalf("no active facility: want 403, got %d", rec.Code)
	}
}

func TestSettings_NotApplicableForBersama(t *testing.T) {
	e := newEnv(t)
	tok, uid := e.user("owner", "owner@example.com")
	rec := e.do("POST", "/api/v1/facilities", tok, clinicBody)
	var fac struct{ ID string }
	decode(t, rec, &fac)
	admin := e.switchTo("owner", uid, fac.ID, domain.RoleAdmin)
	body := `{"pharmacy_billing":"combined","pharmacist_required":false,"accepted_payments":{"cash":true,"qris":false,"card":false,"bpjs":false,"insurance":false}}`
	if rec = e.do("PUT", "/api/v1/facilities/current/settings", admin, body); rec.Code != 422 || errCode(t, rec) != "not_applicable" {
		t.Fatalf("want 422 not_applicable, got %d %s", rec.Code, rec.Body)
	}
}

func TestAcceptInvite_CredentialsValidated(t *testing.T) {
	e := newEnv(t)
	tok, uid := e.user("owner", "owner@example.com")
	rec := e.do("POST", "/api/v1/facilities", tok, clinicBody)
	var fac struct{ ID string }
	decode(t, rec, &fac)
	admin := e.switchTo("owner", uid, fac.ID, domain.RoleAdmin)
	rec = e.do("POST", "/api/v1/invites", admin, `{"email":"doc@example.com","role":"doctor"}`)
	var inv struct{ Token string }
	decode(t, rec, &inv)
	docTok, _ := e.user("doc", "doc@example.com")

	bad := `{"token":"` + inv.Token + `","credentials":{"str_number":"12"}}`
	if rec = e.do("POST", "/api/v1/invites/accept", docTok, bad); rec.Code != 422 || errCode(t, rec) != "validation_failed" {
		t.Fatalf("short STR: %d %s", rec.Code, rec.Body)
	}
	good := `{"token":"` + inv.Token + `","credentials":{"str_number":"1234567890123456"}}`
	if rec = e.do("POST", "/api/v1/invites/accept", docTok, good); rec.Code != 200 {
		t.Fatalf("accept: %d %s", rec.Code, rec.Body)
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func TestPatchSettingsAndUpdateSpecialties(t *testing.T) {
	e := newEnv(t)
	tok, uid := e.user("owner", "owner@example.com")
	rec := e.do("POST", "/api/v1/facilities", tok, `{"name":"Klinik Utama","kind":"clinic","clinic_class":"utama","operating_permit_number":"IZ-1"}`)
	var fac struct {
		ID string `json:"id"`
	}
	decode(t, rec, &fac)
	admin := e.switchTo("owner", uid, fac.ID, domain.RoleAdmin)

	tests := []struct {
		name, body string
		code       int
		contains   string
	}{
		{"one field", `{"pharmacist_required":true}`, 200, `"pharmacist_required":true`},
		{"keeps the rest", `{"accepted_payments":{"qris":false}}`, 200, `"cash":true`},
		{"validated", `{"pharmacy_billing":"weird"}`, 422, "validation_failed"},
		{"unknown field", `{"bogus":1}`, 400, "invalid_request"},
		{"empty", `{}`, 422, "body"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := e.do("PATCH", "/api/v1/facilities/current/settings", admin, tc.body)
			if rec.Code != tc.code || !contains(rec.Body.String(), tc.contains) {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
		})
	}
	if rec := e.do("PATCH", "/api/v1/facilities/current/settings", tok, `{"pharmacist_required":true}`); rec.Code != 403 {
		t.Fatalf("no active facility: %d", rec.Code)
	}

	rec = e.do("PUT", "/api/v1/facilities/current", admin, `{"name":"Klinik Utama","operating_permit_number":"IZ-1","specialties":["Anak","Bedah"]}`)
	if rec.Code != 200 || !contains(rec.Body.String(), `"specialties":["Anak","Bedah"]`) {
		t.Fatalf("put specialties: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("PUT", "/api/v1/facilities/current", admin, `{"name":"Klinik Utama","operating_permit_number":"IZ-1","beds":5}`)
	if rec.Code != 422 || !contains(rec.Body.String(), "beds") {
		t.Fatalf("beds on a clinic: %d %s", rec.Code, rec.Body)
	}
}
