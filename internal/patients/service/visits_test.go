package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/patients/domain"
	"github.com/sangmul/medikmu-backend/internal/patients/patientstest"
	"github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
)

// fakeVisits records how often it is asked and what for: the list must cost one call per page, not one per row.
type fakeVisits struct {
	calls    int
	facility string
	ids      []string
	data     map[string]domain.VisitSummary
	err      error
}

func (f *fakeVisits) Visits(_ context.Context, facilityID string, ids []string) (map[string]domain.VisitSummary, error) {
	f.calls++
	f.facility, f.ids = facilityID, ids
	return f.data, f.err
}

func TestList_CarriesVisitFactsWithOneLookupPerPage(t *testing.T) {
	st, au := patientstest.NewMemStore(), &audit.Memory{}
	fv := &fakeVisits{data: map[string]domain.VisitSummary{}}
	svc := service.New(st, au, service.WithVisits(fv))
	ctx := context.Background()
	var ids []string
	for i := 0; i < 5; i++ {
		in := adult()
		in.FullName += string(rune('A' + i))
		p, err := svc.Create(ctx, who(facA, "staff"), in)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.ID)
	}
	next := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	fv.data[ids[0]] = domain.VisitSummary{NextAppointmentAt: &next, LastVisitDate: "2026-11-10"}

	page, err := svc.List(ctx, who(facA, "staff"), "", nil, 3)
	if err != nil || len(page.Patients) != 3 {
		t.Fatalf("list: %v %v", page, err)
	}
	if fv.calls != 1 || len(fv.ids) != 3 || fv.facility != facA {
		t.Fatalf("lookups: calls=%d ids=%d facility=%s (want one batched call for the 3 rows of facility A)", fv.calls, len(fv.ids), fv.facility)
	}
	if page.Visits[ids[0]].LastVisitDate != "2026-11-10" || page.Visits[ids[0]].NextAppointmentAt == nil {
		t.Fatalf("visits not passed through: %+v", page.Visits)
	}
	// An empty page asks nothing; a failing source fails the list instead of silently dropping the column.
	fv.calls = 0
	if _, err := svc.List(ctx, who(facB, "staff"), "", nil, 3); err != nil || fv.calls != 0 {
		t.Fatalf("empty page: calls=%d %v", fv.calls, err)
	}
	fv.err = errors.New("appointments down")
	if _, err := svc.List(ctx, who(facA, "staff"), "", nil, 3); err == nil {
		t.Fatal("a failing visits source must fail the list")
	}
}

func TestList_WithoutVisitsSource(t *testing.T) {
	e := newEnv()
	if _, err := e.svc.Create(context.Background(), who(facA, "staff"), adult()); err != nil {
		t.Fatal(err)
	}
	page, err := e.svc.List(context.Background(), who(facA, "staff"), "", nil, 10)
	if err != nil || page.Visits != nil || len(page.Patients) != 1 {
		t.Fatalf("%+v %v", page, err)
	}
}
