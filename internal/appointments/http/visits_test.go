package appointmentshttp_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/appointmentstest"
	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentshttp "github.com/sangmul/medikmu-backend/internal/appointments/http"
	"github.com/sangmul/medikmu-backend/internal/appointments/service"
	"github.com/sangmul/medikmu-backend/internal/auth/authtest"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

// newVisitEnv is newEnv with the visits handler mounted as well (the same service, as in cmd/api).
func newVisitEnv(t *testing.T) *env {
	t.Helper()
	as := authtest.NewMemStore()
	auth, err := authservice.New(as, authservice.Config{
		JWTSecret: []byte("test-secret-test-secret-test-secret-123"), AccessTTL: time.Hour, RefreshTTL: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	st, sc, au := appointmentstest.NewMemStore(), appointmentstest.NewSchedule(), &audit.Memory{}
	st.AddFacility(facA, "Asia/Jakarta")
	st.AddFacility(facB, "Asia/Jakarta")
	st.AddPatient(facA, domain.PatientRef{ID: patKen, FullName: "Kenzo Pratama", MRN: "RM-000014", BirthDate: time.Date(2021, 3, 9, 0, 0, 0, 0, time.UTC),
		Sex: "M", Allergies: []string{"Penicillin"}})
	st.AddPatient(facB, domain.PatientRef{ID: patBob, FullName: "Bob", MRN: "RM-000001", BirthDate: time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC), Sex: "M"})
	svc := service.New(st, au, service.WithSchedule(sc), service.WithClock(func() time.Time { return clock }))
	h := appointmentshttp.New(svc, auth.VerifyAccessToken, appointmentshttp.WithIdempotency(idempotency.NewMemory()))
	v := appointmentshttp.NewVisits(svc, auth.VerifyAccessToken)
	return &env{srv: httpx.NewRouter(config.Config{}, h.Mount, v.Mount), authStore: as, auth: auth, store: st, sched: sc, audit: au}
}

const today = "2026-12-01T"

func TestVisitFlowEndToEnd(t *testing.T) {
	e := newVisitEnv(t)
	docID, doc := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya Prameswari, Sp.A")
	_, doc2 := e.login(t, "dok2@a.test", facA, "doctor", "dr. Tiara")
	_, nurse := e.login(t, "dewi@a.test", facA, "nurse", "Dewi")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")
	_, admin := e.login(t, "adm@a.test", facA, "admin", "Admin")

	rec := e.do("POST", "/api/v1/appointments", front, body(docID, patKen, today+"09:30:00Z", 30)) // 16:30 WIB, still ahead
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	id := decode(t, rec)["appointment"].(map[string]any)["id"].(string)
	p := "/api/v1/visits/" + id

	// Booked: the queue shows it with "Vitals needed" data, allergies and no wait.
	rec = e.do("GET", "/api/v1/visits", nurse, "")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("list: %d %v", rec.Code, rec.Header())
	}
	v := decode(t, rec)["data"].([]any)[0].(map[string]any)
	pat := v["patient"].(map[string]any)
	if v["id"] != id || v["status"] != "booked" || v["time"] != "16:30" || v["wait_minutes"] != nil || v["checked_in_at"] != nil || v["call_count"] != float64(0) ||
		pat["mrn"] != "RM-000014" || pat["allergies"].([]any)[0] != "Penicillin" || v["reason"] != "Check-up" {
		t.Fatalf("visit: %v", v)
	}
	if vit := v["vitals"].(map[string]any); vit["recorded"] != false {
		t.Fatalf("vitals: %v", vit)
	}
	if labs := v["labs"].(map[string]any); labs["pending"] != float64(0) || labs["total"] != float64(0) {
		t.Fatalf("labs: %v", labs)
	}
	for _, k := range []string{"diagnosis", "note", "notes"} {
		if _, ok := v[k]; ok {
			t.Errorf("queue must not carry %s", k)
		}
	}

	// Calling before check-in is a 409 with from/to details; the front desk cannot call at all.
	rec = e.do("POST", p+"/call", doc, `{}`)
	if code, det := errOf(t, rec); rec.Code != 409 || code != "invalid_transition" || det["from"] != "booked" || det["to"] != "in_room" {
		t.Fatalf("call before check-in: %d %s", rec.Code, rec.Body)
	}
	if rec = e.do("POST", p+"/call", front, `{}`); rec.Code != 403 {
		t.Fatalf("front desk call: %d", rec.Code)
	}

	// Check-in with an empty body works, a second one is 409.
	rec = e.do("POST", p+"/check-in", front, "")
	st := decode(t, rec)
	if rec.Code != 200 || st["status"] != "waiting" || st["checked_in_at"] != "2026-12-01T03:00:00Z" || st["called_at"] != nil {
		t.Fatalf("check-in: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("POST", p+"/check-in", nurse, `{}`)
	if code, det := errOf(t, rec); rec.Code != 409 || code != "invalid_transition" || det["from"] != "waiting" || det["to"] != "waiting" {
		t.Fatalf("second check-in: %d %s", rec.Code, rec.Body)
	}

	// Board before any call.
	rec = e.do("GET", "/api/v1/queue/board", front, "")
	b := decode(t, rec)
	if rec.Code != 200 || b["date"] != "2026-12-01" || b["now_calling"] != nil || len(b["waiting"].([]any)) != 1 || len(b["in_room"].([]any)) != 0 {
		t.Fatalf("board: %d %s", rec.Code, rec.Body)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}

	// Another doctor cannot call (403); the nurse and the own doctor can.
	if rec = e.do("POST", p+"/call", doc2, `{}`); rec.Code != 403 {
		t.Fatalf("colleague call: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("POST", p+"/call", nurse, `{}`)
	c := decode(t, rec)
	an, _ := c["announcement"].(map[string]any)
	if rec.Code != 200 || c["status"] != "in_room" || c["call_count"] != float64(1) || c["call_seq"] != float64(1) || c["called_at"] != "2026-12-01T03:00:00Z" ||
		an["speech"] != "Pasien atas nama Kenzo Pratama, silakan masuk ke ruang praktik, dr. Anindya." ||
		an["screen"] != "Silakan masuk ke ruang praktik, dr. Anindya" || an["short_name"] != "Kenzo P." || an["repeat"] != float64(2) {
		t.Fatalf("call: %d %s", rec.Code, rec.Body)
	}

	// The board changes (new ETag) and never carries a full name, MRN, reason or birth date.
	rec = e.do("GET", "/api/v1/queue/board", front, "")
	raw := rec.Body.String()
	for _, secret := range []string{"Kenzo Pratama", "Pratama", "RM-000014", "Check-up", "2021", "Penicillin", "mrn", "reason", "full_name", "birth"} {
		if strings.Contains(raw, secret) {
			t.Errorf("board leaks %q: %s", secret, raw)
		}
	}
	nc := decode(t, rec)["now_calling"].(map[string]any)
	if nc["short_name"] != "Kenzo P." || nc["call_seq"] != float64(1) || nc["id"] != id || nc["doctor_name"] != "dr. Anindya" || nc["repeat"] != float64(2) ||
		nc["speech"] == "" || nc["screen"] == "" || nc["called_at"] != "2026-12-01T03:00:00Z" {
		t.Fatalf("now_calling: %v", nc)
	}
	if rec.Header().Get("ETag") == etag {
		t.Fatal("ETag must change when the board changes")
	}

	// Complete: nurse 403, own doctor 200 with completed_at, a second time 409.
	if rec = e.do("POST", p+"/complete", nurse, ""); rec.Code != 403 {
		t.Fatalf("nurse complete: %d", rec.Code)
	}
	if rec = e.do("POST", p+"/complete", doc2, ""); rec.Code != 403 {
		t.Fatalf("colleague complete: %d", rec.Code)
	}
	rec = e.do("POST", p+"/complete", doc, "")
	if st = decode(t, rec); rec.Code != 200 || st["status"] != "done" || st["completed_at"] != "2026-12-01T03:00:00Z" || st["call_count"] != float64(1) {
		t.Fatalf("complete: %d %s", rec.Code, rec.Body)
	}
	if rec = e.do("POST", p+"/complete", admin, ""); rec.Code != 409 {
		t.Fatalf("complete twice: %d", rec.Code)
	}
	if rec = e.do("POST", p+"/back-from-lab", nurse, ""); rec.Code != 409 {
		t.Fatalf("back from lab from done: %d", rec.Code)
	}
	for _, want := range []string{"visit.check_in", "visit.call", "visit.complete", "visit.list"} {
		found := false
		for _, a := range e.audit.Actions() {
			found = found || a == want
		}
		if !found {
			t.Errorf("no %s audit row in %v", want, e.audit.Actions())
		}
	}
}

func TestBoardETagAndNotModified(t *testing.T) {
	e := newVisitEnv(t)
	docID, doc := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")
	rec := e.do("POST", "/api/v1/appointments", front, body(docID, patKen, today+"09:30:00Z", 30))
	id := decode(t, rec)["appointment"].(map[string]any)["id"].(string)
	e.do("POST", "/api/v1/visits/"+id+"/check-in", front, "")

	first := e.do("GET", "/api/v1/queue/board", front, "")
	etag := first.Header().Get("ETag")
	if first.Code != 200 || etag == "" || !strings.HasPrefix(etag, `"`) || !strings.Contains(first.Header().Get("Cache-Control"), "no-cache") {
		t.Fatalf("first: %d %v", first.Code, first.Header())
	}
	for _, inm := range []string{etag, "W/" + etag, `"other", ` + etag, "*"} {
		rec = e.do("GET", "/api/v1/queue/board", front, "", "If-None-Match", inm)
		if rec.Code != 304 || rec.Body.Len() != 0 || rec.Header().Get("ETag") != etag {
			t.Errorf("If-None-Match %q: %d body %q", inm, rec.Code, rec.Body)
		}
	}
	if rec = e.do("GET", "/api/v1/queue/board", front, "", "If-None-Match", `"stale"`); rec.Code != 200 || rec.Body.String() != first.Body.String() {
		t.Errorf("stale tag: %d", rec.Code)
	}
	// Same data, same ETag; any change (a call) gives a new one and a 200 for the old tag.
	if again := e.do("GET", "/api/v1/queue/board", front, ""); again.Header().Get("ETag") != etag {
		t.Error("ETag must be stable while nothing changes")
	}
	e.do("POST", "/api/v1/visits/"+id+"/call", doc, "")
	rec = e.do("GET", "/api/v1/queue/board", front, "", "If-None-Match", etag)
	if rec.Code != 200 || rec.Header().Get("ETag") == etag {
		t.Fatalf("after a call: %d", rec.Code)
	}
	// Call again: only call_seq moves, which is enough for a new ETag.
	etag2 := rec.Header().Get("ETag")
	e.do("POST", "/api/v1/visits/"+id+"/call", doc, "")
	if rec = e.do("GET", "/api/v1/queue/board", front, "", "If-None-Match", etag2); rec.Code != 200 {
		t.Fatalf("after call again: %d", rec.Code)
	}
	// 401 without a token, no 304 for strangers.
	if rec = e.do("GET", "/api/v1/queue/board", "", "", "If-None-Match", etag); rec.Code != 401 {
		t.Fatalf("anonymous: %d", rec.Code)
	}
}

func TestStatusEndpoint(t *testing.T) {
	e := newVisitEnv(t)
	docID, doc := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	_, doc2 := e.login(t, "dok2@a.test", facA, "doctor", "dr. Tiara")
	_, nurse := e.login(t, "dewi@a.test", facA, "nurse", "Dewi")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")
	rec := e.do("POST", "/api/v1/appointments", front, body(docID, patKen, today+"09:30:00Z", 30))
	id := decode(t, rec)["appointment"].(map[string]any)["id"].(string)
	p := "/api/v1/appointments/" + id + "/status"

	if rec = e.do("POST", p, nurse, `{"status":"no_show"}`); rec.Code != 403 {
		t.Fatalf("nurse: %d", rec.Code)
	}
	if rec = e.do("POST", p, doc2, `{"status":"no_show"}`); rec.Code != 404 {
		t.Fatalf("colleague: %d", rec.Code)
	}
	if rec = e.do("POST", p, front, `{"status":"flying"}`); rec.Code != 422 {
		t.Fatalf("unknown status: %d", rec.Code)
	} else if code, det := errOf(t, rec); code != "invalid_request" || det["status"] == nil {
		t.Fatalf("details: %s", rec.Body)
	}
	if rec = e.do("POST", p, front, `{"status":"done"}`); rec.Code != 409 {
		t.Fatalf("booked -> done: %d", rec.Code)
	} else if code, det := errOf(t, rec); code != "invalid_transition" || det["from"] != "booked" || det["to"] != "done" {
		t.Fatalf("details: %s", rec.Body)
	}
	if rec = e.do("POST", p, front, `{}`); rec.Code != 422 {
		t.Fatalf("missing status: %d", rec.Code)
	}
	rec = e.do("POST", p, doc, `{"status":"no_show","reason":"Did not arrive by 11:00"}`)
	a := decode(t, rec)
	if rec.Code != 200 || a["status"] != "no_show" || a["id"] != id || a["doctor"] == nil {
		t.Fatalf("no_show: %d %s", rec.Code, rec.Body)
	}
	if rec = e.do("POST", p, front, `{"status":"booked"}`); rec.Code != 409 {
		t.Fatalf("terminal: %d", rec.Code)
	}
}

func TestCheckInPatientRequiredAndWindow(t *testing.T) {
	e := newVisitEnv(t)
	docID, _ := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")
	// A booking made by the patient app has no patient yet.
	_, err := e.store.Create(t.Context(), domain.Appointment{FacilityID: facA, Doctor: domain.Person{ID: docID}, StartsAt: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC),
		Minutes: 30, Kind: "inperson", VisitType: "inperson", Source: "booking",
		RequestedPatient: &domain.RequestedPatient{FullName: "Salsabila Nur", BirthDate: "2024-07-14", Sex: "F"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	rec := e.do("GET", "/api/v1/visits", front, "")
	id := decode(t, rec)["data"].([]any)[0].(map[string]any)["id"].(string)
	if rec = e.do("POST", "/api/v1/visits/"+id+"/check-in", front, `{}`); rec.Code != 422 {
		t.Fatalf("no patient: %d %s", rec.Code, rec.Body)
	} else if code, _ := errOf(t, rec); code != "patient_required" {
		t.Fatalf("code: %s", rec.Body)
	}
	if rec = e.do("POST", "/api/v1/visits/"+id+"/check-in", front, fmt.Sprintf(`{"patient_id":"%s"}`, patBob)); rec.Code != 404 {
		t.Fatalf("patient of facility B: %d %s", rec.Code, rec.Body)
	}
	if rec = e.do("POST", "/api/v1/visits/"+id+"/check-in", front, `{"patient_id":"x","extra":1}`); rec.Code != 400 {
		t.Fatalf("unknown field: %d", rec.Code)
	}
	if rec = e.do("POST", "/api/v1/visits/"+id+"/check-in", front, fmt.Sprintf(`{"patient_id":"%s"}`, patKen)); rec.Code != 200 {
		t.Fatalf("link: %d %s", rec.Code, rec.Body)
	}
	// Check-in more than a day away from the appointment day.
	far := e.do("POST", "/api/v1/appointments", front, body(docID, patKen, "2026-12-05T03:00:00Z", 30))
	fid := decode(t, far)["appointment"].(map[string]any)["id"].(string)
	rec = e.do("POST", "/api/v1/visits/"+fid+"/check-in", front, "")
	if code, det := errOf(t, rec); rec.Code != 422 || code != "invalid_request" || det["date"] != "appointment is not today" {
		t.Fatalf("far: %d %s", rec.Code, rec.Body)
	}
}

func TestCallSettingsEndpoints(t *testing.T) {
	e := newVisitEnv(t)
	_, admin := e.login(t, "adm@a.test", facA, "admin", "Admin")
	_, nurse := e.login(t, "dewi@a.test", facA, "nurse", "Dewi")
	_, adminB := e.login(t, "adm@b.test", facB, "admin", "Admin B")

	rec := e.do("GET", "/api/v1/queue/call-settings", nurse, "")
	got := decode(t, rec)
	if rec.Code != 200 || got["speech_template"] != domain.DefaultSpeechTemplate || got["screen_template"] != domain.DefaultScreenTemplate ||
		got["room"] != "ruang praktik" || got["repeat"] != float64(2) {
		t.Fatalf("defaults: %d %s", rec.Code, rec.Body)
	}
	put := `{"speech_template":"Pasien {nama}, ke {ruang}","screen_template":"{ruang}","room":"ruang 3","repeat":3}`
	if rec = e.do("PUT", "/api/v1/queue/call-settings", nurse, put); rec.Code != 403 {
		t.Fatalf("nurse put: %d", rec.Code)
	}
	if rec = e.do("PUT", "/api/v1/queue/call-settings", admin, put); rec.Code != 200 || decode(t, rec)["room"] != "ruang 3" {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	if got = decode(t, e.do("GET", "/api/v1/queue/call-settings", nurse, "")); got["repeat"] != float64(3) {
		t.Fatalf("saved: %v", got)
	}
	if got = decode(t, e.do("GET", "/api/v1/queue/call-settings", adminB, "")); got["repeat"] != float64(2) {
		t.Fatalf("facility B must keep the defaults: %v", got)
	}
	bad := `{"speech_template":"Pasien {pasien}","screen_template":"x","room":"r","repeat":9}`
	rec = e.do("PUT", "/api/v1/queue/call-settings", admin, bad)
	code, det := errOf(t, rec)
	if rec.Code != 422 || code != "invalid_request" || det["speech_template"] != "unknown variable {pasien}; allowed: {nama}, {dokter}, {ruang}" || det["repeat"] != "must be 1 to 5" {
		t.Fatalf("validation: %d %s", rec.Code, rec.Body)
	}
	if rec = e.do("PUT", "/api/v1/queue/call-settings", admin, `{"nope":1}`); rec.Code != 400 {
		t.Fatalf("unknown field: %d", rec.Code)
	}
}

func TestVisitEndpointsFacilityIsolationAndAuth(t *testing.T) {
	e := newVisitEnv(t)
	docID, _ := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")
	_, adminB := e.login(t, "adm@b.test", facB, "admin", "Admin B")
	rec := e.do("POST", "/api/v1/appointments", front, body(docID, patKen, today+"09:30:00Z", 30))
	id := decode(t, rec)["appointment"].(map[string]any)["id"].(string)
	e.do("POST", "/api/v1/visits/"+id+"/check-in", front, "")

	for _, c := range []struct{ method, path, body string }{
		{"POST", "/api/v1/visits/" + id + "/check-in", ""},
		{"POST", "/api/v1/visits/" + id + "/call", "{}"},
		{"POST", "/api/v1/visits/" + id + "/back-from-lab", ""},
		{"POST", "/api/v1/visits/" + id + "/complete", ""},
		{"POST", "/api/v1/appointments/" + id + "/status", `{"status":"cancelled"}`},
	} {
		if rec := e.do(c.method, c.path, adminB, c.body); rec.Code != 404 {
			t.Errorf("%s %s from facility B: %d", c.method, c.path, rec.Code)
		}
		if rec := e.do(c.method, c.path, "", c.body); rec.Code != 401 {
			t.Errorf("%s %s anonymous: %d", c.method, c.path, rec.Code)
		}
	}
	if d := decode(t, e.do("GET", "/api/v1/visits", adminB, ""))["data"].([]any); len(d) != 0 {
		t.Errorf("facility B sees visits: %v", d)
	}
	b := decode(t, e.do("GET", "/api/v1/queue/board", adminB, ""))
	if len(b["waiting"].([]any)) != 0 || b["now_calling"] != nil {
		t.Errorf("facility B sees A's board: %v", b)
	}
	if rec := e.do("GET", "/api/v1/visits?limit=x", front, ""); rec.Code != 422 {
		t.Errorf("limit: %d", rec.Code)
	}
	if rec := e.do("GET", "/api/v1/visits?date=soon", front, ""); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("date: %d", rec.Code)
	}
	// A is untouched.
	if d := decode(t, e.do("GET", "/api/v1/visits", front, ""))["data"].([]any); len(d) != 1 || d[0].(map[string]any)["status"] != "waiting" {
		t.Errorf("facility A: %v", d)
	}
}
