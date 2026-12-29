package emergencyhttp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/emergency/domain"
	emergencyhttp "github.com/sangmul/medikmu-backend/internal/emergency/http"
	"github.com/sangmul/medikmu-backend/internal/emergency/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// stub answers every call with err, or with a canned case.
type stub struct {
	emergencyhttp.Emergency
	err  error
	view service.View
	got  service.RegisterInput
}

func (s *stub) Register(_ context.Context, _ authctx.Principal, in service.RegisterInput) (service.View, error) {
	s.got = in
	return s.view, s.err
}
func (s *stub) Close(context.Context, authctx.Principal, string, service.CloseInput) (service.View, error) {
	return s.view, s.err
}
func (s *stub) Start(context.Context, authctx.Principal, string) (service.View, error) {
	return s.view, s.err
}
func (s *stub) AddReading(context.Context, authctx.Principal, string, domain.Reading) (service.ReadingResult, error) {
	return service.ReadingResult{Reading: domain.Reading{At: time.Now(), By: "Ns. Wulan"}, Hint: &domain.Hint{Level: 2, Why: "Heart rate outside 40 to 130"}}, s.err
}

func call(t *testing.T, s *stub, method, path, body string) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	emergencyhttp.New(s, func(string) (authctx.Principal, error) {
		return authctx.Principal{UserID: "u1", FacilityID: "f1", Role: "doctor"}, nil
	}, nil).Mount(mux)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer x")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestErrorMapping(t *testing.T) {
	tests := []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrForbidden, 403, "forbidden"},
		{domain.ErrCaseNotFound, 404, "case_not_found"},
		{domain.ErrPatientNotFound, 404, "patient_not_found"},
		{domain.ErrBedNotFound, 404, "bed_not_found"},
		{domain.ErrBadTransition, 409, "invalid_status_transition"},
		{domain.ErrCaseClosed, 409, "case_closed"},
		{domain.ErrNotSeen, 409, "not_seen_yet"},
		{domain.ErrBedOccupied, 409, "bed_occupied"},
		{domain.ErrAlreadyLinked, 409, "case_already_linked"},
		{domain.ErrSameLevel, 409, "same_level"},
		{domain.ErrNameRequired, 422, "name_required"},
		{domain.ErrComplaint, 422, "complaint_required"},
		{domain.ErrNoReadings, 422, "no_readings"},
		{domain.ErrBPIncomplete, 422, "blood_pressure_incomplete"},
		{domain.ErrTextRequired, 422, "text_required"},
		{domain.ErrDestination, 422, "destination_required"},
		{domain.ErrTransport, 422, "transport_required"},
		{&domain.ValidationError{Fields: map[string]string{"triage": "x"}}, 422, "validation_failed"},
		{errors.New("db down"), 500, "internal"},
	}
	for _, tc := range tests {
		code, body := call(t, &stub{err: tc.err}, "POST", "/api/v1/emergency/cases/c1/start-treatment", "")
		e, _ := body["error"].(map[string]any)
		if code != tc.status || e["code"] != tc.code {
			t.Errorf("%v: %d %v", tc.err, code, body)
		}
		if tc.status == 500 && strings.Contains(string(mustJSON(body)), "db down") {
			t.Error("internal errors must not leak")
		}
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func TestTriageTooLowAndWorryingCarryDetails(t *testing.T) {
	code, body := call(t, &stub{err: &domain.TriageTooLowError{Hint: domain.Hint{Level: 1, Why: "Oxygen under 90%"}}}, "POST", "/api/v1/emergency/cases",
		`{"arrival":"ambulance","complaint":"Crash","triage":4,"name":"x","reading":{"spo2":88}}`)
	d, _ := body["error"].(map[string]any)["details"].(map[string]any)
	if code != 422 || body["error"].(map[string]any)["code"] != "triage_too_low" || d["hint_level"] != float64(1) || d["why"] != "Oxygen under 90%" {
		t.Fatalf("%d %v", code, body)
	}
	code, body = call(t, &stub{err: &domain.WorryingError{Hint: domain.Hint{Level: 2, Why: "Oxygen under 94%"}}}, "POST", "/api/v1/emergency/cases/c1/close", `{"kind":"discharged","text":"Advice"}`)
	d, _ = body["error"].(map[string]any)["details"].(map[string]any)
	if code != 409 || body["error"].(map[string]any)["code"] != "readings_worrying" || d["why"] != "Oxygen under 94%" {
		t.Fatalf("%d %v", code, body)
	}
}

func TestRegisterBodyAndResponseShape(t *testing.T) {
	arrived := time.Date(2026, 10, 21, 14, 20, 0, 0, time.UTC)
	s := &stub{view: service.View{Case: domain.Case{ID: "c1", Number: "ER-26-001", Name: "Unknown male", Sex: "unknown", ArrivedAt: arrived, Arrival: "ambulance", Complaint: "Crash", Triage: 1, Status: domain.Waiting,
		Readings: []domain.Reading{{At: arrived, By: "Ns. Wulan", HR: func() *int { v := 120; return &v }()}}, Notes: []domain.Note{{At: arrived, By: "Ns. Wulan", Text: "Arrived: Ambulance. Triage level 1."}}}, OverTarget: false}}
	code, body := call(t, s, "POST", "/api/v1/emergency/cases", `{"patient_id":null,"name":"Unknown male","age":"about 40 years","sex":"unknown","arrival":"ambulance","complaint":"Crash","triage":1,"reading":{"hr":120,"spo2":null}}`)
	if code != 201 || s.got.PatientID != "" || s.got.Reading == nil || *s.got.Reading.HR != 120 || s.got.Reading.SpO2 != nil {
		t.Fatalf("%d %+v", code, s.got)
	}
	if body["triage_label"] != "Resuscitation" || body["status"] != "waiting" || body["patient_id"] != nil || body["bed"] != nil || body["seen_at"] != nil ||
		body["arrived_at"] != "2026-10-21T14:20:00Z" || len(body["readings"].([]any)) != 1 || body["over_target"] != false {
		t.Fatalf("body = %v", body)
	}
	if _, has := body["urgent_ahead"]; has {
		t.Error("urgent_ahead is only in the start-treatment response")
	}
	if code, _ := call(t, s, "POST", "/api/v1/emergency/cases", `{"arrival":"ambulance","unknown_field":1}`); code != 400 {
		t.Errorf("unknown field: %d", code)
	}
	// start-treatment takes no body and lists the urgent cases ahead.
	s.view.Ahead = []domain.Ahead{{ID: "c2", Number: "ER-26-002", Triage: 1}}
	code, body = call(t, s, "POST", "/api/v1/emergency/cases/c1/start-treatment", "")
	if ahead, _ := body["urgent_ahead"].([]any); code != 200 || len(ahead) != 1 {
		t.Fatalf("%d %v", code, body)
	}
}

func TestReadingResponseCarriesTheHint(t *testing.T) {
	code, body := call(t, &stub{}, "POST", "/api/v1/emergency/cases/c1/readings", `{"hr":138}`)
	h, _ := body["triage_hint"].(map[string]any)
	if code != 201 || h["level"] != float64(2) || body["reading"] == nil {
		t.Fatalf("%d %v", code, body)
	}
}

func TestRequiresAuth(t *testing.T) {
	mux := http.NewServeMux()
	emergencyhttp.New(&stub{}, func(string) (authctx.Principal, error) { return authctx.Principal{}, errors.New("no") }, nil).Mount(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/emergency/queue", nil))
	if rec.Code != 401 {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestMedicationErrorMapping(t *testing.T) {
	tests := []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrNoClinicPharmacy, 409, "no_clinic_pharmacy"},
		{domain.ErrProductNotFound, 422, "product_not_found"},
		{domain.ErrWitnessRequired, 409, "controlled_witness_required"},
		{domain.ErrWitnessSame, 422, "witness_same_as_giver"},
		{domain.ErrWitnessInvalid, 422, "witness_invalid"},
		{&domain.StockError{Have: 2, Unit: "vial"}, 409, "insufficient_stock"},
		{domain.ErrNoPrice, 422, "no_price"},
		{domain.ErrBillClosed, 409, "bill_closed"},
		{domain.ErrBillPaid, 409, "bill_paid"},
		{domain.ErrMedicationNotFound, 404, "medication_not_found"},
		{domain.ErrAlreadyVoided, 409, "already_voided"},
		{domain.ErrVoidWindow, 403, "void_window_passed"},
		{domain.ErrUnavailable, 503, "unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			code, body := call(t, &stub{err: tt.err}, "POST", "/api/v1/emergency/cases/x/medications/y/void", `{"reason":"abc"}`)
			e, _ := body["error"].(map[string]any)
			if code != tt.status || e["code"] != tt.code {
				t.Errorf("got %d %v", code, body)
			}
		})
	}
}

func (s *stub) VoidMedication(context.Context, authctx.Principal, string, string, string) (service.VoidResult, error) {
	return service.VoidResult{}, s.err
}
