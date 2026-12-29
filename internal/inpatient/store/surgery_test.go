package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

func (f fixture) booking(room int, start time.Time, minutes int) domain.NewSurgery {
	return domain.NewSurgery{PatientName: "Aisyah", Age: "4 years", Operation: "Appendectomy", SurgeonID: f.doc, Surgeon: "dr. Rina", AnaesthetistID: f.doc, Anaesthetist: "dr. Rina",
		Anaesthesia: "general", ASA: 2, Room: room, Start: start, Minutes: minutes, CreatedBy: f.doc}
}

func TestSurgeryRoomOverlap(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 23, 2, 0, 0, 0, time.UTC)
	first, err := f.st.BookSurgery(ctx, f.fac, f.booking(1, t0, 90))
	if err != nil || first.Status != domain.SurgeryPlanned || !first.End.Equal(t0.Add(90*time.Minute)) {
		t.Fatalf("first = %+v err=%v", first, err)
	}
	var busy *domain.RoomBusyError
	if _, err := f.st.BookSurgery(ctx, f.fac, f.booking(1, t0.Add(60*time.Minute), 30)); !errors.As(err, &busy) || busy.Room != 1 || busy.PatientName != "Aisyah" || !busy.From.Equal(t0) {
		t.Fatalf("overlap = %v", err)
	}
	// Touching ends are fine, another room is fine, another facility is fine.
	if _, err := f.st.BookSurgery(ctx, f.fac, f.booking(1, t0.Add(90*time.Minute), 30)); err != nil {
		t.Fatalf("back to back: %v", err)
	}
	if _, err := f.st.BookSurgery(ctx, f.fac, f.booking(2, t0, 90)); err != nil {
		t.Fatalf("other room: %v", err)
	}
	// A refused case never blocks the room, and a cancelled case frees it.
	refused := f.booking(1, t0, 90)
	refused.RefusedCode = domain.RefusedASATooHigh
	if c, err := f.st.BookSurgery(ctx, f.fac, refused); err != nil || c.Status != domain.SurgeryRefused {
		t.Fatalf("refused case: %+v err=%v", c, err)
	}
	if _, err := f.st.CancelSurgery(ctx, f.fac, first.ID, "Patient has fever"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.BookSurgery(ctx, f.fac, f.booking(1, t0, 60)); err != nil {
		t.Fatalf("after cancel: %v", err)
	}
}

func TestSurgeryRoomOverlapRace(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 24, 2, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, busy := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := f.st.BookSurgery(ctx, f.fac, f.booking(1, t0.Add(time.Duration(i)*5*time.Minute), 60))
			var b *domain.RoomBusyError
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.As(err, &b):
				busy++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if ok != 1 || busy != 7 {
		t.Fatalf("ok=%d busy=%d, want 1 and 7", ok, busy)
	}
}

func TestSurgeryLifecycle(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	now := time.Now()
	t0 := now.Add(24 * time.Hour)
	c, _ := f.st.BookSurgery(ctx, f.fac, f.booking(1, t0, 60))
	var inc *domain.ChecklistIncompleteError
	if _, err := f.st.StartSurgery(ctx, f.fac, c.ID, now); !errors.As(err, &inc) || inc.Done != 0 || inc.Total != 7 {
		t.Fatalf("start with no checks: %v", err)
	}
	for i, item := range domain.ChecklistItems[:6] {
		got, err := f.st.TickCheck(ctx, f.fac, c.ID, item, true, "Ns. Wulan", "ok", now)
		if err != nil || got.Progress() != i+1 || got.Checks[item].By != "Ns. Wulan" {
			t.Fatalf("tick %s = %+v err=%v", item, got, err)
		}
	}
	if _, err := f.st.StartSurgery(ctx, f.fac, c.ID, now); !errors.As(err, &inc) || inc.Done != 6 {
		t.Fatalf("start with 6/7: %v", err)
	}
	// Unticking clears the item; ticking again restores it.
	if got, _ := f.st.TickCheck(ctx, f.fac, c.ID, "consent", false, "Ns. Wulan", "", now); got.Progress() != 5 {
		t.Fatalf("untick: %d", got.Progress())
	}
	for _, item := range []string{"consent", "sterile"} {
		_, _ = f.st.TickCheck(ctx, f.fac, c.ID, item, true, "Ns. Wulan", "", now)
	}
	if _, err := f.st.FinishSurgery(ctx, f.fac, c.ID, now); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("finish before start: %v", err)
	}
	started, err := f.st.StartSurgery(ctx, f.fac, c.ID, now)
	if err != nil || started.Status != domain.SurgeryInProgress || started.StartedAt == nil {
		t.Fatalf("start = %+v err=%v", started, err)
	}
	if _, err := f.st.TickCheck(ctx, f.fac, c.ID, "consent", false, "x", "", now); !errors.Is(err, domain.ErrChecklistClosed) {
		t.Fatalf("tick after start: %v", err)
	}
	if _, err := f.st.CancelSurgery(ctx, f.fac, c.ID, "changed my mind"); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("cancel in progress: %v", err)
	}
	if got, err := f.st.SetTeam(ctx, f.fac, c.ID, "Ns. Rina", "Ns. Tia"); err != nil || got.Scrub != "Ns. Rina" || got.Circulating != "Ns. Tia" {
		t.Fatalf("team = %+v err=%v", got, err)
	}
	done, err := f.st.FinishSurgery(ctx, f.fac, c.ID, now)
	if err != nil || done.Status != domain.SurgeryDone || done.DoneAt == nil {
		t.Fatalf("finish = %+v err=%v", done, err)
	}
	if _, err := f.st.SetTeam(ctx, f.fac, c.ID, "a", "b"); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("team after done: %v", err)
	}
}

func TestSurgeryRoomInUse(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	now := time.Now()
	a, _ := f.st.BookSurgery(ctx, f.fac, f.booking(1, now.Add(2*time.Hour), 60))
	b, _ := f.st.BookSurgery(ctx, f.fac, f.booking(1, now.Add(4*time.Hour), 60))
	for _, c := range []domain.Surgery{a, b} {
		for _, item := range domain.ChecklistItems {
			_, _ = f.st.TickCheck(ctx, f.fac, c.ID, item, true, "Ns. Wulan", "", now)
		}
	}
	if _, err := f.st.StartSurgery(ctx, f.fac, a.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.StartSurgery(ctx, f.fac, b.ID, now); !errors.Is(err, domain.ErrRoomInUse) {
		t.Fatalf("second case in the same room: %v", err)
	}
}

func TestSurgeryIsolationAndList(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	now := time.Date(2026, 10, 22, 8, 0, 0, 0, time.UTC)
	c, _ := f.st.BookSurgery(ctx, f.fac, f.booking(1, now.Add(24*time.Hour), 60))
	for _, call := range map[string]func() error{
		"get":    func() error { _, err := f.st.Surgery(ctx, f.other, c.ID); return err },
		"tick":   func() error { _, err := f.st.TickCheck(ctx, f.other, c.ID, "consent", true, "x", "", now); return err },
		"start":  func() error { _, err := f.st.StartSurgery(ctx, f.other, c.ID, now); return err },
		"cancel": func() error { _, err := f.st.CancelSurgery(ctx, f.other, c.ID, "reason"); return err },
		"team":   func() error { _, err := f.st.SetTeam(ctx, f.other, c.ID, "a", "b"); return err },
	} {
		if err := call(); !errors.Is(err, domain.ErrSurgeryNotFound) {
			t.Errorf("foreign facility: %v", err)
		}
	}
	if list, _, _ := f.st.ListSurgeries(ctx, f.other, domain.SurgeryFilter{Limit: 10}, time.UTC); len(list) != 0 {
		t.Fatalf("other facility sees %d", len(list))
	}
	for i := 1; i <= 3; i++ {
		_, _ = f.st.BookSurgery(ctx, f.fac, f.booking(2, now.Add(time.Duration(24+i*3)*time.Hour), 60))
	}
	page, next, err := f.st.ListSurgeries(ctx, f.fac, domain.SurgeryFilter{Limit: 2}, time.UTC)
	if err != nil || len(page) != 2 || next == "" || !page[0].Start.Before(page[1].Start) {
		t.Fatalf("page 1 = %d next=%q err=%v", len(page), next, err)
	}
	page2, next2, _ := f.st.ListSurgeries(ctx, f.fac, domain.SurgeryFilter{Limit: 2, Cursor: next}, time.UTC)
	if len(page2) != 2 || next2 != "" {
		t.Fatalf("page 2 = %d next=%q", len(page2), next2)
	}
	if byRoom, _, _ := f.st.ListSurgeries(ctx, f.fac, domain.SurgeryFilter{Limit: 10, Room: 1}, time.UTC); len(byRoom) != 1 {
		t.Fatalf("room filter = %d", len(byRoom))
	}
	if byDate, _, _ := f.st.ListSurgeries(ctx, f.fac, domain.SurgeryFilter{Limit: 10, Date: "2026-10-23"}, time.UTC); len(byDate) != 4 {
		t.Fatalf("date filter = %d", len(byDate))
	}
	nc, err := f.st.NextSurgery(ctx, f.fac, now)
	if err != nil || nc == nil || nc.ID != c.ID {
		t.Fatalf("next case = %+v err=%v", nc, err)
	}
}
