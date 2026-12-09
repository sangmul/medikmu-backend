package appointmentshttp_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

const (
	facA   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	patKen = "c0000000-0000-4000-8000-00000000000c"
	patBob = "c0000000-0000-4000-8000-0000000000bb"
)

// 2026-12-01 10:00 WIB.
var clock = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

type env struct {
	srv       http.Handler
	authStore *authtest.MemStore
	auth      *authservice.Service
	store     *appointmentstest.MemStore
	sched     *appointmentstest.Schedule
	audit     *audit.Memory
	svc       *service.Service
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
	st, sc, au := appointmentstest.NewMemStore(), appointmentstest.NewSchedule(), &audit.Memory{}
	st.AddFacility(facA, "Asia/Jakarta")
	st.AddFacility(facB, "Asia/Jakarta")
	st.AddPatient(facA, domain.PatientRef{ID: patKen, FullName: "Kenzo Pratama", MRN: "RM-000014", BirthDate: time.Date(2021, 3, 9, 0, 0, 0, 0, time.UTC), Sex: "M"})
	st.AddPatient(facB, domain.PatientRef{ID: patBob, FullName: "Bob", MRN: "RM-000001", BirthDate: time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC), Sex: "M"})
	svc := service.New(st, au, service.WithSchedule(sc), service.WithClock(func() time.Time { return clock }))
	h := appointmentshttp.New(svc, auth.VerifyAccessToken, appointmentshttp.WithIdempotency(idempotency.NewMemory()))
	rh := appointmentshttp.NewRequests(svc, auth.VerifyAccessToken)
	return &env{srv: httpx.NewRouter(config.Config{}, h.Mount, rh.Mount), authStore: as, auth: auth, store: st, sched: sc, audit: au, svc: svc}
}

// login registers a user who is a member of facility with role (a doctor of the store when role is doctor) and returns
// their id and a token scoped to the facility.
func (e *env) login(t *testing.T, email, facility, role, name string) (id, token string) {
	t.Helper()
	pair, err := e.auth.Register(t.Context(), authservice.RegisterInput{Email: email, Password: "correct-horse", FullName: name})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := e.auth.VerifyAccessToken(pair.AccessToken)
	e.authStore.AddMembership(p.UserID, facility, role)
	e.store.AddUser(p.UserID, name)
	if role == "doctor" {
		e.store.AddDoctor(facility, p.UserID, name)
	}
	pair, err = e.auth.SwitchFacility(t.Context(), p.UserID, pair.RefreshToken, facility)
	if err != nil {
		t.Fatal(err)
	}
	return p.UserID, pair.AccessToken
}

func (e *env) do(method, path, token, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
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
	code, _ = er["code"].(string)
	details, _ = er["details"].(map[string]any)
	return code, details
}

func body(doctor, patient, startsAt string, minutes int) string {
	b, _ := json.Marshal(map[string]any{"doctor_id": doctor, "patient_id": patient, "starts_at": startsAt, "minutes": minutes,
		"kind": "inperson", "visit_type": "inperson", "reason": "Check-up", "note": "Bring the vaccine card", "reminder_requested": true})
	return string(b)
}

const day2 = "2026-12-02T"

func TestCreateShapeAndErrors(t *testing.T) {
	e := newEnv(t)
	docID, _ := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")

	rec := e.do("POST", "/api/v1/appointments", front, body(docID, patKen, day2+"03:00:00Z", 30))
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	m := decode(t, rec)
	a := m["appointment"].(map[string]any)
	id := a["id"].(string)
	if rec.Header().Get("Location") != "/api/v1/appointments/"+id || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers: %v", rec.Header())
	}
	if w, ok := m["warnings"].([]any); !ok || len(w) != 0 {
		t.Fatalf("warnings must be an empty array: %v", m["warnings"])
	}
	checks := map[string]any{
		"status": "booked", "kind": "inperson", "visit_type": "inperson", "source": "staff", "minutes": float64(30),
		"starts_at": "2026-12-02T03:00:00Z", "ends_at": "2026-12-02T03:30:00Z", "date": "2026-12-02", "time": "10:00",
		"reason": "Check-up", "note": "Bring the vaccine card", "reminder_requested": true, "room": "R1",
	}
	for k, want := range checks {
		if a[k] != want {
			t.Errorf("%s = %v, want %v", k, a[k], want)
		}
	}
	if a["requested_patient"] != nil || a["checked_in_at"] != nil {
		t.Errorf("nulls: %v %v", a["requested_patient"], a["checked_in_at"])
	}
	p := a["patient"].(map[string]any)
	if p["full_name"] != "Kenzo Pratama" || p["mrn"] != "RM-000014" || p["birth_date"] != "2021-03-09" || p["sex"] != "M" {
		t.Errorf("patient: %v", p)
	}
	if d := a["doctor"].(map[string]any); d["id"] != docID || d["full_name"] != "dr. Anindya" {
		t.Errorf("doctor: %v", d)
	}
	if c, _ := a["booking_code"].(string); !strings.HasPrefix(c, "AP-") {
		t.Errorf("booking code: %v", a["booking_code"])
	}

	// 409 slot_taken carries ids and the time, no names.
	rec = e.do("POST", "/api/v1/appointments", front, body(docID, patKen, day2+"03:15:00Z", 30))
	code, det := errOf(t, rec)
	if rec.Code != 409 || code != "slot_taken" || det["conflict_appointment_id"] != id || det["conflict_time"] != "10:00" {
		t.Fatalf("slot taken: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "Kenzo") {
		t.Fatal("patient name leaked in the conflict error")
	}
	// 422 field errors.
	rec = e.do("POST", "/api/v1/appointments", front, `{"doctor_id":"`+docID+`","starts_at":"2026-11-30T03:00:00Z","minutes":5}`)
	code, det = errOf(t, rec)
	if rec.Code != 422 || code != "invalid_request" || det["patient_id"] != "required" || det["starts_at"] != "must not be in the past" || det["minutes"] != "must be between 10 and 240" {
		t.Fatalf("validation: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("POST", "/api/v1/appointments", front, `{"doctor_id":"`+docID+`","patient_id":"`+patKen+`","starts_at":"tomorrow","minutes":30}`)
	if _, det := errOf(t, rec); rec.Code != 422 || det["starts_at"] == nil {
		t.Fatalf("bad timestamp: %d %s", rec.Code, rec.Body)
	}
	if rec = e.do("POST", "/api/v1/appointments", front, `{"nope":1}`); rec.Code != 400 {
		t.Fatalf("unknown field: %d", rec.Code)
	}
	// 422 doctor_on_leave.
	e.sched.AddLeave(facA, docID, "2026-12-07", "2026-12-26", "annual")
	rec = e.do("POST", "/api/v1/appointments", front, body(docID, patKen, "2026-12-07T03:00:00Z", 30))
	code, det = errOf(t, rec)
	if rec.Code != 422 || code != "doctor_on_leave" || det["leave_until"] != "2026-12-26" || det["leave_type"] != "annual" {
		t.Fatalf("leave: %d %s", rec.Code, rec.Body)
	}
	// 404 for a patient of another facility; 401 without a token.
	rec = e.do("POST", "/api/v1/appointments", front, body(docID, patBob, day2+"06:00:00Z", 30))
	if code, _ := errOf(t, rec); rec.Code != 404 || code != "not_found" {
		t.Fatalf("foreign patient: %d %s", rec.Code, rec.Body)
	}
	if rec = e.do("POST", "/api/v1/appointments", "", "{}"); rec.Code != 401 {
		t.Fatalf("no token: %d", rec.Code)
	}
	// Warnings: outside working hours still creates.
	e.sched.Within = func(time.Time, int) bool { return false }
	rec = e.do("POST", "/api/v1/appointments", front, body(docID, patKen, day2+"12:00:00Z", 30))
	if w, _ := decode(t, rec)["warnings"].([]any); rec.Code != 201 || len(w) != 1 || w[0] != "outside_working_hours" {
		t.Fatalf("outside hours: %d %s", rec.Code, rec.Body)
	}
}

func TestIdempotentCreate(t *testing.T) {
	e := newEnv(t)
	docID, _ := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")
	_, other := e.login(t, "andi@a.test", facA, "nurse", "Andi")
	b := body(docID, patKen, day2+"03:00:00Z", 30)

	first := e.do("POST", "/api/v1/appointments", front, b, "Idempotency-Key", "retry-1")
	retry := e.do("POST", "/api/v1/appointments", front, b, "Idempotency-Key", "retry-1")
	if first.Code != 201 || retry.Code != 201 || retry.Body.String() != first.Body.String() ||
		retry.Header().Get("Idempotent-Replayed") != "true" || retry.Header().Get("Location") != first.Header().Get("Location") {
		t.Fatalf("retry: %d %s vs %d %s", retry.Code, retry.Body, first.Code, first.Body)
	}
	list := decode(t, e.do("GET", "/api/v1/appointments?from=2026-12-01&to=2026-12-31", front, ""))
	if n := len(list["data"].([]any)); n != 1 {
		t.Fatalf("a retry must not create a second appointment: %d", n)
	}
	// Same key, other body: 422 idempotency_conflict; nothing created.
	rec := e.do("POST", "/api/v1/appointments", front, body(docID, patKen, day2+"04:00:00Z", 30), "Idempotency-Key", "retry-1")
	if code, _ := errOf(t, rec); rec.Code != 422 || code != "idempotency_conflict" {
		t.Fatalf("conflict: %d %s", rec.Code, rec.Body)
	}
	// Another user with the same key is independent (and here hits the taken slot, a real 409).
	rec = e.do("POST", "/api/v1/appointments", other, b, "Idempotency-Key", "retry-1")
	if code, _ := errOf(t, rec); rec.Code != 409 || code != "slot_taken" {
		t.Fatalf("other user: %d %s", rec.Code, rec.Body)
	}
	// A failed attempt does not burn the key: retry the same key after fixing the cause.
	bad := e.do("POST", "/api/v1/appointments", front, body(docID, patKen, day2+"03:10:00Z", 30), "Idempotency-Key", "k2")
	if bad.Code != 409 {
		t.Fatalf("setup: %d", bad.Code)
	}
	good := e.do("POST", "/api/v1/appointments", front, body(docID, patKen, day2+"05:00:00Z", 30), "Idempotency-Key", "k2")
	if good.Code != 201 {
		t.Fatalf("same key after a failure: %d %s", good.Code, good.Body)
	}
}

func TestRolesAndDoctorScope(t *testing.T) {
	e := newEnv(t)
	docA, doc := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	docA2, doc2 := e.login(t, "tiara@a.test", facA, "doctor", "dr. Tiara")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")
	_, nurse := e.login(t, "andi@a.test", facA, "nurse", "Andi")
	_, admin := e.login(t, "adm@a.test", facA, "admin", "Admin")
	_, pharm := e.login(t, "apt@a.test", facA, "pharmacist", "Apoteker")
	_, adminB := e.login(t, "adm@b.test", facB, "admin", "Admin B")

	mk := func(token, doctor, t0 string) string {
		rec := e.do("POST", "/api/v1/appointments", token, body(doctor, patKen, day2+t0, 30))
		if rec.Code != 201 {
			t.Fatalf("create %s: %d %s", t0, rec.Code, rec.Body)
		}
		return decode(t, rec)["appointment"].(map[string]any)["id"].(string)
	}
	mine := mk(front, docA, "02:00:00Z")
	theirs := mk(nurse, docA2, "02:00:00Z")
	mk(admin, docA, "03:00:00Z")

	if rec := e.do("POST", "/api/v1/appointments", pharm, body(docA, patKen, day2+"08:00:00Z", 30)); rec.Code != 403 {
		t.Errorf("pharmacist create: %d", rec.Code)
	}
	if rec := e.do("GET", "/api/v1/appointments?from=2026-12-01&to=2026-12-31", pharm, ""); rec.Code != 403 {
		t.Errorf("pharmacist list: %d", rec.Code)
	}
	// A doctor may omit doctor_id, may not book for a colleague.
	rec := e.do("POST", "/api/v1/appointments", doc, `{"patient_id":"`+patKen+`","starts_at":"2026-12-02T08:00:00Z","minutes":30}`)
	if rec.Code != 201 || decode(t, rec)["appointment"].(map[string]any)["doctor"].(map[string]any)["id"] != docA {
		t.Errorf("doctor default: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("POST", "/api/v1/appointments", doc, body(docA2, patKen, day2+"09:00:00Z", 30)); rec.Code != 403 {
		t.Errorf("doctor for colleague: %d", rec.Code)
	}

	count := func(token, query string) int {
		rec := e.do("GET", "/api/v1/appointments?from=2026-12-01&to=2026-12-31"+query, token, "")
		if rec.Code != 200 {
			t.Fatalf("list: %d %s", rec.Code, rec.Body)
		}
		return len(decode(t, rec)["data"].([]any))
	}
	if n := count(doc, ""); n != 3 {
		t.Errorf("doctor sees own: %d", n)
	}
	if n := count(doc, "&doctor_id="+docA2); n != 0 {
		t.Errorf("doctor asking for colleague must get an empty page: %d", n)
	}
	if rec := e.do("GET", "/api/v1/appointments?from=2026-12-01&to=2026-12-31&doctor_id="+docA2, doc, ""); rec.Code != 200 {
		t.Errorf("not 403: %d", rec.Code)
	}
	for name, token := range map[string]string{"nurse": nurse, "staff": front, "admin": admin} {
		if n := count(token, ""); n != 4 {
			t.Errorf("%s sees everything: %d", name, n)
		}
		if n := count(token, "&doctor_id="+docA2); n != 1 {
			t.Errorf("%s filter by doctor: %d", name, n)
		}
	}
	if n := count(adminB, ""); n != 0 {
		t.Errorf("other facility: %d", n)
	}
	// Doctor: colleague's visit is 404 for get, patch and delete; own is fine.
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/v1/appointments/" + theirs}, {"PATCH", "/api/v1/appointments/" + theirs}, {"DELETE", "/api/v1/appointments/" + theirs},
	} {
		rec := e.do(c.method, c.path, doc, `{"note":"x"}`)
		if code, _ := errOf(t, rec); rec.Code != 404 || code != "not_found" {
			t.Errorf("%s colleague: %d %s", c.method, rec.Code, rec.Body)
		}
	}
	if rec := e.do("GET", "/api/v1/appointments/"+mine, doc, ""); rec.Code != 200 {
		t.Errorf("own get: %d", rec.Code)
	}
	if rec := e.do("GET", "/api/v1/appointments/"+mine, adminB, ""); rec.Code != 404 {
		t.Errorf("other facility get: %d", rec.Code)
	}
	if rec := e.do("GET", "/api/v1/appointments/not-a-uuid", admin, ""); rec.Code != 404 {
		t.Errorf("malformed id: %d", rec.Code)
	}
	_ = doc2
}

func TestListCountsValidationAndPaging(t *testing.T) {
	e := newEnv(t)
	docID, _ := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")
	for i := 0; i < 5; i++ {
		rec := e.do("POST", "/api/v1/appointments", front, body(docID, patKen, time.Date(2026, 12, 2, 1+i, 0, 0, 0, time.UTC).Format(time.RFC3339), 30))
		if rec.Code != 201 {
			t.Fatal(rec.Body)
		}
	}
	rec := e.do("GET", "/api/v1/appointments?from=2026-12-01&to=2027-01-13", front, "")
	if code, det := errOf(t, rec); rec.Code != 422 || code != "invalid_request" || det["to"] != "range must be 42 days or less" {
		t.Fatalf("range: %d %s", rec.Code, rec.Body)
	}
	for name, q := range map[string]string{"no dates": "", "bad status": "?from=2026-12-01&to=2026-12-02&status=in-room", "bad limit": "?from=2026-12-01&to=2026-12-02&limit=x",
		"limit 0 means default but 501 is too many": "?from=2026-12-01&to=2026-12-02&limit=501", "bad cursor": "?from=2026-12-01&to=2026-12-02&cursor=zzz"} {
		if rec := e.do("GET", "/api/v1/appointments"+q, front, ""); rec.Code != 422 {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	// Paging: 5 rows, 2 per page.
	var ids []string
	cursor := ""
	for i := 0; i < 5; i++ {
		rec := e.do("GET", "/api/v1/appointments?from=2026-12-02&to=2026-12-02&limit=2"+cursor, front, "")
		m := decode(t, rec)
		for _, r := range m["data"].([]any) {
			ids = append(ids, r.(map[string]any)["id"].(string))
		}
		next, _ := m["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = "&cursor=" + next
	}
	if len(ids) != 5 {
		t.Fatalf("paged %d: %v", len(ids), ids)
	}
	if m := decode(t, e.do("GET", "/api/v1/appointments?from=2026-12-02&to=2026-12-02", front, "")); m["next_cursor"] != nil {
		t.Fatalf("next_cursor must be null on the last page: %v", m["next_cursor"])
	}
	rec = e.do("GET", "/api/v1/appointments/counts?from=2026-12-01&to=2026-12-31", front, "")
	if rec.Code != 200 || rec.Body.String() != `{"data":[{"date":"2026-12-02","count":5}]}`+"\n" {
		t.Fatalf("counts: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("GET", "/api/v1/appointments/counts?from=2026-12-01&to=2027-03-05", front, "")
	if code, _ := errOf(t, rec); rec.Code != 422 || code != "invalid_request" {
		t.Fatalf("counts range: %d %s", rec.Code, rec.Body)
	}
}

func TestMoveCancelAndDetail(t *testing.T) {
	e := newEnv(t)
	docA, _ := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	docA2, _ := e.login(t, "tiara@a.test", facA, "doctor", "dr. Tiara")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")

	rec := e.do("POST", "/api/v1/appointments", front, body(docA, patKen, day2+"03:00:00Z", 30))
	id := decode(t, rec)["appointment"].(map[string]any)["id"].(string)
	other := decode(t, e.do("POST", "/api/v1/appointments", front, body(docA2, patKen, "2026-12-03T07:00:00Z", 30)))["appointment"].(map[string]any)["id"].(string)

	// Move to the other doctor's busy time: 409; to a free time: 200 with the new doctor.
	rec = e.do("PATCH", "/api/v1/appointments/"+id, front, `{"doctor_id":"`+docA2+`","starts_at":"2026-12-03T07:10:00Z"}`)
	if code, det := errOf(t, rec); rec.Code != 409 || code != "slot_taken" || det["conflict_appointment_id"] != other || det["conflict_time"] != "14:00" {
		t.Fatalf("move into clash: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("PATCH", "/api/v1/appointments/"+id, front, `{"doctor_id":"`+docA2+`","starts_at":"2026-12-03T08:00:00Z","note":"Moved because of leave"}`)
	m := decode(t, rec)
	a, _ := m["appointment"].(map[string]any)
	if rec.Code != 200 || a["doctor"].(map[string]any)["full_name"] != "dr. Tiara" || a["starts_at"] != "2026-12-03T08:00:00Z" || a["note"] != "Moved because of leave" || a["status"] != "booked" {
		t.Fatalf("move: %d %s", rec.Code, rec.Body)
	}
	if w, ok := m["warnings"].([]any); !ok || len(w) != 0 {
		t.Fatalf("warnings: %v", m["warnings"])
	}
	// Leave and past targets.
	e.sched.AddLeave(facA, docA2, "2026-12-10", "2026-12-12", "sick")
	rec = e.do("PATCH", "/api/v1/appointments/"+id, front, `{"starts_at":"2026-12-10T03:00:00Z"}`)
	if code, det := errOf(t, rec); rec.Code != 422 || code != "doctor_on_leave" || det["leave_until"] != "2026-12-12" {
		t.Fatalf("leave: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("PATCH", "/api/v1/appointments/"+id, front, `{"starts_at":"2026-11-30T03:00:00Z"}`)
	if _, det := errOf(t, rec); rec.Code != 422 || det["starts_at"] != "must not be in the past" {
		t.Fatalf("past: %d %s", rec.Code, rec.Body)
	}
	if rec = e.do("PATCH", "/api/v1/appointments/"+id, front, `{"minutes":"x"}`); rec.Code != 400 {
		t.Fatalf("bad body: %d", rec.Code)
	}
	if rec = e.do("PATCH", "/api/v1/appointments/00000000-0000-4000-8000-000000000000", front, `{"note":"x"}`); rec.Code != 404 {
		t.Fatalf("missing: %d", rec.Code)
	}

	// A visit that is waiting cannot move (409 not_movable) but can still be annotated.
	e.store.SetStatus(id, "waiting", nil)
	rec = e.do("PATCH", "/api/v1/appointments/"+id, front, `{"starts_at":"2026-12-04T03:00:00Z"}`)
	if code, _ := errOf(t, rec); rec.Code != 409 || code != "not_movable" {
		t.Fatalf("not movable: %d %s", rec.Code, rec.Body)
	}
	if rec = e.do("PATCH", "/api/v1/appointments/"+id, front, `{"reason":"Fever"}`); rec.Code != 200 {
		t.Fatalf("annotate: %d %s", rec.Code, rec.Body)
	}

	// Detail with events; cancel; cancel again; cancel one in the room.
	d := decode(t, e.do("GET", "/api/v1/appointments/"+id, front, ""))
	ev := d["events"].([]any)
	if d["id"] != id || len(ev) != 1 || ev[0].(map[string]any)["status"] != "booked" || ev[0].(map[string]any)["actor"] == nil {
		t.Fatalf("detail: %v", d)
	}
	rec = e.do("DELETE", "/api/v1/appointments/"+other+"?reason=patient%20called", front, "")
	if rec.Code != 204 || rec.Body.Len() != 0 {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	if rec = e.do("DELETE", "/api/v1/appointments/"+other, front, ""); rec.Code != 204 {
		t.Fatalf("cancel again: %d", rec.Code)
	}
	d = decode(t, e.do("GET", "/api/v1/appointments/"+other, front, ""))
	if d["status"] != "cancelled" || len(d["events"].([]any)) != 2 {
		t.Fatalf("after cancel: %v", d)
	}
	e.store.SetStatus(id, "in_room", nil)
	rec = e.do("DELETE", "/api/v1/appointments/"+id, front, "")
	if code, _ := errOf(t, rec); rec.Code != 409 || code != "not_cancellable" {
		t.Fatalf("in room: %d %s", rec.Code, rec.Body)
	}
	if rec = e.do("DELETE", "/api/v1/appointments/"+other+"?reason="+strings.Repeat("x", 201), front, ""); rec.Code != 422 {
		t.Fatalf("long reason: %d", rec.Code)
	}
	// Audit rows exist for the lifecycle, without names.
	have := map[string]bool{}
	for _, a := range e.audit.Actions() {
		have[a] = true
	}
	for _, want := range []string{"appointment.create", "appointment.move", "appointment.update", "appointment.cancel", "appointment.read"} {
		if !have[want] {
			t.Errorf("no %s audit row (%v)", want, e.audit.Actions())
		}
	}
}
