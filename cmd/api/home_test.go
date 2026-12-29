package main

import (
	"context"
	"errors"
	"testing"
	"time"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	notificationsservice "github.com/sangmul/medikmu-backend/internal/notifications/service"
	patientviewdomain "github.com/sangmul/medikmu-backend/internal/patientview/domain"
	patientviewservice "github.com/sangmul/medikmu-backend/internal/patientview/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

type fakeBookings struct {
	page appointmentsservice.BookingPage
	err  error
	q    appointmentsservice.BookingQuery
}

func (f *fakeBookings) ListBookings(_ context.Context, _ authctx.Principal, q appointmentsservice.BookingQuery) (appointmentsservice.BookingPage, error) {
	f.q = q
	return f.page, f.err
}

type fakeRx struct {
	page patientviewservice.RxPage
	err  error
}

func (f fakeRx) Prescriptions(context.Context, authctx.Principal, patientviewservice.RxQuery) (patientviewservice.RxPage, error) {
	return f.page, f.err
}

func booking(id, status string, at time.Time) appointmentsservice.BookingView {
	return appointmentsservice.BookingView{Status: status, Appointment: appointmentsdomain.Appointment{ID: id, StartsAt: at, Reason: "Sakit"}}
}

func TestHomeSource(t *testing.T) {
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	ready := patientviewservice.RxView{Rx: patientviewdomain.Rx{ID: "rx1", Number: "RX-26-000003", Pharmacy: &patientviewdomain.Pharmacy{Name: "Apotek Uji 5"}}, Status: "ready_to_collect"}
	issued := patientviewservice.RxView{Rx: patientviewdomain.Rx{ID: "rx2", Number: "RX-26-000004"}, Status: "issued"}

	tests := []struct {
		name       string
		bookings   *fakeBookings
		rx         fakeRx
		wantVisit  string // appointment id, "" for none
		wantAttend []string
	}{
		{"earliest live booking wins, cancelled ones are skipped",
			&fakeBookings{page: appointmentsservice.BookingPage{Bookings: []appointmentsservice.BookingView{
				booking("late", "confirmed", now.Add(48*time.Hour)), booking("gone", "cancelled", now.Add(time.Hour)), booking("soon", "checked_in", now.Add(2*time.Hour))}}},
			fakeRx{}, "soon", nil},
		{"only a prescription that is ready to collect needs attention",
			&fakeBookings{}, fakeRx{page: patientviewservice.RxPage{Rows: []patientviewservice.RxView{issued, ready}}}, "", []string{"rx1"}},
		{"a failing source is skipped, the other still contributes",
			&fakeBookings{err: errors.New("db down")}, fakeRx{page: patientviewservice.RxPage{Rows: []patientviewservice.RxView{ready}}}, "", []string{"rx1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := notificationsservice.Home{Attention: []map[string]any{}}
			src := homeSource{bookings: tt.bookings, prescriptions: tt.rx}
			if err := src.Contribute(context.Background(), "u1", "m1", &h); err != nil {
				t.Fatalf("Contribute: %v", err)
			}
			if tt.bookings.q.Scope != "upcoming" || tt.bookings.q.FamilyMemberID != "m1" {
				t.Errorf("query = %+v", tt.bookings.q)
			}
			switch {
			case tt.wantVisit == "" && h.NextVisit != nil:
				t.Errorf("next visit = %v, want none", h.NextVisit)
			case tt.wantVisit != "" && (h.NextVisit == nil || h.NextVisit["id"] != tt.wantVisit):
				t.Errorf("next visit = %v, want %s", h.NextVisit, tt.wantVisit)
			}
			var got []string
			for _, a := range h.Attention {
				got = append(got, a["ref_id"].(string))
			}
			if len(got) != len(tt.wantAttend) || (len(got) > 0 && got[0] != tt.wantAttend[0]) {
				t.Errorf("attention = %v, want %v", got, tt.wantAttend)
			}
		})
	}
}
