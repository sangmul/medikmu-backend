package service

import (
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/dashboard/domain"
)

func TestChooseView(t *testing.T) {
	for _, c := range []struct {
		role, kind, asked, want string
		err                     error
	}{
		{"doctor", "clinic", "", "doctor", nil},
		{"doctor", "clinic", "doctor", "doctor", nil},
		{"doctor", "clinic", "queue", "", domain.ErrForbidden},
		{"nurse", "clinic", "", "queue", nil},
		{"staff", "clinic", "queue", "queue", nil},
		{"staff", "clinic", "doctor", "", domain.ErrForbidden},
		{"admin", "clinic", "", "clinic", nil},
		{"admin", "solo_doctor", "", "doctor", nil},
		{"admin", "solo_doctor", "doctor", "doctor", nil},
		{"admin", "solo_doctor", "clinic", "clinic", nil},
		{"admin", "solo_doctor", "queue", "queue", nil},
		{"admin", "solo_doctor", "pharmacy", "", domain.ErrForbidden},
		{"admin", "hospital", "", "hospital", nil},
		{"admin", "pharmacy", "", "pharmacy", nil},
		{"admin", "clinic", "doctor", "doctor", nil},
		{"admin", "clinic", "queue", "queue", nil},
		{"admin", "clinic", "pharmacy", "", domain.ErrForbidden},
		{"admin", "clinic", "hospital", "", domain.ErrForbidden},
		{"pharmacist", "pharmacy", "", "pharmacy", nil},
		{"pharmacist", "clinic", "clinic", "", domain.ErrForbidden},
		{"finance", "clinic", "", "", domain.ErrForbidden},
		{"finance", "clinic", "queue", "", domain.ErrForbidden},
	} {
		got, err := chooseView(c.role, c.kind, c.asked)
		if got != c.want || !errors.Is(err, c.err) {
			t.Errorf("chooseView(%s, %s, %q) = %q, %v; want %q, %v", c.role, c.kind, c.asked, got, err, c.want, c.err)
		}
	}
	var ve *domain.ValidationError
	if _, err := chooseView("admin", "clinic", "nonsense"); !errors.As(err, &ve) || ve.Fields["view"] == "" {
		t.Errorf("unknown view: %v", err)
	}
}

func TestLoadPctAndState(t *testing.T) {
	for _, c := range []struct{ waiting, doctors, want int }{{0, 0, 0}, {1, 0, 20}, {2, 1, 40}, {5, 1, 100}, {9, 1, 100}, {5, 2, 50}, {3, 2, 30}} {
		if got := LoadPct(c.waiting, c.doctors); got != c.want {
			t.Errorf("LoadPct(%d, %d) = %d, want %d", c.waiting, c.doctors, got, c.want)
		}
	}
	for want, d := range map[string]domain.DoctorDay{
		"in_room":   {HasHours: true, InHours: true, InRoom: true},
		"off_today": {HasHours: false},
		"break":     {HasHours: true, InGap: true},
		"waiting":   {HasHours: true, InHours: true},
	} {
		if got := State(d); got != want {
			t.Errorf("State(%+v) = %s, want %s", d, got, want)
		}
	}
	if got := State(domain.DoctorDay{HasHours: true, OnLeave: true, InHours: true}); got != "off_today" {
		t.Errorf("on leave: %s", got)
	}
	if got := State(domain.DoctorDay{HasHours: true, InRoom: true, OnLeave: true}); got != "in_room" {
		t.Errorf("a doctor with a patient in the room is in the room: %s", got)
	}
}

func TestWindowShiftKeepsLocalMidnight(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Makassar")
	from := time.Date(2026, 12, 2, 0, 0, 0, 0, loc)
	w := domain.Window{Date: "2026-12-02", From: from, To: from.AddDate(0, 0, 1), Loc: loc, Now: from.Add(10 * time.Hour)}
	last := w.Shift(-7)
	if last.Date != "2026-11-25" || !last.From.Equal(time.Date(2026, 11, 25, 0, 0, 0, 0, loc)) || last.To.Sub(last.From) != 24*time.Hour {
		t.Errorf("shifted: %+v", last)
	}
}

func TestPct(t *testing.T) {
	if pct(5, 0) != nil {
		t.Error("no data last week is null")
	}
	if got := pct(112, 100); got != 12 {
		t.Errorf("pct = %v", got)
	}
	if got := pct(50, 100); got != -50 {
		t.Errorf("a fall is negative: %v", got)
	}
}
