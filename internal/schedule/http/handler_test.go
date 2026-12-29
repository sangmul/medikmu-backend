package schedulehttp_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/authtest"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/schedule/domain"
	schedulehttp "github.com/sangmul/medikmu-backend/internal/schedule/http"
	"github.com/sangmul/medikmu-backend/internal/schedule/scheduletest"
	"github.com/sangmul/medikmu-backend/internal/schedule/service"
)

const (
	facA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

// 2026-12-01 10:00 WIB.
var clock = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

type env struct {
	srv       http.Handler
	authStore *authtest.MemStore
	auth      *authservice.Service
	store     *scheduletest.MemStore
	appts     *scheduletest.Appointments
	audit     *audit.Memory
}

func newEnv(t *testing.T) *env {
	t.Helper()
	as := authtest.NewMemStore()
	auth, err := authservice.New(as, authservice.Config{
		JWTSecret: []byte("test-secret-test-secret-test-secret-123"),
		AccessTTL: time.Hour, RefreshTTL: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	st, ap, au := scheduletest.NewMemStore(), scheduletest.NewAppointments(), &audit.Memory{}
	svc := service.New(st, au, service.WithAppointments(ap), service.WithClock(func() time.Time { return clock }))
	h := schedulehttp.New(svc, auth.VerifyAccessToken)
	return &env{srv: httpx.NewRouter(config.Config{}, h.Mount), authStore: as, auth: auth, store: st, appts: ap, audit: au}
}

// login registers a user who is a member of facility with role (a doctor of its schedule store when role is doctor)
// and returns their id and a token scoped to the facility.
func (e *env) login(t *testing.T, email, facility, role string) (id, token string) {
	t.Helper()
	pair, err := e.auth.Register(t.Context(), authservice.RegisterInput{Email: email, Password: "correct-horse", FullName: "Staf"})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := e.auth.VerifyAccessToken(pair.AccessToken)
	e.authStore.AddMembership(p.UserID, facility, role)
	if role == "doctor" {
		e.store.AddDoctor(facility, p.UserID, "Asia/Jakarta", 30, false)
	}
	pair, err = e.auth.SwitchFacility(t.Context(), p.UserID, pair.RefreshToken, facility)
	if err != nil {
		t.Fatal(err)
	}
	return p.UserID, pair.AccessToken
}

func (e *env) do(method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if rec.Body.Len() == 0 {
		return nil
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return m
}

func errOf(t *testing.T, rec *httptest.ResponseRecorder) (code string, details map[string]any) {
	t.Helper()
	er, _ := decode(t, rec)["error"].(map[string]any)
	if er == nil {
		t.Fatalf("no error envelope: %s", rec.Body)
	}
	d, _ := er["details"].(map[string]any)
	return er["code"].(string), d
}

const weekBody = `{"hours":[
 {"weekday":1,"start_time":"08:00","end_time":"12:00","room":"Ruang praktik 1"},
 {"weekday":1,"start_time":"13:00","end_time":"15:00","room":"Ruang praktik 1"},
 {"weekday":3,"start_time":"08:00","end_time":"10:00"}]}`

func TestHoursEndpoints(t *testing.T) {
	e := newEnv(t)
	_, admin := e.login(t, "admin@a.test", facA, "admin")
	docID, doc := e.login(t, "anindya@a.test", facA, "doctor")
	otherDoc, _ := e.login(t, "tiara@a.test", facA, "doctor")
	_, nurse := e.login(t, "nurse@a.test", facA, "nurse")
	_, staff := e.login(t, "staff@a.test", facA, "staff")
	_, pharm := e.login(t, "pharm@a.test", facA, "pharmacist")
	_, adminB := e.login(t, "x@b.test", facB, "admin")
	path := "/api/v1/doctors/" + docID + "/hours"

	if rec := e.do("GET", path, "", ""); rec.Code != 401 {
		t.Fatalf("no token: %d", rec.Code)
	}
	if rec := e.do("GET", path, pharm, ""); rec.Code != 403 {
		t.Fatalf("pharmacist read: %d", rec.Code)
	}
	// Empty week to start with; the timezone is the facility's.
	rec := e.do("GET", path, nurse, "")
	if body := decode(t, rec); rec.Code != 200 || body["timezone"] != "Asia/Jakarta" || len(body["hours"].([]any)) != 0 {
		t.Fatalf("empty: %d %s", rec.Code, rec.Body)
	}

	// Writes: nurse, staff, a colleague doctor are forbidden; the doctor themself and admin may.
	for name, tok := range map[string]string{"nurse": nurse, "staff": staff} {
		if rec := e.do("PUT", path, tok, weekBody); rec.Code != 403 {
			t.Fatalf("%s write: %d", name, rec.Code)
		}
	}
	_, colleague := e.login(t, "colleague@a.test", facA, "doctor")
	if rec := e.do("PUT", path, colleague, weekBody); rec.Code != 403 {
		t.Fatalf("colleague write: %d", rec.Code)
	}
	rec = e.do("PUT", path, doc, weekBody)
	body := decode(t, rec)
	if rec.Code != 200 || body["affected_appointments_count"] != float64(0) || len(body["hours"].([]any)) != 3 {
		t.Fatalf("self write: %d %s", rec.Code, rec.Body)
	}
	first := body["hours"].([]any)[0].(map[string]any)
	if first["weekday"] != float64(1) || first["start_time"] != "08:00" || first["end_time"] != "12:00" || first["room"] != "Ruang praktik 1" {
		t.Fatalf("first range: %v", first)
	}
	if third := body["hours"].([]any)[2].(map[string]any); third["room"] != nil {
		t.Fatalf("room must be null when unset: %v", third)
	}
	if rec := e.do("PUT", "/api/v1/doctors/"+otherDoc+"/hours", admin, weekBody); rec.Code != 200 {
		t.Fatalf("admin write: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("GET", path, staff, "")
	if body := decode(t, rec); rec.Code != 200 || len(body["hours"].([]any)) != 3 || body["affected_appointments_count"] != nil {
		t.Fatalf("read back: %d %s", rec.Code, rec.Body)
	}

	// Validation details are keyed by index.
	rec = e.do("PUT", path, admin, `{"hours":[
		{"weekday":1,"start_time":"08:00","end_time":"12:00"},
		{"weekday":1,"start_time":"11:00","end_time":"13:00"},
		{"weekday":2,"start_time":"10:00","end_time":"09:00"},
		{"weekday":3,"start_time":"8am","end_time":"09:00"}]}`)
	code, d := errOf(t, rec)
	if rec.Code != 422 || code != "invalid_request" || d["hours[1]"] == nil || d["hours[2].end_time"] == nil || d["hours[3].start_time"] == nil {
		t.Fatalf("validation: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("PUT", path, admin, `{"hours":`); rec.Code != 400 {
		t.Fatalf("malformed: %d", rec.Code)
	}
	// The failed writes did not change the stored week.
	if rec := e.do("GET", path, admin, ""); len(decode(t, rec)["hours"].([]any)) != 3 {
		t.Fatalf("week changed by a rejected write: %s", rec.Body)
	}

	// Facility isolation.
	if rec := e.do("GET", path, adminB, ""); rec.Code != 404 {
		t.Fatalf("B reads A: %d", rec.Code)
	}
	if rec := e.do("PUT", path, adminB, weekBody); rec.Code != 404 {
		t.Fatalf("B writes A: %d", rec.Code)
	}
	if rec := e.do("GET", "/api/v1/doctors/nope/hours", admin, ""); rec.Code != 404 {
		t.Fatalf("bad id: %d", rec.Code)
	}
	if acts := e.audit.Actions(); len(acts) != 2 || acts[0] != "doctor.hours.update" {
		t.Fatalf("audit: %v", acts)
	}
}

func TestLeaveEndpoints(t *testing.T) {
	e := newEnv(t)
	_, admin := e.login(t, "admin@a.test", facA, "admin")
	docID, doc := e.login(t, "anindya@a.test", facA, "doctor")
	_, colleague := e.login(t, "colleague@a.test", facA, "doctor")
	_, nurse := e.login(t, "nurse@a.test", facA, "nurse")
	_, adminB := e.login(t, "x@b.test", facB, "admin")
	wib := time.FixedZone("WIB", 7*3600)
	e.appts.Add(facA, docID, domain.Visit{ID: "a1e7c3b9-2d48-4f06-8b35-7c9e1a4d6f02", StartsAt: time.Date(2026, 12, 24, 9, 30, 0, 0, wib),
		Minutes: 30, PatientName: "Kenzo Pratama", Reason: "Vaccination", Status: "booked"})
	path := "/api/v1/doctors/" + docID + "/leaves"
	body := `{"from_date":"2026-12-24","to_date":"2026-12-26","type":"annual","note":"Family trip"}`

	if rec := e.do("POST", path, nurse, body); rec.Code != 403 {
		t.Fatalf("nurse create: %d", rec.Code)
	}
	if rec := e.do("POST", path, colleague, body); rec.Code != 403 {
		t.Fatalf("colleague create: %d", rec.Code)
	}
	if rec := e.do("POST", path, adminB, body); rec.Code != 404 {
		t.Fatalf("B create: %d", rec.Code)
	}
	rec := e.do("POST", path, doc, body)
	res := decode(t, rec)
	leave, _ := res["leave"].(map[string]any)
	if rec.Code != 201 || leave["doctor_id"] != docID || leave["from_date"] != "2026-12-24" || leave["type"] != "annual" ||
		leave["note"] != "Family trip" || leave["created_at"] != "2026-12-01T03:00:00Z" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	aff := res["affected_appointments"].([]any)
	if len(aff) != 1 || aff[0].(map[string]any)["time"] != "09:30" || aff[0].(map[string]any)["date"] != "2026-12-24" ||
		aff[0].(map[string]any)["patient_name"] != "Kenzo Pratama" || aff[0].(map[string]any)["status"] != "booked" {
		t.Fatalf("affected: %s", rec.Body)
	}
	id := leave["id"].(string)

	// Overlap: 409 leave_overlap with the clashing period.
	rec = e.do("POST", path, admin, `{"from_date":"2026-12-20","to_date":"2026-12-24","type":"sick"}`)
	code, d := errOf(t, rec)
	if rec.Code != 409 || code != "leave_overlap" || d["overlaps_from"] != "2026-12-24" || d["overlaps_to"] != "2026-12-26" {
		t.Fatalf("overlap: %d %s", rec.Code, rec.Body)
	}
	// Validation.
	rec = e.do("POST", path, admin, `{"from_date":"2026-12-10","to_date":"2026-12-09","type":"sick"}`)
	if code, d := errOf(t, rec); rec.Code != 422 || code != "invalid_request" || d["to_date"] == nil {
		t.Fatalf("to before from: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("POST", path, admin, `{"from_date":"2026-11-01","to_date":"2026-11-02","type":"sick"}`)
	if _, d := errOf(t, rec); rec.Code != 422 || d["to_date"] == nil {
		t.Fatalf("over: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("POST", path, admin, `{"from_date":`); rec.Code != 400 {
		t.Fatalf("malformed: %d", rec.Code)
	}

	// List: read roles; the default window hides nothing here.
	rec = e.do("GET", path, nurse, "")
	data := decode(t, rec)["data"].([]any)
	if rec.Code != 200 || len(data) != 1 || data[0].(map[string]any)["id"] != id {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("GET", path+"?from=2026-12-27", nurse, ""); len(decode(t, rec)["data"].([]any)) != 0 {
		t.Fatalf("from filter: %s", rec.Body)
	}
	if rec := e.do("GET", path+"?include_past=maybe", nurse, ""); rec.Code != 400 {
		t.Fatalf("include_past: %d", rec.Code)
	}
	if rec := e.do("GET", path+"?from=junk", nurse, ""); rec.Code != 422 {
		t.Fatalf("from junk: %d", rec.Code)
	}
	if rec := e.do("GET", path, adminB, ""); rec.Code != 404 {
		t.Fatalf("B list: %d", rec.Code)
	}

	// Delete: only the owner or admin, within the facility.
	del := "/api/v1/leaves/" + id
	for name, tok := range map[string]string{"nurse": nurse, "colleague": colleague} {
		if rec := e.do("DELETE", del, tok, ""); rec.Code != 403 {
			t.Fatalf("%s delete: %d", name, rec.Code)
		}
	}
	if rec := e.do("DELETE", del, adminB, ""); rec.Code != 404 {
		t.Fatalf("B delete: %d", rec.Code)
	}
	if rec := e.do("DELETE", del, doc, ""); rec.Code != 204 || rec.Body.Len() != 0 {
		t.Fatalf("owner delete: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("DELETE", del, admin, ""); rec.Code != 404 {
		t.Fatalf("second delete: %d", rec.Code)
	}
	if acts := e.audit.Actions(); len(acts) != 2 || acts[0] != "doctor.leave.create" || acts[1] != "doctor.leave.delete" {
		t.Fatalf("audit: %v", acts)
	}
	// No patient data in the audit metadata.
	for _, en := range e.audit.Entries {
		for k, v := range en.Metadata {
			if s, ok := v.(string); ok && strings.Contains(s, "Kenzo") {
				t.Fatalf("PII in audit metadata %s", k)
			}
		}
	}
}

func TestAvailabilityAndSlotsEndpoints(t *testing.T) {
	e := newEnv(t)
	_, admin := e.login(t, "admin@a.test", facA, "admin")
	docID, _ := e.login(t, "anindya@a.test", facA, "doctor")
	_, staff := e.login(t, "staff@a.test", facA, "staff")
	_, adminB := e.login(t, "x@b.test", facB, "admin")
	wib := time.FixedZone("WIB", 7*3600)
	base := "/api/v1/doctors/" + docID

	if rec := e.do("PUT", base+"/hours", admin, `{"hours":[{"weekday":3,"start_time":"08:00","end_time":"10:00","room":"R2"}]}`); rec.Code != 200 {
		t.Fatalf("hours: %d", rec.Code)
	}
	e.appts.Add(facA, docID, domain.Visit{ID: "v", StartsAt: time.Date(2026, 12, 2, 8, 30, 0, 0, wib), Minutes: 30, Status: "booked"})
	if rec := e.do("POST", base+"/leaves", admin, `{"from_date":"2026-12-09","to_date":"2026-12-10","type":"annual"}`); rec.Code != 201 {
		t.Fatalf("leave: %d", rec.Code)
	}

	rec := e.do("GET", base+"/slots?date=2026-12-02", staff, "")
	s := decode(t, rec)
	slots := s["slots"].([]any)
	if rec.Code != 200 || s["date"] != "2026-12-02" || s["timezone"] != "Asia/Jakarta" || s["doctor_id"] != docID || s["working"] != true ||
		s["leave"] != nil || s["slot_minutes"] != float64(30) || s["minutes"] != float64(30) || len(slots) != 4 {
		t.Fatalf("slots: %d %s", rec.Code, rec.Body)
	}
	first, second := slots[0].(map[string]any), slots[1].(map[string]any)
	if first["time"] != "08:00" || first["starts_at"] != "2026-12-02T01:00:00Z" || first["available"] != true || first["reason"] != nil {
		t.Fatalf("08:00: %v", first)
	}
	if second["available"] != false || second["reason"] != "booked" {
		t.Fatalf("08:30: %v", second)
	}
	if h := s["hours"].([]any)[0].(map[string]any); h["start_time"] != "08:00" || h["room"] != "R2" {
		t.Fatalf("hours: %v", h)
	}
	if rec := e.do("GET", base+"/slots?date=2026-12-02&minutes=60", staff, ""); len(decode(t, rec)["slots"].([]any)) != 3 {
		t.Fatalf("60 minutes: %s", rec.Body)
	}
	// Leave day.
	s = decode(t, e.do("GET", base+"/slots?date=2026-12-09", staff, ""))
	if lv, _ := s["leave"].(map[string]any); s["working"] != false || lv["type"] != "annual" || lv["to_date"] != "2026-12-10" || len(s["slots"].([]any)) != 0 {
		t.Fatalf("leave day: %v", s)
	}
	// Errors.
	rec = e.do("GET", base+"/slots", staff, "")
	if code, d := errOf(t, rec); rec.Code != 422 || code != "invalid_request" || d["date"] == nil {
		t.Fatalf("missing date: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("GET", base+"/slots?date=2026-12-02&minutes=abc", staff, ""); rec.Code != 422 {
		t.Fatalf("minutes abc: %d", rec.Code)
	}
	if rec := e.do("GET", base+"/slots?date=2026-12-02", adminB, ""); rec.Code != 404 {
		t.Fatalf("B slots: %d", rec.Code)
	}
	if rec := e.do("GET", base+"/slots?date=2026-12-02", "", ""); rec.Code != 401 {
		t.Fatalf("no token: %d", rec.Code)
	}

	// Availability.
	rec = e.do("GET", base+"/availability?from=2026-12-01&to=2026-12-10", staff, "")
	a := decode(t, rec)
	days := a["days"].([]any)
	if rec.Code != 200 || a["timezone"] != "Asia/Jakarta" || a["doctor_id"] != docID || len(days) != 10 {
		t.Fatalf("availability: %d %s", rec.Code, rec.Body)
	}
	wed := days[1].(map[string]any)
	if wed["date"] != "2026-12-02" || wed["working"] != true || wed["free_slots"] != float64(3) || wed["booked_slots"] != float64(1) ||
		wed["leave"] != nil || wed["hours"].([]any)[0].(map[string]any)["end_time"] != "10:00" {
		t.Fatalf("2026-12-02: %v", wed)
	}
	if thu := days[2].(map[string]any); thu["working"] != false || len(thu["hours"].([]any)) != 0 {
		t.Fatalf("thursday: %v", thu)
	}
	if lv := days[8].(map[string]any)["leave"].(map[string]any); lv["to_date"] != "2026-12-10" || lv["type"] != "annual" || lv["id"] == "" {
		t.Fatalf("leave day: %v", days[8])
	}
	rec = e.do("GET", base+"/availability?from=2026-12-01&to=2027-03-01", staff, "")
	if code, d := errOf(t, rec); rec.Code != 422 || code != "invalid_request" || d["to"] == nil {
		t.Fatalf("range: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("GET", base+"/availability?from=2026-12-01&to=2026-12-02", adminB, ""); rec.Code != 404 {
		t.Fatalf("B availability: %d", rec.Code)
	}
}
