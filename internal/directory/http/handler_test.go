package directoryhttp_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/directory/domain"
	directoryhttp "github.com/sangmul/medikmu-backend/internal/directory/http"
	"github.com/sangmul/medikmu-backend/internal/directory/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

type stub struct {
	in  service.ListInput
	err error
}

var doc = domain.Doctor{ID: "11111111-2222-3333-4444-555555555555", UserID: "SECRET-USER", Name: "dr. Anindya Prameswari, Sp.A", Specialty: "pediatrics",
	Facility: domain.FacilityRef{ID: "ffffffff-2222-3333-4444-555555555555", Name: "Klinik Sehat Bersama", Address: "Kemang", Timezone: "Asia/Jakarta"},
	About:    "About", Languages: []string{"id", "en"}, SlotMinutes: 30, FeeInPerson: 150000, FeeVideo: 120000, LicenceVerified: true, ReviewCount: 0}

func (s *stub) List(_ context.Context, _ authctx.Principal, in service.ListInput) (service.Page, error) {
	s.in = in
	if s.err != nil {
		return service.Page{}, s.err
	}
	free := doc
	free.FeeVideo = 0
	return service.Page{Doctors: []service.Listed{
		{Doctor: doc, NextSlots: []time.Time{time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)}},
		{Doctor: free},
	}, Next: "abc"}, nil
}
func (s *stub) Specialties(context.Context, authctx.Principal) ([]domain.Specialty, error) {
	return []domain.Specialty{{Code: "pediatrics", Label: "Dokter Anak"}}, s.err
}
func (s *stub) Get(context.Context, authctx.Principal, string) (service.Detail, error) {
	return service.Detail{Listed: service.Listed{Doctor: doc}, Reviews: []domain.Review{{ID: "r1", Author: "Ibu Rina", Rating: 5, Text: "Good", CreatedAt: time.Date(2026, 10, 2, 4, 0, 0, 0, time.UTC)}}}, s.err
}
func (s *stub) Reviews(context.Context, authctx.Principal, string, int, string) (service.ReviewPage, error) {
	return service.ReviewPage{}, s.err
}
func (s *stub) Slots(context.Context, authctx.Principal, string, string, string, string) (service.SlotsResult, error) {
	return service.SlotsResult{DoctorID: doc.ID, Timezone: "Asia/Jakarta", VisitType: "in_person", Days: []domain.SlotDay{{Date: "2026-11-30"}}}, s.err
}

func call(t *testing.T, s *stub, path string, opts ...directoryhttp.Option) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	verify := func(tok string) (authctx.Principal, error) {
		if tok == "ok" {
			return authctx.Principal{UserID: "patient-1"}, nil // a patient: no active facility
		}
		return authctx.Principal{}, context.Canceled
	}
	srv := httpx.NewRouter(config.Config{}, directoryhttp.New(s, verify, opts...).Mount)
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer ok")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec, m
}

func TestListShapeAndNoStaffData(t *testing.T) {
	s := &stub{}
	rec, m := call(t, s, "/api/v1/directory/doctors?q=anin&specialty=pediatrics&available_today=true&video_only=false&limit=5&sort=fee&facility_id=abc")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "private, max-age=30" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	if s.in.Query != "anin" || !s.in.AvailableToday || s.in.VideoOnly || s.in.Limit != 5 || s.in.Sort != "fee" || s.in.FacilityID != "abc" {
		t.Errorf("query not passed: %+v", s.in)
	}
	rows := m["data"].([]any)
	a, b := rows[0].(map[string]any), rows[1].(map[string]any)
	if a["short_name"] != "dr. Anindya Prameswari" || a["fee_video"] != float64(120000) || a["supports_video"] != true || a["avatar_url"] != nil || a["rating"] != nil || a["patient_count"] != nil {
		t.Errorf("summary: %v", a)
	}
	if b["fee_video"] != nil || b["supports_video"] != false {
		t.Errorf("fee_video is null without video: %v", b)
	}
	if n := a["next_slots"].([]any); len(n) != 1 || n[0] != "2026-11-30T02:00:00Z" {
		t.Errorf("next_slots: %v", a["next_slots"])
	}
	if len(b["next_slots"].([]any)) != 0 {
		t.Error("next_slots is an empty list, not null")
	}
	if m["next_cursor"] != "abc" {
		t.Errorf("cursor: %v", m["next_cursor"])
	}
	if f := a["facility"].(map[string]any); f["timezone"] != "Asia/Jakarta" || f["name"] != "Klinik Sehat Bersama" {
		t.Errorf("facility: %v", f)
	}
	raw := rec.Body.String()
	for _, banned := range []string{"SECRET-USER", "user_id", "email", "phone", "str_number", "sip_number", "bookable", "listed_publicly"} {
		if strings.Contains(raw, banned) {
			t.Errorf("the public payload holds %q", banned)
		}
	}
}

func TestQueryValidationAndErrors(t *testing.T) {
	for _, p := range []string{"?limit=abc", "?limit=0", "?available_today=maybe", "?video_only=2"} {
		if rec, m := call(t, &stub{}, "/api/v1/directory/doctors"+p); rec.Code != 422 || m["error"].(map[string]any)["code"] != "validation_failed" {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Body)
		}
	}
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrNotFound, 404, "doctor_not_found"},
		{&domain.ValidationError{Code: "visit_type_unsupported", Fields: map[string]string{"visit_type": "x"}}, 422, "visit_type_unsupported"},
		{&domain.ValidationError{Fields: map[string]string{"from": "x"}}, 422, "validation_failed"},
		{context.DeadlineExceeded, 500, "internal"},
	}
	for _, c := range cases {
		rec, m := call(t, &stub{err: c.err}, "/api/v1/directory/doctors/"+doc.ID+"/slots")
		if rec.Code != c.status || m["error"].(map[string]any)["code"] != c.code {
			t.Errorf("%v: %d %s", c.err, rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "deadline") {
			t.Error("internal error text leaked")
		}
	}
}

func TestDetailSpecialtiesAndSlotsRoutes(t *testing.T) {
	rec, m := call(t, &stub{}, "/api/v1/directory/doctors/specialties")
	if rec.Code != 200 || m["data"].([]any)[0].(map[string]any)["label"] != "Dokter Anak" {
		t.Errorf("specialties route: %d %s", rec.Code, rec.Body)
	}
	rec, m = call(t, &stub{}, "/api/v1/directory/doctors/"+doc.ID)
	if rec.Code != 200 || m["slot_minutes"] != float64(30) || len(m["reasons"].([]any)) != 3 || len(m["reviews"].([]any)) != 1 || m["about"] != "About" {
		t.Errorf("detail: %d %s", rec.Code, rec.Body)
	}
	if m["reasons"].([]any)[0].(map[string]any)["code"] != "vaccination" {
		t.Errorf("reasons: %v", m["reasons"])
	}
	rec, m = call(t, &stub{}, "/api/v1/directory/doctors/"+doc.ID+"/slots?visit_type=in_person")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || m["timezone"] != "Asia/Jakarta" || len(m["days"].([]any)[0].(map[string]any)["slots"].([]any)) != 0 {
		t.Errorf("slots: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	if rec, m = call(t, &stub{}, "/api/v1/directory/doctors/"+doc.ID+"/reviews"); rec.Code != 200 || m["next_cursor"] != nil || len(m["data"].([]any)) != 0 {
		t.Errorf("reviews: %d %s", rec.Code, rec.Body)
	}
}

func TestRateLimitPerUser(t *testing.T) {
	lim := httpx.NewLimiter(60, 2)
	for i, want := range []int{200, 200, 429} {
		rec, _ := call(t, &stub{}, "/api/v1/directory/doctors", directoryhttp.WithLimiter(lim))
		if rec.Code != want {
			t.Errorf("call %d: %d", i, rec.Code)
		}
		if want == 429 && rec.Header().Get("Retry-After") == "" {
			t.Error("no Retry-After")
		}
	}
}
