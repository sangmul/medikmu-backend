package appointmentshttp

import (
	"testing"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/appointments/service"
)

// The list row carries the patient's free-text reason next to the label.
func TestSummaryCarriesReasonNote(t *testing.T) {
	v := service.BookingView{Appointment: domain.Appointment{Reason: "Vaccination", ReasonNote: "MR dose 2"}}
	s := summaryOf(v)
	if s.Reason != "Vaccination" || s.ReasonNote != "MR dose 2" {
		t.Errorf("summary: %+v", s)
	}
}
