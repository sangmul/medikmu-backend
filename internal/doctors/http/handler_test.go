package doctorshttp_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/authtest"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/doctors/doctorstest"
	doctorshttp "github.com/sangmul/medikmu-backend/internal/doctors/http"
	"github.com/sangmul/medikmu-backend/internal/doctors/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

const (
	facA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

type env struct {
	srv       http.Handler
	authStore *authtest.MemStore
	auth      *authservice.Service
	doctors   *doctorstest.MemStore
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
	ds, au := doctorstest.NewMemStore(), &audit.Memory{}
	h := doctorshttp.New(service.New(ds, au), auth.VerifyAccessToken)
	return &env{srv: httpx.NewRouter(config.Config{}, h.Mount), authStore: as, auth: auth, doctors: ds, audit: au}
}

// login registers a user, makes them a member of facility with role (also in the doctors directory when the
// role is doctor) and returns their id and an access token scoped to the facility.
func (e *env) login(t *testing.T, email, facility, role string) (id, token string) {
	t.Helper()
	pair, err := e.auth.Register(t.Context(), authservice.RegisterInput{Email: email, Password: "correct-horse", FullName: "Staf"})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := e.auth.VerifyAccessToken(pair.AccessToken)
	e.authStore.AddMembership(p.UserID, facility, role)
	e.doctors.AddMember(facility, p.UserID, role, "dr. "+email, email, time.Date(2026, 1, 12, 3, 10, 0, 0, time.UTC))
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
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return m
}

const body = `{"phone":"+6281211223344","specialty":"pediatrics","title":"Pediatrician","bio":"Child health.",
 "str_number":"3174012345678901","str_expiry":"2029-05-30","sip_number":"503/0881/SIP-D/2024","sip_expiry":"2029-05-30",
 "slot_minutes":30,"fee_in_person_idr":150000,"fee_video_idr":120000,"bookable":true,"listed_publicly":false}`

func TestListAndProfileFlow(t *testing.T) {
	e := newEnv(t)
	adminID, admin := e.login(t, "admin@a.test", facA, "admin")
	docID, doc := e.login(t, "anindya@a.test", facA, "doctor")
	_, nurse := e.login(t, "nurse@a.test", facA, "nurse")
	_, pharm := e.login(t, "pharm@a.test", facA, "pharmacist")
	_, other := e.login(t, "x@b.test", facB, "admin")
	_ = adminID

	// Unauthenticated, pharmacist.
	if rec := e.do("GET", "/api/v1/doctors", "", ""); rec.Code != 401 {
		t.Fatalf("no token: %d", rec.Code)
	}
	if rec := e.do("GET", "/api/v1/doctors", pharm, ""); rec.Code != 403 {
		t.Fatalf("pharmacist: %d", rec.Code)
	}

	// Directory: defaults, no licence fields.
	rec := e.do("GET", "/api/v1/doctors", nurse, "")
	if rec.Code != 200 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	list := decode(t, rec)
	data := list["data"].([]any)
	if len(data) != 1 || list["next_cursor"] != nil {
		t.Fatalf("list body: %s", rec.Body)
	}
	row := data[0].(map[string]any)
	if row["user_id"] != docID || row["specialty"] != "general_practice" || row["slot_minutes"] != float64(30) || row["bookable"] != false {
		t.Fatalf("defaults: %v", row)
	}
	if _, leaked := row["str_number"]; leaked {
		t.Fatal("licence numbers must not be in the list")
	}
	if rec := e.do("GET", "/api/v1/doctors?specialty=wizardry", nurse, ""); rec.Code != 422 ||
		decode(t, rec)["error"].(map[string]any)["code"] != "invalid_request" {
		t.Fatalf("unknown specialty: %d %s", rec.Code, rec.Body)
	}
	for _, q := range []string{"limit=0", "limit=101", "bookable=maybe", "cursor=!!"} {
		if rec := e.do("GET", "/api/v1/doctors?"+q, nurse, ""); rec.Code != 400 {
			t.Fatalf("%s: %d", q, rec.Code)
		}
	}

	// Profile: defaults before the first save, then edit by the doctor themself.
	path := "/api/v1/doctors/" + docID + "/profile"
	rec = e.do("GET", path, nurse, "")
	if p := decode(t, rec); rec.Code != 200 || p["updated_at"] != nil || p["str_expiry"] != nil || p["email"] != "anindya@a.test" {
		t.Fatalf("default profile: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("PUT", path, nurse, body); rec.Code != 403 {
		t.Fatalf("nurse edit: %d", rec.Code)
	}
	rec = e.do("PUT", path, doc, body)
	if rec.Code != 200 {
		t.Fatalf("self edit: %d %s", rec.Code, rec.Body)
	}
	p := decode(t, rec)
	if p["str_number"] != "3174012345678901" || p["str_expiry"] != "2029-05-30" || p["fee_in_person_idr"] != float64(150000) ||
		p["bookable"] != true || p["updated_at"] == nil || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("saved profile: %s", rec.Body)
	}
	if len(e.audit.Entries) != 1 || e.audit.Entries[0].Action != "doctor.profile.update" {
		t.Fatalf("audit: %+v", e.audit.Entries)
	}

	// Admin edits; validation errors are 422 with details.
	rec = e.do("PUT", path, admin, strings.Replace(body, `"slot_minutes":30`, `"slot_minutes":25`, 1))
	er := decode(t, rec)["error"].(map[string]any)
	if rec.Code != 422 || er["code"] != "invalid_request" || er["details"].(map[string]any)["slot_minutes"] == nil {
		t.Fatalf("invalid slot: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("PUT", path, admin, `{"specialty":`); rec.Code != 400 {
		t.Fatalf("malformed: %d", rec.Code)
	}

	// Filters see the saved profile.
	if rec := e.do("GET", "/api/v1/doctors?bookable=true&specialty=pediatrics&q=anin", admin, ""); len(decode(t, rec)["data"].([]any)) != 1 {
		t.Fatalf("filtered list: %s", rec.Body)
	}

	// Facility B: 404 for A's doctor, and a malformed id.
	if rec := e.do("GET", path, other, ""); rec.Code != 404 || decode(t, rec)["error"].(map[string]any)["code"] != "not_found" {
		t.Fatalf("B reads A: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("PUT", path, other, body); rec.Code != 404 {
		t.Fatalf("B edits A: %d", rec.Code)
	}
	if rec := e.do("GET", "/api/v1/doctors/nope/profile", admin, ""); rec.Code != 404 {
		t.Fatalf("bad id: %d", rec.Code)
	}
}

func TestPaginationCursor(t *testing.T) {
	e := newEnv(t)
	_, admin := e.login(t, "admin@a.test", facA, "admin")
	for _, n := range []string{"b", "c", "a"} {
		e.login(t, n+"@a.test", facA, "doctor")
	}
	rec := e.do("GET", "/api/v1/doctors?limit=2", admin, "")
	page := decode(t, rec)
	cur, _ := page["next_cursor"].(string)
	if len(page["data"].([]any)) != 2 || cur == "" {
		t.Fatalf("page 1: %s", rec.Body)
	}
	rec = e.do("GET", "/api/v1/doctors?limit=2&cursor="+cur, admin, "")
	page = decode(t, rec)
	if rec.Code != 200 || len(page["data"].([]any)) != 1 || page["next_cursor"] != nil {
		t.Fatalf("page 2: %d %s", rec.Code, rec.Body)
	}
}
