package appointmentshttp_test

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/appointments/service"
)

const parentUser = "f0000000-0000-4000-8000-000000000001"

func (e *env) request(t *testing.T, doctor string, mut func(*service.CreateRequestInput)) domain.Request {
	t.Helper()
	in := service.CreateRequestInput{
		FacilityID: facA, ActorID: parentUser, DoctorID: doctor, PreferredStartsAt: time.Date(2026, 12, 3, 3, 0, 0, 0, time.UTC),
		Requested: domain.RequestedPatient{FullName: "Bayu Kurniawan", BirthDate: "2022-04-18", Sex: "M"},
		VisitType: domain.VisitInPerson, Reason: "Fever", WhyRequest: domain.WhyOutsideHours, ContactPhone: "+6281233445566",
	}
	if mut != nil {
		mut(&in)
	}
	r, err := e.svc.CreateRequest(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (e *env) get(path, token string) *httptest.ResponseRecorder { return e.do("GET", path, token, "") }

func TestListRequestsShapeRolesAndPaging(t *testing.T) {
	e := newEnv(t)
	docID, docTok := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	_, other := e.login(t, "dok2@a.test", facA, "doctor", "dr. Tiara")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")
	_, pharm := e.login(t, "apt@a.test", facA, "pharmacist", "Apoteker")
	_, fin := e.login(t, "fin@a.test", facA, "finance", "Keuangan")
	_, nurse := e.login(t, "nur@a.test", facA, "nurse", "Suster")
	r1 := e.request(t, docID, nil)
	e.request(t, "", func(in *service.CreateRequestInput) { in.WhyRequest = domain.WhyNoSlotChosen })

	if rec := e.get("/api/v1/appointment-requests", ""); rec.Code != 401 {
		t.Fatalf("anonymous: %d", rec.Code)
	}
	for name, tok := range map[string]string{"pharmacist": pharm, "finance": fin} {
		if rec := e.get("/api/v1/appointment-requests", tok); rec.Code != 403 {
			t.Fatalf("%s: %d", name, rec.Code)
		}
		if rec := e.do("POST", "/api/v1/appointment-requests/"+r1.ID+"/approve", tok, ""); rec.Code != 403 {
			t.Fatalf("%s approve: %d", name, rec.Code)
		}
		if rec := e.do("POST", "/api/v1/appointment-requests/"+r1.ID+"/decline", tok, ""); rec.Code != 403 {
			t.Fatalf("%s decline: %d", name, rec.Code)
		}
	}

	rec := e.get("/api/v1/appointment-requests", front)
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("list: %d %v", rec.Code, rec.Header())
	}
	m := decode(t, rec)
	if m["pending_total"] != float64(2) || m["next_cursor"] != nil {
		t.Fatalf("envelope: %v", m)
	}
	data := m["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("data: %v", data)
	}
	first := data[0].(map[string]any)
	want := map[string]any{"id": r1.ID, "status": "pending", "preferred_starts_at": "2026-12-03T03:00:00Z", "date": "2026-12-03",
		"time": "10:00", "visit_type": "inperson", "reason": "Fever", "why_request": "outside_working_hours", "contact_phone": "+6281233445566"}
	for k, v := range want {
		if first[k] != v {
			t.Errorf("%s = %v, want %v", k, first[k], v)
		}
	}
	if rp := first["requested_patient"].(map[string]any); rp["full_name"] != "Bayu Kurniawan" || rp["birth_date"] != "2022-04-18" || rp["sex"] != "M" {
		t.Errorf("requested_patient: %v", rp)
	}
	if d := first["doctor"].(map[string]any); d["id"] != docID || d["full_name"] != "dr. Anindya" {
		t.Errorf("doctor: %v", d)
	}
	if data[1].(map[string]any)["doctor"] != nil {
		t.Errorf("unaddressed doctor must be null: %v", data[1])
	}

	// A doctor sees theirs and unaddressed; another doctor sees only the unaddressed one; the total stays 2.
	if m := decode(t, e.get("/api/v1/appointment-requests", docTok)); len(m["data"].([]any)) != 2 {
		t.Fatalf("doctor: %v", m)
	}
	if m := decode(t, e.get("/api/v1/appointment-requests", other)); len(m["data"].([]any)) != 1 || m["pending_total"] != float64(2) {
		t.Fatalf("other doctor: %v", m)
	}
	if rec := e.get("/api/v1/appointment-requests", nurse); rec.Code != 200 {
		t.Fatalf("nurse: %d", rec.Code)
	}

	// Paging.
	m = decode(t, e.get("/api/v1/appointment-requests?limit=1", front))
	cursor, _ := m["next_cursor"].(string)
	if cursor == "" || len(m["data"].([]any)) != 1 || m["pending_total"] != float64(2) {
		t.Fatalf("page 1: %v", m)
	}
	m = decode(t, e.get("/api/v1/appointment-requests?limit=1&cursor="+cursor, front))
	if len(m["data"].([]any)) != 1 || m["next_cursor"] != nil || m["data"].([]any)[0].(map[string]any)["id"] == r1.ID {
		t.Fatalf("page 2: %v", m)
	}
	for _, q := range []string{"?status=weird", "?limit=x", "?cursor=zzz", "?limit=500"} {
		rec := e.get("/api/v1/appointment-requests"+q, front)
		if code, _ := errOf(t, rec); rec.Code != 422 || code != "invalid_request" {
			t.Errorf("%s: %d %s", q, rec.Code, code)
		}
	}
}

func TestApproveRequestHTTP(t *testing.T) {
	e := newEnv(t)
	docID, docTok := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	doc2, _ := e.login(t, "dok2@a.test", facA, "doctor", "dr. Tiara")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")
	_, bFront := e.login(t, "rina@b.test", facB, "staff", "Rina B")
	path := func(id, verb string) string { return "/api/v1/appointment-requests/" + id + "/" + verb }

	t.Run("empty body approves with the defaults", func(t *testing.T) {
		r := e.request(t, docID, nil)
		rec := e.do("POST", path(r.ID, "approve"), front, "")
		if rec.Code != 201 {
			t.Fatalf("approve: %d %s", rec.Code, rec.Body)
		}
		m := decode(t, rec)
		req, appt := m["request"].(map[string]any), m["appointment"].(map[string]any)
		if req["id"] != r.ID || req["status"] != "approved" || req["appointment_id"] != appt["id"] || req["resolved_at"] != "2026-12-01T03:00:00Z" {
			t.Errorf("request: %v", req)
		}
		code, _ := appt["booking_code"].(string)
		if appt["status"] != "booked" || appt["source"] != "request" || appt["starts_at"] != "2026-12-03T03:00:00Z" || !strings.HasPrefix(code, "AP-") {
			t.Errorf("appointment: %v", appt)
		}
		if w, ok := m["warnings"].([]any); !ok || len(w) != 0 {
			t.Errorf("warnings: %v", m["warnings"])
		}
		// The appointment is on the calendar and keeps the requested patient.
		got := decode(t, e.get("/api/v1/appointments/"+appt["id"].(string), front))
		if rp := got["requested_patient"].(map[string]any); rp["full_name"] != "Bayu Kurniawan" || got["source"] != "request" || got["minutes"] != float64(30) {
			t.Errorf("calendar entry: %v", got)
		}
		if rec := e.do("POST", path(r.ID, "approve"), front, ""); rec.Code != 409 {
			t.Errorf("second approve: %d", rec.Code)
		} else if code, _ := errOf(t, rec); code != "request_resolved" {
			t.Errorf("code %s", code)
		}
	})
	t.Run("body overrides and warnings", func(t *testing.T) {
		e.sched.Within = func(time.Time, int) bool { return false }
		defer func() { e.sched.Within = nil }()
		r := e.request(t, "", func(in *service.CreateRequestInput) { in.WhyRequest = domain.WhyNoSlotChosen })
		rec := e.do("POST", path(r.ID, "approve"), front,
			`{"doctor_id":"`+doc2+`","starts_at":"2026-12-04T07:00:00Z","minutes":45,"patient_id":"`+patKen+`"}`)
		if rec.Code != 201 {
			t.Fatalf("approve: %d %s", rec.Code, rec.Body)
		}
		m := decode(t, rec)
		if w := m["warnings"].([]any); len(w) != 1 || w[0] != "outside_working_hours" {
			t.Errorf("warnings: %v", w)
		}
		id := m["appointment"].(map[string]any)["id"].(string)
		got := decode(t, e.get("/api/v1/appointments/"+id, front))
		if got["minutes"] != float64(45) || got["patient"].(map[string]any)["id"] != patKen || got["requested_patient"] != nil {
			t.Errorf("calendar entry: %v", got)
		}
	})
	t.Run("doctor_required and a doctor defaulting to themself", func(t *testing.T) {
		r := e.request(t, "", func(in *service.CreateRequestInput) { in.WhyRequest = domain.WhyNoSlotChosen })
		rec := e.do("POST", path(r.ID, "approve"), front, `{}`)
		if code, _ := errOf(t, rec); rec.Code != 422 || code != "doctor_required" {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if rec := e.do("POST", path(r.ID, "approve"), docTok, `{"doctor_id":"`+doc2+`"}`); rec.Code != 403 {
			t.Fatalf("handing over: %d", rec.Code)
		}
		rec = e.do("POST", path(r.ID, "approve"), docTok, `{"starts_at":"2026-12-05T03:00:00Z"}`)
		if rec.Code != 201 {
			t.Fatalf("doctor approves: %d %s", rec.Code, rec.Body)
		}
	})
	t.Run("slot taken, leave and validation leave it pending", func(t *testing.T) {
		r := e.request(t, docID, func(in *service.CreateRequestInput) {
			in.PreferredStartsAt = time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
		})
		if rec := e.do("POST", "/api/v1/appointments", front, body(docID, patKen, "2026-12-08T03:00:00Z", 30)); rec.Code != 201 {
			t.Fatal(rec.Body)
		}
		rec := e.do("POST", path(r.ID, "approve"), front, "")
		if code, d := errOf(t, rec); rec.Code != 409 || code != "slot_taken" || d["conflict_time"] != "10:00" {
			t.Fatalf("slot: %d %s", rec.Code, rec.Body)
		}
		e.sched.AddLeave(facA, doc2, "2026-12-08", "2026-12-09", "leave")
		rec = e.do("POST", path(r.ID, "approve"), front, `{"doctor_id":"`+doc2+`"}`)
		if code, _ := errOf(t, rec); rec.Code != 422 || code != "doctor_on_leave" {
			t.Fatalf("leave: %d %s", rec.Code, rec.Body)
		}
		for _, b := range []string{`{"minutes":5}`, `{"starts_at":"2026-11-01T03:00:00Z"}`, `{"starts_at":"soon"}`} {
			if rec := e.do("POST", path(r.ID, "approve"), front, b); rec.Code != 422 {
				t.Errorf("%s: %d", b, rec.Code)
			}
		}
		if rec := e.do("POST", path(r.ID, "approve"), front, `{"colour":"red"}`); rec.Code != 400 {
			t.Errorf("unknown field: %d", rec.Code)
		}
		if rec := e.do("POST", path(r.ID, "approve"), front, `{"patient_id":"`+patBob+`"}`); rec.Code != 404 {
			t.Errorf("patient of another facility: %d", rec.Code)
		}
		m := decode(t, e.get("/api/v1/appointment-requests", front))
		found := false
		for _, x := range m["data"].([]any) {
			found = found || x.(map[string]any)["id"] == r.ID
		}
		if !found {
			t.Fatal("request must still be pending")
		}
	})
	t.Run("not found and facility isolation", func(t *testing.T) {
		r := e.request(t, docID, nil)
		for _, id := range []string{"00000000-0000-4000-9000-000000000999", "nope"} {
			if rec := e.do("POST", path(id, "approve"), front, ""); rec.Code != 404 {
				t.Errorf("%s: %d", id, rec.Code)
			}
		}
		if rec := e.do("POST", path(r.ID, "approve"), bFront, ""); rec.Code != 404 {
			t.Errorf("approve from facility B: %d", rec.Code)
		}
		if rec := e.do("POST", path(r.ID, "decline"), bFront, ""); rec.Code != 404 {
			t.Errorf("decline from facility B: %d", rec.Code)
		}
		if m := decode(t, e.get("/api/v1/appointment-requests", bFront)); m["pending_total"] != float64(0) || len(m["data"].([]any)) != 0 {
			t.Errorf("facility B sees %v", m)
		}
	})
}

func TestDeclineRequestHTTP(t *testing.T) {
	e := newEnv(t)
	docID, _ := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	_, other := e.login(t, "dok2@a.test", facA, "doctor", "dr. Tiara")
	_, front := e.login(t, "rina@a.test", facA, "staff", "Rina")
	path := func(id string) string { return "/api/v1/appointment-requests/" + id + "/decline" }
	r := e.request(t, docID, nil)

	if rec := e.do("POST", path(r.ID), other, ""); rec.Code != 404 {
		t.Fatalf("a colleague's request: %d", rec.Code)
	}
	if rec := e.do("POST", path(r.ID), front, `{"reason":"`+strings.Repeat("a", 301)+`"}`); rec.Code != 422 {
		t.Fatalf("long reason: %d", rec.Code)
	}
	rec := e.do("POST", path(r.ID), front, `{"reason":"Doctor is not available that day. Please pick another time."}`)
	if rec.Code != 200 {
		t.Fatalf("decline: %d %s", rec.Code, rec.Body)
	}
	m := decode(t, rec)
	if m["id"] != r.ID || m["status"] != "declined" || m["resolved_at"] != "2026-12-01T03:00:00Z" || len(m) != 3 {
		t.Fatalf("body: %v", m)
	}
	if rec := e.do("POST", path(r.ID), front, ""); rec.Code != 409 {
		t.Fatalf("decline twice: %d", rec.Code)
	} else if code, _ := errOf(t, rec); code != "request_resolved" {
		t.Fatalf("code %s", code)
	}
	if rec := e.do("POST", "/api/v1/appointment-requests/"+r.ID+"/approve", front, ""); rec.Code != 409 {
		t.Fatalf("approve declined: %d", rec.Code)
	}
	// Declined requests do not count as pending and show under status=declined.
	m = decode(t, e.get("/api/v1/appointment-requests?status=declined", front))
	if len(m["data"].([]any)) != 1 || m["pending_total"] != float64(0) {
		t.Fatalf("declined list: %v", m)
	}
	// Empty body declines without a reason.
	r2 := e.request(t, "", func(in *service.CreateRequestInput) { in.WhyRequest = domain.WhyNoSlotChosen })
	if rec := e.do("POST", path(r2.ID), front, ""); rec.Code != 200 {
		t.Fatalf("no reason: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("POST", path("nope"), front, ""); rec.Code != 404 {
		t.Fatalf("unknown: %d", rec.Code)
	}
}
