package patientshttp_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/authtest"
	authdomain "github.com/sangmul/medikmu-backend/internal/auth/domain"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	"github.com/sangmul/medikmu-backend/internal/patients/patientstest"
	"github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

type staticVisits map[string]domain.VisitSummary

func (s staticVisits) Visits(_ context.Context, _ string, ids []string) (map[string]domain.VisitSummary, error) {
	out := map[string]domain.VisitSummary{}
	for _, id := range ids {
		if v, ok := s[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

type summaryList struct {
	Data []struct {
		ID                string  `json:"id"`
		NextAppointmentAt *string `json:"next_appointment_at"`
		LastVisitDate     *string `json:"last_visit_date"`
	} `json:"data"`
}

func TestList_NextAppointmentAndLastVisitDate(t *testing.T) {
	as := authtest.NewMemStore()
	auth, err := authservice.New(as, authservice.Config{JWTSecret: []byte("test-secret-test-secret-test-secret-123"), AccessTTL: time.Hour, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	visits := staticVisits{}
	svc := service.New(patientstest.NewMemStore(), &audit.Memory{}, service.WithVisits(visits))
	h := patientshttp.New(svc, auth.VerifyAccessToken)
	e := &env{srv: httpx.NewRouter(config.Config{}, h.Mount), authStore: as, auth: auth, audit: &audit.Memory{}}
	tok := e.tokenFor(t, "dokter@example.com", facA, authdomain.RoleDoctor)

	var withVisits, without string
	for i, name := range []string{"Siti Aminah", "Budi Santoso"} {
		body := `{"full_name":"` + name + `","sex":"F","birth_date":"1990-04-12","phone":"0812-3456-789` + string(rune('0'+i)) + `","payment_type":"private","consent":true}`
		rec := e.do("POST", "/api/v1/patients", tok, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		var p struct{ ID string }
		decode(t, rec, &p)
		if i == 0 {
			withVisits = p.ID
		} else {
			without = p.ID
		}
	}
	next := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	visits[withVisits] = domain.VisitSummary{NextAppointmentAt: &next, LastVisitDate: "2026-11-10"}

	rec := e.do("GET", "/api/v1/patients", tok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	var list summaryList
	decode(t, rec, &list)
	if len(list.Data) != 2 {
		t.Fatalf("rows: %s", rec.Body)
	}
	for _, row := range list.Data {
		switch row.ID {
		case withVisits:
			if row.NextAppointmentAt == nil || *row.NextAppointmentAt != "2026-12-02T03:00:00Z" || row.LastVisitDate == nil || *row.LastVisitDate != "2026-11-10" {
				t.Errorf("patient with visits: %+v", row)
			}
		case without:
			if row.NextAppointmentAt != nil || row.LastVisitDate != nil {
				t.Errorf("patient without visits must have nulls: %+v", row)
			}
		}
	}
	// The keys are present (null), not omitted, also when no appointments source is wired.
	plain := newEnv(t)
	ptok := plain.tokenFor(t, "dokter@example.com", facA, authdomain.RoleDoctor)
	plain.do("POST", "/api/v1/patients", ptok, createBody)
	body := plain.do("GET", "/api/v1/patients", ptok, "").Body.String()
	for _, key := range []string{`"next_appointment_at":null`, `"last_visit_date":null`} {
		if !strings.Contains(body, key) {
			t.Errorf("want %s in %s", key, body)
		}
	}
}
