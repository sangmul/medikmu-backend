package service_test

import (
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
)

// Visit and LocalDate are the ports the records module uses: facility scoped, local dates, no audit row and no
// doctor-sees-own-visits rule (the records service authorizes and audits its own access).
func TestRecordsPorts(t *testing.T) {
	e := newEnv(t)
	id := e.today(t, docA, 10)
	before := len(e.audit.Entries)

	a, err := e.svc.Visit(t.Context(), facA, id)
	if err != nil || a.ID != id || a.Date != "2026-12-01" || a.Patient == nil || a.Status != domain.StatusBooked {
		t.Fatalf("visit: %+v %v", a, err)
	}
	if _, err := e.svc.Visit(t.Context(), facB, id); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other facility: %v", err)
	}
	if _, err := e.svc.Visit(t.Context(), facA, "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("not a uuid: %v", err)
	}
	// 2026-12-01 18:00 UTC is already the next day in Asia/Jakarta (UTC+7).
	if d, err := e.svc.LocalDate(t.Context(), facA, time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)); err != nil || d != "2026-12-02" {
		t.Errorf("local date: %q %v", d, err)
	}
	if len(e.audit.Entries) != before {
		t.Errorf("ports must not audit: %v", e.audit.Actions())
	}
}
