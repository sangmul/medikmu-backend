package main

import (
	"context"
	"log/slog"
	"sort"
	"time"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	notificationsservice "github.com/sangmul/medikmu-backend/internal/notifications/service"
	patientviewservice "github.com/sangmul/medikmu-backend/internal/patientview/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

type homeBookings interface {
	ListBookings(ctx context.Context, who authctx.Principal, q appointmentsservice.BookingQuery) (appointmentsservice.BookingPage, error)
}

type homePrescriptions interface {
	Prescriptions(ctx context.Context, who authctx.Principal, q patientviewservice.RxQuery) (patientviewservice.RxPage, error)
}

// homeSource fills the patient app's home summary (GET /me/home) from the bookings and the patient view. It reads
// through those modules' services, so their ownership checks and audit rows apply. A source that fails is logged by id
// and skipped: a summary with one part missing is more useful than no home screen.
type homeSource struct {
	bookings      homeBookings
	prescriptions homePrescriptions
}

func (h homeSource) Contribute(ctx context.Context, userID, familyMemberID string, home *notificationsservice.Home) error {
	who := authctx.Principal{UserID: userID}
	if h.bookings != nil {
		if v, ok := h.nextVisit(ctx, who, familyMemberID); ok {
			home.NextVisit = v
		}
	}
	if h.prescriptions != nil {
		home.Attention = append(home.Attention, h.readyPrescriptions(ctx, who, familyMemberID)...)
	}
	return nil
}

func (h homeSource) nextVisit(ctx context.Context, who authctx.Principal, memberID string) (map[string]any, bool) {
	page, err := h.bookings.ListBookings(ctx, who, appointmentsservice.BookingQuery{Scope: "upcoming", FamilyMemberID: memberID, Limit: 20})
	if err != nil {
		slog.Warn("home: next visit", "family_member_id", memberID, "error", err)
		return nil, false
	}
	rows := page.Bookings
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Appointment.StartsAt.Before(rows[j].Appointment.StartsAt) })
	for _, b := range rows {
		switch b.Status {
		case "confirmed", "checked_in", "in_progress":
			return map[string]any{
				"id":            b.Appointment.ID,
				"starts_at":     b.Appointment.StartsAt.UTC().Format(time.RFC3339),
				"reason":        b.Appointment.Reason,
				"doctor_name":   b.Doctor.Name,
				"clinic_name":   b.Doctor.Facility.Name,
				"status":        b.Status,
				"visit_type":    visitTypeWire(b.Appointment.VisitType),
				"check_in_open": b.CheckInOpen,
			}, true
		}
	}
	return nil, false
}

func (h homeSource) readyPrescriptions(ctx context.Context, who authctx.Principal, memberID string) []map[string]any {
	page, err := h.prescriptions.Prescriptions(ctx, who, patientviewservice.RxQuery{FamilyMemberID: memberID, Status: "active", Limit: 20})
	if err != nil {
		slog.Warn("home: prescriptions", "family_member_id", memberID, "error", err)
		return nil
	}
	var out []map[string]any
	for _, rx := range page.Rows {
		if rx.Status != "ready_to_collect" {
			continue
		}
		pharmacy := ""
		if rx.Pharmacy != nil {
			pharmacy = rx.Pharmacy.Name
		}
		out = append(out, map[string]any{
			"kind": "medicine", "title": "Resep " + rx.Number + " siap diambil", "subtitle": pharmacy,
			"badge": "Siap diambil", "tone": "success", "ref_id": rx.ID,
		})
	}
	return out
}

// visitTypeWire is the visit type as the bookings API spells it.
func visitTypeWire(v string) string {
	if v == appointmentsdomain.VisitVideo {
		return "video"
	}
	return "in_person"
}
