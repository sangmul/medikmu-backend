package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Discharge and billing errors.
var (
	ErrSummarySigned      = errors.New("summary signed")
	ErrAlreadySigned      = errors.New("already signed")
	ErrSummaryNotSigned   = errors.New("summary not signed")
	ErrMedsNotPrepared    = errors.New("meds not prepared")
	ErrFollowUpNotFuture  = errors.New("follow-up not in the future")
	ErrDischargeNotSigned = errors.New("discharge not signed")
	ErrBillClosed         = errors.New("bill closed")
)

// DischargeIncompleteError names the first summary field shorter than three characters.
type DischargeIncompleteError struct{ Field string }

func (e *DischargeIncompleteError) Error() string { return "discharge incomplete: " + e.Field }

// DischargeBlockedError lists the labels of the required checklist items not done.
type DischargeBlockedError struct{ Blockers []string }

func (e *DischargeBlockedError) Error() string { return "discharge blocked" }

// HomeMed is a medicine the patient takes home (free text until the pharmacy dispenses at discharge).
type HomeMed struct {
	Name, Instruction, Qty string
}

// Stamp is who did a step and when.
type Stamp struct {
	At time.Time
	By string
}

// FollowUp is the control visit.
type FollowUp struct {
	At       time.Time
	DoctorID string
	Doctor   string
	Note     string
}

// DischargeFile is the discharge sub-document of an admission.
type DischargeFile struct {
	Exists                                            bool
	Diagnosis, Condition, Done, Advice                string
	HomeMeds                                          []HomeMed
	FollowUp                                          *FollowUp
	Signed, MedsPrepared, Explained, Belongings, Left *Stamp
}

// Discharge limits.
const (
	MaxSummaryText = 2000
	MaxHomeMeds    = 30
)

// Steps a nurse or pharmacist ticks.
const (
	StepMedsPrepared = "meds_prepared"
	StepExplained    = "explained"
	StepBelongings   = "belongings"
)

// ValidStep reports whether s is a tickable step.
func ValidStep(s string) bool {
	return s == StepMedsPrepared || s == StepExplained || s == StepBelongings
}

// StepLabel is the checklist label of a step, used in the "Undone" event.
func StepLabel(step string) string {
	switch step {
	case StepMedsPrepared:
		return "Medicines for home prepared"
	case StepExplained:
		return "Nurse explained the medicines"
	}
	return "Belongings and wristband returned"
}

// ChecklistItem is one line of the discharge checklist.
type ChecklistItem struct {
	ID, Label, Note string
	Done, Required  bool
}

// Checklist computes the checklist from the file and whether the bill is settled (nothing left to pay).
func Checklist(f DischargeFile, billSettled bool, loc *time.Location) []ChecklistItem {
	stamp := func(s *Stamp, fallback string) string {
		if s == nil {
			return fallback
		}
		return fmt.Sprintf("%s · %s.", s.At.In(loc).Format("15:04"), s.By)
	}
	follow := ChecklistItem{ID: "followup", Label: "Control visit booked", Note: "Optional: book a control visit."}
	if f.FollowUp != nil {
		follow.Done, follow.Note = true, f.FollowUp.At.In(loc).Format("2006-01-02 15:04")
	}
	bill := ChecklistItem{ID: "bill", Label: "Bill settled", Required: true, Done: billSettled, Note: "There is an amount left to pay at the cashier."}
	if billSettled {
		bill.Note = "Nothing left to pay."
	}
	return []ChecklistItem{
		{ID: "signed", Label: "Doctor signed the discharge", Required: true, Done: f.Signed != nil, Note: stamp(f.Signed, "The doctor signs the summary when it is complete.")},
		{ID: "meds", Label: "Medicines for home prepared", Required: true, Done: f.MedsPrepared != nil, Note: stamp(f.MedsPrepared, "Pharmacy prepares them after the doctor signs.")},
		{ID: "explained", Label: "Nurse explained the medicines", Required: true, Done: f.Explained != nil, Note: stamp(f.Explained, "Patient or family says it back.")},
		follow,
		bill,
		{ID: "belongings", Label: "Belongings and wristband returned", Required: true, Done: f.Belongings != nil, Note: stamp(f.Belongings, "Nurse ticks when done.")},
	}
}

// Blockers returns the labels of the required items not done, in checklist order.
func Blockers(items []ChecklistItem) []string {
	out := []string{}
	for _, it := range items {
		if it.Required && !it.Done {
			out = append(out, it.Label)
		}
	}
	return out
}

// LeaveNote is the admission's discharge_note: the condition and, when booked, the control visit.
func LeaveNote(f DischargeFile, loc *time.Location) string {
	note := strings.TrimRight(strings.TrimSpace(f.Condition), ".") + "."
	if f.FollowUp != nil {
		note += " Control visit " + f.FollowUp.At.In(loc).Format("2006-01-02 15:04") + "."
	}
	return note
}

// SummaryField returns the first of diagnosis, condition, done and advice shorter than three characters, or "".
func (f DischargeFile) SummaryField() string {
	for _, x := range []struct{ k, v string }{{"diagnosis", f.Diagnosis}, {"condition", f.Condition}, {"done", f.Done}, {"advice", f.Advice}} {
		if len([]rune(strings.TrimSpace(x.v))) < 3 {
			return x.k
		}
	}
	return ""
}

// DischargeSave is PUT /discharge. Nil fields are left alone. QtyOnly (nurse, pharmacist) means only HomeMeds[].Qty may change.
type DischargeSave struct {
	Diagnosis, Condition, Done, Advice *string
	HomeMeds                           *[]HomeMed
	QtyOnly                            bool
}

// ServicePrice is a ward service with its sample price.
type ServicePrice struct {
	Code, Label, Kind string
	Amount            int64
}

// Service price codes the charges use.
const (
	PriceRoomDay     = "room_day"
	PriceDoctorRound = "doctor_round"
)

// ServicePrices is the catalogue of sample amounts (rupiah). The cashier may change a line when charging.
var ServicePrices = []ServicePrice{
	{PriceRoomDay, "Room and nursing care, per day", "other", 350_000},
	{PriceDoctorRound, "Doctor round (visite)", "consultation", 150_000},
	{"oxygen_hour", "Oxygen, per hour", "other", 60_000},
	{"iv_line", "IV line and infusion", "other", 90_000},
	{"nebulizer", "Nebulizer", "other", 80_000},
	{"chest_xray", "Chest X-ray", "lab", 180_000},
	{"cbc", "Complete blood count", "lab", 95_000},
	{"wound_care", "Wound care", "other", 200_000},
}

// PriceOf returns the amount of a service code.
func PriceOf(code string) int64 {
	for _, p := range ServicePrices {
		if p.Code == code {
			return p.Amount
		}
	}
	return 0
}

// BillLine is a line of the stay's bill.
type BillLine struct {
	ID, Kind, Label, Ref, Date string
	Amount                     int64
	Covered                    bool
}

// BillInfo is the stay's bill as the inpatient module sees it.
type BillInfo struct {
	ID, Number, Status      string
	BPJS                    bool
	Lines                   []BillLine
	Total, Covered, Payable int64
}

// Settled reports that nothing is left to pay: the bill is paid or its payable amount is zero.
func (b BillInfo) Settled() bool { return b.Status == "paid" || b.Payable == 0 }

// ChargeLine is a charge to add to the stay's bill. SourceID (optional) makes a repeat add nothing.
type ChargeLine struct {
	Kind, Label, Ref, Date, SourceID string
	Amount                           int64
}

// Billing is the port to the billing module: the bill of an admission, opened by its first charge.
type Billing interface {
	// Bill returns the admission's bill (ok false when none was opened).
	Bill(ctx context.Context, facilityID, admissionID string) (BillInfo, bool, error)
	// Charge opens the bill when needed and adds the lines; added counts the new ones. ErrBillClosed when the bill is paid.
	Charge(ctx context.Context, a Actor, adm Admission, lines []ChargeLine) (BillInfo, int, error)
}

// Actor is who performs an action, as the adapters need it for audit and permission.
type Actor struct{ UserID, FacilityID, Role string }

// Profile is the letterhead of a facility.
type Profile struct{ Name, Address, Phone string }

// DischargeStore is the part of the admission store that holds the discharge file.
type DischargeStore interface {
	Discharge(ctx context.Context, facilityID, id string) (DischargeFile, error)
	SaveDischarge(ctx context.Context, facilityID, id string, in DischargeSave, now time.Time) (DischargeFile, error)
	SignDischarge(ctx context.Context, facilityID, id, byName string, now time.Time) (DischargeFile, error)
	TickStep(ctx context.Context, facilityID, id, step string, on bool, byName string, now time.Time) (DischargeFile, error)
	SetFollowUp(ctx context.Context, facilityID, id string, f FollowUp, byName string, now time.Time) (DischargeFile, error)
	// Leave closes the stay atomically after checking the checklist under the row lock; billSettled comes from billing.
	Leave(ctx context.Context, facilityID, id, byName string, billSettled bool, loc *time.Location, now time.Time) (Admission, error)
	SetChargedDays(ctx context.Context, facilityID, id string, days int) error
}
