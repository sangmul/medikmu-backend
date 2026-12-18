package rxhttp_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// pharmacyEnv logs in a doctor of the clinic, a pharmacist and an admin of the pharmacy (whose facility id is pharmaID)
// and a pharmacist of an unrelated third facility.
type pharmacyEnv struct {
	*env
	doc, apt, adm, third string
}

func newPharmacyEnv(t *testing.T) *pharmacyEnv {
	t.Helper()
	e := newEnv(t)
	return &pharmacyEnv{env: e,
		doc:   e.login(t, "anindya@a.test", facA, "doctor", "dr. Anindya Prameswari, Sp.A"),
		apt:   e.login(t, "wulan@p.test", pharmaID, "pharmacist", "apt. Wulan"),
		adm:   e.login(t, "owner@p.test", pharmaID, "admin", "Owner Apotek"),
		third: e.login(t, "third@c.test", facB, "pharmacist", "apt. Third")}
}

// send creates a prescription and signs it to the pharmacy; it returns the id.
func (e *pharmacyEnv) send(t *testing.T) string {
	t.Helper()
	m := decode(t, e.handler("POST", "/api/v1/prescriptions", e.doc, createBody))
	id := m["id"].(string)
	rec := e.handler("POST", "/api/v1/prescriptions/"+id+"/sign", e.doc,
		`{"destination":{"kind":"pharmacy","pharmacy_id":"`+pharmaID+`"},"signing_pin":"482916"}`)
	if rec.Code != 200 {
		t.Fatalf("sign: %d %s", rec.Code, rec.Body)
	}
	return id
}

func TestPharmaciesEndpoint(t *testing.T) {
	e := newPharmacyEnv(t)
	rec := e.handler("GET", "/api/v1/pharmacies?limit=10", e.doc, "")
	data := decode(t, rec)["data"].([]any)
	if rec.Code != 200 || len(data) != 1 || data[0].(map[string]any)["id"] != pharmaID || data[0].(map[string]any)["kind"] != "external" {
		t.Errorf("pharmacies: %d %s", rec.Code, rec.Body)
	}
	if rec := e.handler("GET", "/api/v1/pharmacies", e.apt, ""); rec.Code != 403 {
		t.Errorf("pharmacist: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/pharmacies", "", ""); rec.Code != 401 {
		t.Errorf("anonymous: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/pharmacies?limit=abc", e.doc, ""); rec.Code != 422 {
		t.Errorf("limit: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/pharmacies?limit=0", e.doc, ""); rec.Code != 422 {
		t.Errorf("limit 0: %d", rec.Code)
	}
}

func TestPharmacyQueueProjection(t *testing.T) {
	e := newPharmacyEnv(t)
	id := e.send(t)
	rec := e.handler("GET", "/api/v1/pharmacy/prescriptions", e.apt, "")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("queue: %d %s", rec.Code, rec.Body)
	}
	m := decode(t, rec)
	data := m["data"].([]any)
	counts := m["counts"].(map[string]any)
	if len(data) != 1 || counts["sent_to_pharmacy"] != float64(1) || counts["collected_today"] != float64(0) || m["next_cursor"] != nil {
		t.Fatalf("queue: %v", m)
	}
	row := data[0].(map[string]any)
	patient := row["patient"].(map[string]any)
	prescriber := row["prescriber"].(map[string]any)
	if row["id"] != id || row["status"] != "sent_to_pharmacy" || row["weight_kg"] != 11.8 || patient["full_name"] != "Salsabila Nur" || patient["birth_date"] != "2024-07-14" ||
		prescriber["full_name"] != "dr. Anindya Prameswari, Sp.A" || prescriber["facility_name"] != "Klinik Sehat Bersama" || row["verified_by_name"] != nil || row["ready_at"] != nil ||
		row["sent_at"] != "2026-12-02T03:14:00Z" || len(row["items"].([]any)) != 2 {
		t.Errorf("row: %v", row)
	}
	// The projection holds no MRN, phone, address, diagnosis, note or the clinic's own ids.
	body := rec.Body.String()
	for _, banned := range []string{"RM-000009", `"mrn"`, `"phone"`, `"address"`, `"nik"`, `"diagnos`, `"notes"`, "patient_id", "visit_id", "doctor_id", patKen, visKen, facA} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(banned)) {
			t.Errorf("the pharmacy payload holds %q: %s", banned, body)
		}
	}
	for _, k := range []string{"patient", "prescriber", "items", "weight_kg", "sent_at"} {
		if _, ok := row[k]; !ok {
			t.Errorf("missing %s", k)
		}
	}
	// The one item with a compound keeps its ingredients; the others only what dispensing needs.
	items := row["items"].([]any)
	if _, has := items[0].(map[string]any)["medicine_code"]; has {
		t.Errorf("the pharmacy item holds the formulary code: %v", items[0])
	}
	if len(items[1].(map[string]any)["compound"].(map[string]any)["ingredients"].([]any)) != 3 {
		t.Errorf("compound: %v", items[1])
	}

	// Detail: the same plus note, reason and history.
	rec = e.handler("GET", "/api/v1/pharmacy/prescriptions/"+id, e.apt, "")
	d := decode(t, rec)
	if rec.Code != 200 || d["pharmacy_note"] != nil || d["return_reason"] != nil || len(d["status_history"].([]any)) != 1 {
		t.Errorf("detail: %d %v", rec.Code, d)
	}
	// The status filter and the search.
	if rec := e.handler("GET", "/api/v1/pharmacy/prescriptions?status=preparing,ready_for_pickup&q=salsa", e.apt, ""); len(decode(t, rec)["data"].([]any)) != 0 {
		t.Errorf("filter: %s", rec.Body)
	}
	if rec := e.handler("GET", "/api/v1/pharmacy/prescriptions?status=draft", e.apt, ""); rec.Code != 422 {
		t.Errorf("draft filter: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/pharmacy/prescriptions?cursor=zzz", e.apt, ""); rec.Code != 422 {
		t.Errorf("cursor: %d", rec.Code)
	}
}

func TestPharmacyIsolation(t *testing.T) {
	e := newPharmacyEnv(t)
	id := e.send(t)
	for _, c := range [][2]string{{"GET", ""}, {"POST", "/verify"}, {"POST", "/return"}, {"POST", "/ready"}, {"POST", "/collect"}} {
		rec := e.handler(c[0], "/api/v1/pharmacy/prescriptions/"+id+c[1], e.third, `{"reason":"wrong dose here","collected_by":"patient_or_guardian","id_checked":true}`)
		if code, _ := errOf(t, rec); rec.Code != 404 || code != "not_found" {
			t.Errorf("third facility %s %s: %d %s", c[0], c[1], rec.Code, rec.Body)
		}
	}
	if m := decode(t, e.handler("GET", "/api/v1/pharmacy/prescriptions", e.third, "")); len(m["data"].([]any)) != 0 {
		t.Errorf("third facility queue: %v", m)
	}
	// The pharmacy cannot use the clinic's endpoints, and the doctor cannot use the pharmacy's.
	if rec := e.handler("GET", "/api/v1/prescriptions/"+id, e.apt, ""); rec.Code != 403 {
		t.Errorf("pharmacist on /prescriptions: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/prescriptions", e.apt, ""); rec.Code != 403 {
		t.Errorf("pharmacist lists /prescriptions: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/pharmacy/prescriptions", e.doc, ""); rec.Code != 403 {
		t.Errorf("doctor on the pharmacy queue: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/pharmacy/prescriptions/"+id, "", ""); rec.Code != 401 {
		t.Errorf("anonymous: %d", rec.Code)
	}
}

func TestPharmacyActionsOverHTTP(t *testing.T) {
	e := newPharmacyEnv(t)
	id := e.send(t)
	base := "/api/v1/pharmacy/prescriptions/" + id

	// verify works without a body.
	rec := e.handler("POST", base+"/verify", e.apt, "")
	m := decode(t, rec)
	if rec.Code != 200 || m["status"] != "preparing" || m["verified_by_name"] != "apt. Wulan" || m["verified_at"] != "2026-12-02T03:14:00Z" || m["id"] != id {
		t.Fatalf("verify: %d %v", rec.Code, m)
	}
	if rec := e.handler("POST", base+"/verify", e.apt, `{"note":"again"}`); rec.Code != 409 {
		t.Errorf("verify twice: %d", rec.Code)
	} else if code, d := errOf(t, rec); code != "invalid_transition" || d["status"] != "preparing" {
		t.Errorf("verify twice: %s %v", code, d)
	}
	if rec := e.handler("POST", base+"/verify", e.apt, `{"bogus":1}`); rec.Code != 400 {
		t.Errorf("unknown field: %d", rec.Code)
	}
	rec = e.handler("POST", base+"/ready", e.apt, `{"note":"Ready at counter 2"}`)
	if m := decode(t, rec); rec.Code != 200 || m["status"] != "ready_for_pickup" || m["ready_at"] == nil {
		t.Fatalf("ready: %d %v", rec.Code, m)
	}

	// collect: the id check, the collector, then idempotent on a double tap.
	collect := func(body string, key string) (code int, m map[string]any, replayed string) {
		var rec = e.handler("POST", base+"/collect", e.apt, body, "Idempotency-Key", key)
		return rec.Code, decode(t, rec), rec.Header().Get("Idempotent-Replayed")
	}
	if code, m, _ := collect(`{"collected_by":"other","collector_name":"Pak Budi (uncle)","id_checked":false}`, "k0"); code != 422 || m["error"].(map[string]any)["code"] != "id_not_checked" {
		t.Errorf("id not checked: %d %v", code, m)
	}
	if code, m, _ := collect(`{"collected_by":"other","id_checked":true}`, "k1"); code != 422 || m["error"].(map[string]any)["details"].(map[string]any)["collector_name"] != "Write who is collecting." {
		t.Errorf("collector: %d %v", code, m)
	}
	body := `{"collected_by":"other","collector_name":"Pak Budi (uncle)","id_checked":true}`
	code, m1, _ := collect(body, "k2")
	if code != 200 || m1["status"] != "collected" || m1["collected_by_name"] != "Pak Budi (uncle)" || m1["collected_at"] == nil {
		t.Fatalf("collect: %d %v", code, m1)
	}
	code, m2, replayed := collect(body, "k2")
	if code != 200 || replayed != "true" || fmt.Sprint(m1) != fmt.Sprint(m2) {
		t.Errorf("replay: %d %v %q", code, m2, replayed)
	}
	if len(e.dispense.Calls) != 1 {
		t.Errorf("a double tap dispensed %d times", len(e.dispense.Calls))
	}

	// The prescriber's detail shows the hand-off.
	d := decode(t, e.handler("GET", "/api/v1/prescriptions/"+id, e.doc, ""))
	if d["status"] != "collected" || d["verified_by_name"] != "apt. Wulan" || d["ready_at"] == nil || d["pharmacy_note"] != "Ready at counter 2" || d["collected_by"] != "Pak Budi (uncle)" || d["return_reason"] != nil {
		t.Errorf("prescriber detail: %v", d)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions/"+id+"/void", e.doc, `{"reason":"oops"}`); rec.Code != 409 {
		t.Errorf("void collected: %d", rec.Code)
	}
}

func TestPharmacistRequiredOverHTTP(t *testing.T) {
	e := newPharmacyEnv(t)
	id := e.send(t)
	e.settings.Required[pharmaID] = true
	rec := e.handler("POST", "/api/v1/pharmacy/prescriptions/"+id+"/verify", e.adm, "")
	if code, _ := errOf(t, rec); rec.Code != 403 || code != "pharmacist_required" {
		t.Errorf("admin verify: %d %s", rec.Code, rec.Body)
	}
	if rec := e.handler("GET", "/api/v1/pharmacy/prescriptions", e.adm, ""); rec.Code != 200 {
		t.Errorf("admin reads: %d", rec.Code)
	}
	e.settings.Required[pharmaID] = false
	if rec := e.handler("POST", "/api/v1/pharmacy/prescriptions/"+id+"/verify", e.adm, ""); rec.Code != 200 {
		t.Errorf("admin verifies when allowed: %d %s", rec.Code, rec.Body)
	}
}

func TestReturnAndResendOverHTTP(t *testing.T) {
	e := newPharmacyEnv(t)
	id := e.send(t)
	base := "/api/v1/pharmacy/prescriptions/" + id
	rec := e.handler("POST", base+"/return", e.apt, `{"reason":"no"}`)
	if code, d := errOf(t, rec); rec.Code != 422 || code != "invalid_request" || d["reason"] != "Tell the doctor why, in a few words." {
		t.Errorf("short reason: %d %s", rec.Code, rec.Body)
	}
	rec = e.handler("POST", base+"/return", e.apt, `{"reason":"Dose of ambroxol too high for 11.8 kg","note":"Please call the pharmacy"}`)
	if m := decode(t, rec); rec.Code != 200 || m["status"] != "returned_to_doctor" || m["return_reason"] != "Dose of ambroxol too high for 11.8 kg" {
		t.Fatalf("return: %d %s", rec.Code, rec.Body)
	}
	if len(e.notifier.ReturnedNotices) != 1 {
		t.Errorf("the doctor was not told: %v", e.notifier.ReturnedNotices)
	}
	d := decode(t, e.handler("GET", "/api/v1/prescriptions/"+id, e.doc, ""))
	if d["status"] != "returned_to_doctor" || d["return_reason"] != "Dose of ambroxol too high for 11.8 kg" || d["pharmacy_note"] != "Please call the pharmacy" {
		t.Errorf("doctor sees: %v", d)
	}
	// The doctor corrects it, then resends.
	fixed := strings.Replace(createBody, `"visit_id": "`+visKen+`",`, "", 1)
	var in map[string]any
	_ = json.Unmarshal([]byte(fixed), &in)
	in["items"] = in["items"].([]any)[:1]
	b, _ := json.Marshal(in)
	if rec := e.handler("PUT", "/api/v1/prescriptions/"+id, e.doc, string(b)); rec.Code != 200 {
		t.Fatalf("edit returned: %d %s", rec.Code, rec.Body)
	}
	resend := `{"destination":{"kind":"pharmacy","pharmacy_id":"` + pharmaID + `"}}`
	if rec := e.handler("POST", "/api/v1/prescriptions/"+id+"/resend", e.third, resend); rec.Code != 403 && rec.Code != 404 {
		t.Errorf("other facility resend: %d", rec.Code)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions/"+id+"/resend", e.doc, `{"destination":{"kind":"pharmacy","pharmacy_id":"f0000000-0000-4000-8000-0000000000ff"}}`); rec.Code != 422 {
		t.Errorf("unknown pharmacy: %d", rec.Code)
	} else if code, _ := errOf(t, rec); code != "pharmacy_not_found" {
		t.Errorf("code: %s", code)
	}
	e.safety.Issues = nil
	rec = e.handler("POST", "/api/v1/prescriptions/"+id+"/resend", e.doc, resend)
	m := decode(t, rec)
	if rec.Code != 200 || m["status"] != "sent_to_pharmacy" || m["return_reason"] != nil || len(m["status_history"].([]any)) != 3 || m["number"] == nil {
		t.Fatalf("resend: %d %s", rec.Code, rec.Body)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions/"+id+"/resend", e.doc, resend); rec.Code != 409 {
		t.Errorf("resend twice: %d", rec.Code)
	} else if code, _ := errOf(t, rec); code != "invalid_transition" {
		t.Errorf("code: %s", code)
	}
	if rec := e.handler("GET", "/api/v1/pharmacy/prescriptions", e.apt, ""); len(decode(t, rec)["data"].([]any)) != 1 {
		t.Errorf("the pharmacy sees it again: %s", rec.Body)
	}
}
