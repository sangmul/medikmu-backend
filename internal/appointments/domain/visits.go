package domain

import (
	"context"
	"slices"
	"time"
)

// Role rules of the visit workflow (the web app's buttons).

// CanCall reports whether a role may call patients into the room: not the front desk.
func CanCall(role string) bool { return role == roleAdmin || role == roleDoctor || role == roleNurse }

// CanComplete reports whether a role may complete a visit: the doctor and the admin, never the nurse.
func CanComplete(role string) bool { return role == roleAdmin || role == roleDoctor }

// CanCorrectStatus reports whether a role may use the generic status endpoint: admin, front desk, and a doctor for own visits.
func CanCorrectStatus(role string) bool {
	return role == roleAdmin || role == roleStaff || role == roleDoctor
}

// CanConfigureCalls reports whether a role may change the facility call settings.
func CanConfigureCalls(role string) bool { return role == roleAdmin }

// transitions is the visit state machine (docs/design/appointments.md section 4).
var transitions = map[string][]string{
	StatusBooked:      {StatusWaiting, StatusCancelled, StatusNoShow},
	StatusWaiting:     {StatusInRoom, StatusBooked, StatusCancelled},
	StatusInRoom:      {StatusAtLab, StatusDone, StatusWaiting},
	StatusAtLab:       {StatusBackFromLab, StatusInRoom, StatusDone},
	StatusBackFromLab: {StatusInRoom, StatusDone},
	StatusDone:        nil,
	StatusCancelled:   nil,
	StatusNoShow:      nil,
}

// CanTransition reports whether the status may change from one value to the other. Staying in the same status is
// not a transition (calling a patient who is already in the room is handled by the call use case).
func CanTransition(from, to string) bool { return slices.Contains(transitions[from], to) }

// The dedicated visit actions have their own sources. They are the transitions above plus the shortcuts of the web app:
// a patient can be completed straight from waiting, and called again while in the room.
var (
	CallFrom        = []string{StatusWaiting, StatusBackFromLab, StatusAtLab, StatusInRoom} // in_room: call again
	BackFromLabFrom = []string{StatusAtLab}
	CompleteFrom    = []string{StatusInRoom, StatusWaiting, StatusAtLab, StatusBackFromLab}
)

// Sources lists the statuses from which the status may become to.
func Sources(to string) []string {
	var out []string
	for _, from := range Statuses {
		if CanTransition(from, to) {
			out = append(out, from)
		}
	}
	return out
}

// Transition is one atomic status change.
type Transition struct {
	From      []string // the change applies only if the current status is one of these
	To        string
	ActorID   string
	At        time.Time
	PatientID string // link this patient (check-in of a booking without one)
	Reason    string // stored with the status event; the cancel reason for cancelled
	// Unlinked allows moving a booking without a linked patient to waiting (the patient app's check-in: the front desk
	// links the patients row on arrival).
	Unlinked bool
	// Call marks a call: it sets called_at, increments call_count and assigns the next call_seq of the facility.
	// Calling a visit that is already in_room is a Call with From and To both in_room.
	Call bool
}

// Call settings.
const (
	DefaultSpeechTemplate = "Pasien atas nama {nama}, silakan masuk ke {ruang}, {dokter}."
	DefaultScreenTemplate = "Silakan masuk ke {ruang}, {dokter}"
	DefaultRoom           = "ruang praktik"
	DefaultRepeat         = 2
	MaxTemplateRunes      = 300
	MaxRoomRunes          = 50
)

// CallSettings are the facility's announcement templates (variables {nama}, {dokter}, {ruang}).
type CallSettings struct {
	SpeechTemplate string
	ScreenTemplate string
	Room           string
	Repeat         int
}

// DefaultCallSettings returns the settings used until an admin saves their own.
func DefaultCallSettings() CallSettings {
	return CallSettings{SpeechTemplate: DefaultSpeechTemplate, ScreenTemplate: DefaultScreenTemplate, Room: DefaultRoom, Repeat: DefaultRepeat}
}

// VisitVitals is the vitals badge of a visit (full vitals belong to the records module).
type VisitVitals struct {
	Recorded   bool
	WeightKg   *float64
	MeasuredAt *time.Time
	MeasuredBy string
}

// VisitLabs counts the lab orders of a visit.
type VisitLabs struct{ Pending, Total int }

// VisitExtra is what other modules know about a visit.
type VisitExtra struct {
	Vitals VisitVitals
	Labs   VisitLabs
}

// VisitExtras is the consumer-side port to the records and labs modules (implemented in cmd/api/main.go once those
// modules exist). It is optional; without it every visit shows no vitals and no lab orders. One call for the whole
// list (no N+1); visits without data are absent from the map.
type VisitExtras interface {
	VisitExtras(ctx context.Context, facilityID string, appointmentIDs []string) (map[string]VisitExtra, error)
}
