package notificationshttp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/notifications/domain"
	notificationshttp "github.com/sangmul/medikmu-backend/internal/notifications/http"
	"github.com/sangmul/medikmu-backend/internal/notifications/notifytest"
	"github.com/sangmul/medikmu-backend/internal/notifications/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

const (
	alice = "a0000000-0000-4000-8000-000000000001"
	bob   = "a0000000-0000-4000-8000-000000000002"
	fac   = "b0000000-0000-4000-8000-000000000001"
	child = "c0000000-0000-4000-8000-000000000001"
)

type env struct {
	srv   http.Handler
	svc   *service.Service
	store *notifytest.MemStore
}

type family struct{}

func (family) CheckMember(_ context.Context, userID, id string) error {
	if userID == alice && id == child {
		return nil
	}
	return domain.ErrFamilyMemberNotFound
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st := notifytest.NewMemStore()
	svc := service.New(st, service.WithFamily(family{}), service.WithBackoff())
	st.SetMember(alice, fac, true)
	verify := func(tok string) (authctx.Principal, error) {
		switch tok {
		case "alice":
			return authctx.Principal{UserID: alice}, nil
		case "bob":
			return authctx.Principal{UserID: bob}, nil
		case "alice-staff":
			return authctx.Principal{UserID: alice, FacilityID: fac, Role: "doctor"}, nil
		}
		return authctx.Principal{}, errors.New("bad token")
	}
	return &env{srv: httpx.NewRouter(config.Config{}, notificationshttp.New(svc, verify).Mount), svc: svc, store: st}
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

func code(rec *httptest.ResponseRecorder) string {
	var b struct{ Error struct{ Code string } }
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	return b.Error.Code
}

func (e *env) notify(t *testing.T, ev domain.Event) {
	t.Helper()
	if err := e.svc.Notify(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
}

func TestListShapesFollowContext(t *testing.T) {
	e := newEnv(t)
	e.notify(t, domain.Event{UserID: alice, FacilityID: fac, Kind: domain.KindAppointmentRequest, Data: map[string]any{"count": 3, "resource_id": "x"}})
	e.notify(t, domain.Event{UserID: alice, Kind: domain.KindLab, FamilyMemberID: child, TargetType: "lab_result", TargetID: "r1"})

	rec := e.do("GET", "/api/v1/notifications?unread=true", "alice-staff", "")
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var staff struct {
		Data []struct {
			Kind, Title, Detail string
			Link                struct {
				Path         string
				ResourceType *string `json:"resource_type"`
				ResourceID   *string `json:"resource_id"`
			}
			Read bool
		}
		NextCursor  *string `json:"next_cursor"`
		UnreadCount int     `json:"unread_count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &staff); err != nil {
		t.Fatal(err)
	}
	if len(staff.Data) != 1 || staff.Data[0].Title != "3 permintaan janji temu" || staff.Data[0].Link.Path != "/appointments" ||
		staff.Data[0].Link.ResourceType != nil || *staff.Data[0].Link.ResourceID != "x" || staff.NextCursor != nil || staff.UnreadCount != 1 {
		t.Fatalf("staff shape: %s", rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("notifications must not be cached")
	}

	rec = e.do("GET", "/api/v1/notifications?category=lab", "alice", "")
	var patient struct {
		Data []struct {
			Category, Title, Body string
			FamilyMemberID        *string `json:"family_member_id"`
			Target                struct {
				Type string
				ID   *string
			}
			ReadAt *string `json:"read_at"`
		}
		UnreadCount int `json:"unread_count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &patient); err != nil {
		t.Fatal(err)
	}
	if len(patient.Data) != 1 || patient.Data[0].Category != "lab" || patient.Data[0].Target.Type != "lab_result" || *patient.Data[0].Target.ID != "r1" ||
		patient.Data[0].ReadAt != nil || *patient.Data[0].FamilyMemberID != child || patient.UnreadCount != 1 {
		t.Fatalf("patient shape: %s", rec.Body)
	}
}

func TestListPagingAndErrors(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 3; i++ {
		e.store.Clock = func() time.Time { return time.Now().Add(time.Duration(i) * time.Second) }
		e.notify(t, domain.Event{UserID: alice, Kind: domain.KindSystem, DedupeKey: string(rune('a' + i))})
	}
	var page struct {
		Data       []struct{ ID string }
		NextCursor *string `json:"next_cursor"`
	}
	rec := e.do("GET", "/api/v1/notifications?limit=2", "alice", "")
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if len(page.Data) != 2 || page.NextCursor == nil {
		t.Fatalf("page 1: %s", rec.Body)
	}
	rec = e.do("GET", "/api/v1/notifications?limit=2&cursor="+*page.NextCursor, "alice", "")
	var page2 struct {
		Data       []struct{ ID string }
		NextCursor *string `json:"next_cursor"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &page2)
	if len(page2.Data) != 1 || page2.NextCursor != nil || page2.Data[0].ID == page.Data[0].ID || page2.Data[0].ID == page.Data[1].ID {
		t.Fatalf("page 2: %s", rec.Body)
	}
	for name, c := range map[string]struct {
		path, token string
		status      int
	}{
		"no token":   {"/api/v1/notifications", "", 401},
		"bad limit":  {"/api/v1/notifications?limit=0", "alice", 422},
		"big limit":  {"/api/v1/notifications?limit=101", "alice", 422},
		"bad unread": {"/api/v1/notifications?unread=maybe", "alice", 422},
		"bad cursor": {"/api/v1/notifications?cursor=!!", "alice", 422},
		"bad cat":    {"/api/v1/notifications?category=spam", "alice", 422},
	} {
		if rec := e.do("GET", c.path, c.token, ""); rec.Code != c.status {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}

func TestMarkRead(t *testing.T) {
	e := newEnv(t)
	e.notify(t, domain.Event{UserID: alice, Kind: domain.KindSystem, DedupeKey: "1"})
	e.notify(t, domain.Event{UserID: alice, Kind: domain.KindSystem, DedupeKey: "2"})
	rec := e.do("POST", "/api/v1/notifications/read", "alice", `{"all":true}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"updated":2`) || !strings.Contains(rec.Body.String(), `"unread_count":0`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := e.do("POST", "/api/v1/notifications/read", "alice", `{"all":true}`); !strings.Contains(rec.Body.String(), `"updated":0`) {
		t.Fatalf("idempotent: %s", rec.Body)
	}
	for name, body := range map[string]string{"neither": `{}`, "both": `{"ids":["a0000000-0000-4000-8000-000000000009"],"all":true}`, "bad id": `{"ids":["x"]}`} {
		if rec := e.do("POST", "/api/v1/notifications/read", "alice", body); rec.Code != 422 || code(rec) != "validation_failed" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if rec := e.do("POST", "/api/v1/notifications/read", "alice", `{"all":true,"extra":1}`); rec.Code != 400 {
		t.Fatalf("unknown field: %d", rec.Code)
	}
}

func TestPreferences(t *testing.T) {
	e := newEnv(t)
	rec := e.do("GET", "/api/v1/me/notification-preferences", "alice-staff", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"appointment_requests":true`) || !strings.Contains(rec.Body.String(), `"daily_summary":false`) {
		t.Fatalf("staff defaults: %s", rec.Body)
	}
	body := `{"appointment_requests":false,"abnormal_labs":true,"messages":false,"daily_summary":true}`
	if rec := e.do("PUT", "/api/v1/me/notification-preferences", "alice-staff", body); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"daily_summary":true`) {
		t.Fatalf("staff put: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("PUT", "/api/v1/me/notification-preferences", "alice-staff", `{"messages":true}`); rec.Code != 422 {
		t.Fatalf("a full replace needs every toggle: %d", rec.Code)
	}
	if rec := e.do("PUT", "/api/v1/me/notification-preferences", "alice-staff", `{"channels":{}}`); rec.Code != 400 {
		t.Fatalf("patient body in staff context: %d", rec.Code)
	}

	rec = e.do("GET", "/api/v1/me/notification-preferences", "alice", "")
	var def map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &def)
	if rec.Code != 200 || def["quiet_hours"].(map[string]any)["from"] != "22:00" ||
		def["categories"].(map[string]any)["medicine"].(map[string]any)["lead_minutes"] != float64(10) {
		t.Fatalf("patient defaults: %s", rec.Body)
	}
	good, _ := json.Marshal(def)
	if rec := e.do("PUT", "/api/v1/me/notification-preferences", "alice", string(good)); rec.Code != 200 {
		t.Fatalf("patient put: %d %s", rec.Code, rec.Body)
	}
	def["categories"].(map[string]any)["system"] = map[string]any{"push": false}
	off, _ := json.Marshal(def)
	if rec := e.do("PUT", "/api/v1/me/notification-preferences", "alice", string(off)); rec.Code != 422 || code(rec) != "category_required" {
		t.Fatalf("system off: %d %s", rec.Code, rec.Body)
	}
	delete(def["categories"].(map[string]any), "system")
	missing, _ := json.Marshal(def)
	if rec := e.do("PUT", "/api/v1/me/notification-preferences", "alice", string(missing)); rec.Code != 422 || code(rec) != "validation_failed" {
		t.Fatalf("missing category: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("PUT", "/api/v1/me/notification-preferences", "alice", `{"channels":{"push":true}}`); rec.Code != 422 {
		t.Fatalf("partial body: %d", rec.Code)
	}
}

func TestDevices(t *testing.T) {
	e := newEnv(t)
	web := `{"platform":"web","token":"fcm:long-token","device_name":"MacBook Pro · Chrome"}`
	rec := e.do("POST", "/api/v1/devices", "alice-staff", web)
	var d struct {
		ID         string
		DeviceID   *string `json:"device_id"`
		Platform   string
		DeviceName string `json:"device_name"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &d)
	if rec.Code != 201 || d.Platform != "web" || d.DeviceName != "MacBook Pro · Chrome" || d.DeviceID != nil {
		t.Fatalf("web register: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "long-token") {
		t.Fatal("the token must never be echoed")
	}
	if rec := e.do("POST", "/api/v1/devices", "alice-staff", web); rec.Code != 200 {
		t.Fatalf("same token again refreshes: %d", rec.Code)
	}

	mobile := `{"device_id":"3f6b2a9e-1c4d-4e8a-9b7f-0a1b2c3d4e5f","platform":"android","fcm_token":"fXyZ:APA91","app_version":"1.0.0+1","locale":"id-ID","timezone":"Asia/Jakarta"}`
	rec = e.do("POST", "/api/v1/devices", "alice", mobile)
	if rec.Code != 201 || !strings.Contains(rec.Body.String(), `"device_id":"3f6b2a9e-1c4d-4e8a-9b7f-0a1b2c3d4e5f"`) {
		t.Fatalf("mobile register: %d %s", rec.Code, rec.Body)
	}
	for name, body := range map[string]string{"no platform": `{"token":"x"}`, "bad platform": `{"platform":"palm","token":"x"}`, "no token": `{"platform":"web"}`,
		"two tokens": `{"platform":"web","token":"a","fcm_token":"b"}`} {
		if rec := e.do("POST", "/api/v1/devices", "alice", body); rec.Code != 422 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}

	// Bob cannot delete alice's device; the answer is the same as for an unknown id.
	if rec := e.do("DELETE", "/api/v1/devices/3f6b2a9e-1c4d-4e8a-9b7f-0a1b2c3d4e5f", "bob", ""); rec.Code != 204 {
		t.Fatalf("%d", rec.Code)
	}
	if devs, _ := e.store.Devices(context.Background(), alice); len(devs) != 2 {
		t.Fatalf("bob deleted alice's device: %d left", len(devs))
	}
	if rec := e.do("DELETE", "/api/v1/devices/3f6b2a9e-1c4d-4e8a-9b7f-0a1b2c3d4e5f", "alice", ""); rec.Code != 204 {
		t.Fatalf("%d", rec.Code)
	}
	if rec := e.do("DELETE", "/api/v1/devices/"+d.ID, "alice", ""); rec.Code != 204 {
		t.Fatalf("%d", rec.Code)
	}
	if devs, _ := e.store.Devices(context.Background(), alice); len(devs) != 0 {
		t.Fatalf("both deletes (client id and registration id) must work: %d left", len(devs))
	}
	if rec := e.do("DELETE", "/api/v1/devices/unknown", "alice", ""); rec.Code != 204 {
		t.Fatalf("unknown is idempotent: %d", rec.Code)
	}
}

func TestHome(t *testing.T) {
	e := newEnv(t)
	rec := e.do("GET", "/api/v1/me/home?family_member_id="+child, "alice", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"next_visit":null`) || !strings.Contains(rec.Body.String(), `"attention":[]`) ||
		!strings.Contains(rec.Body.String(), `"new_lab_results":0`) || !strings.Contains(rec.Body.String(), `"has_unread_notifications":false`) {
		t.Fatalf("empty member: %d %s", rec.Code, rec.Body)
	}
	for name, c := range map[string]struct {
		path, token string
		status      int
		code        string
	}{
		"not mine": {"/api/v1/me/home?family_member_id=" + child, "bob", 404, "family_member_not_found"},
		"missing":  {"/api/v1/me/home", "alice", 422, "validation_failed"},
		"staff":    {"/api/v1/me/home?family_member_id=" + child, "alice-staff", 403, "forbidden"},
		"unauth":   {"/api/v1/me/home?family_member_id=" + child, "", 401, "unauthorized"},
	} {
		if rec := e.do("GET", c.path, c.token, ""); rec.Code != c.status || code(rec) != c.code {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}
