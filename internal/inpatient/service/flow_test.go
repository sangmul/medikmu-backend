package service

import (
	"context"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

type flowStore struct {
	domain.AdmissionStore
	days []domain.FlowDay
	tz   string
}

func (f *flowStore) Flow(_ context.Context, _ string, _, _ time.Time, tz string) ([]domain.FlowDay, error) {
	f.tz = tz
	return f.days, nil
}

func TestFlowFillsQuietDays(t *testing.T) {
	loc := time.FixedZone("WIT", 9*3600)
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, loc)
	st := &flowStore{days: []domain.FlowDay{{Date: "2026-12-02", Admitted: 2, Discharged: 1}, {Date: "2026-12-04", Discharged: 3}}}
	s := &Service{adm: st}
	got, err := s.Flow(context.Background(), "fac", from, from.AddDate(0, 0, 4), loc)
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.FlowDay{{Date: "2026-12-01"}, {Date: "2026-12-02", Admitted: 2, Discharged: 1}, {Date: "2026-12-03"}, {Date: "2026-12-04", Discharged: 3}}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("day %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if st.tz != "WIT" { // FixedZone name; real zones pass their IANA name
		t.Fatalf("tz = %q", st.tz)
	}
}
