package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
	"github.com/sangmul/medikmu-backend/internal/records/service"
)

type fakeLabChart struct {
	recent  []domain.LabBrief
	pending int
	err     error
	asked   int // the limit asked for
}

func (f *fakeLabChart) RecentLabs(_ context.Context, _, _ string, limit int) ([]domain.LabBrief, error) {
	f.asked = limit
	return f.recent, f.err
}

func (f *fakeLabChart) PendingLabs(context.Context, string, string) (int, error) {
	return f.pending, f.err
}

func TestChartSummaryLabs(t *testing.T) {
	e := newNotesEnv(t)
	ctx := t.Context()

	// Without the labs port: none and zero.
	c, err := e.svc.ChartSummary(ctx, doctor, patKen)
	if err != nil || c.RecentLabs == nil || len(c.RecentLabs) != 0 || c.PendingLabs != 0 {
		t.Fatalf("without labs: %+v %v", c, err)
	}

	labs := &fakeLabChart{recent: []domain.LabBrief{{ResultID: "r1", TestCode: "CBC", TestName: "Complete blood count", Date: "2026-12-02", Flag: "abnormal"}}, pending: 2}
	e.svc = service.New(e.store, e.au, e.visits, e.patient, service.WithDoctors(e.doctors), service.WithLabChart(labs), service.WithClock(func() time.Time { return *e.clock }))
	c, err = e.svc.ChartSummary(ctx, doctor, patKen)
	if err != nil || len(c.RecentLabs) != 1 || c.RecentLabs[0].TestCode != "CBC" || c.PendingLabs != 2 || labs.asked != domain.ChartRecentLabs {
		t.Fatalf("with labs: %+v %v (asked %d)", c, err, labs.asked)
	}
	// A failing port fails the summary: no half-true chart.
	labs.err = errors.New("labs down")
	if _, err := e.svc.ChartSummary(ctx, doctor, patKen); err == nil {
		t.Error("summary returned although the labs port failed")
	}
}
