package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// ErrBookingsDown is returned when the booking flow is not wired (no directory or family connection).
var ErrBookingsDown = errors.New("bookings are not available")

// --- the patient app's bookings (#27) ---
//
// A booking is an appointments row with source "booking". These methods are for a signed-in account without an active
// facility (the patient app): they never use a facility role, and every read and write is scoped to the account that made
// the booking (another account's booking is "not found").

func (s *Service) patientOnly(who authctx.Principal) error {
	if who.UserID == "" || who.HasFacility() {
		return domain.ErrForbidden
	}
	if s.dir == nil || s.family == nil {
		return ErrBookingsDown
	}
	return nil
}

// BookingInput is POST /bookings.
type BookingInput struct {
	DoctorID       string // the public doctor id
	FamilyMemberID string
	VisitType      string // in_person | video
	StartsAt       string // RFC 3339
	ReasonCode     string
	ReasonNote     string
}

// BookingView is a booking as the patient sees it.
type BookingView struct {
	Appointment domain.Appointment
	Doctor      domain.BookableDoctor
	Status      string
	OpensAt     time.Time
	CheckInOpen bool
	QRPayload   string
	CanCancel   bool
	ReasonLabel string
	Queue       *QueueView
}

// QueueView is the live queue position of a checked-in booking.
type QueueView struct {
	BookingID  string
	State      string
	Position   int
	Ahead      int
	WaitMinute int
	UpdatedAt  time.Time
}

func visitTypeFromAPI(v string) (string, bool) {
	switch v {
	case "in_person":
		return domain.VisitInPerson, true
	case "video":
		return domain.VisitVideo, true
	}
	return "", false
}

// hasControl reports control characters other than a newline.
func hasControl(s string) bool {
	return strings.IndexFunc(strings.ReplaceAll(s, "\n", ""), unicode.IsControl) >= 0
}

// CreateBooking books a slot for one of the caller's family members. Errors: *domain.ValidationError, ErrDoctorNotFound,
// ErrFamilyMemberNotFound, ErrBookingInPast, ErrBookingTooFar, ErrVisitTypeUnsupported, ErrSlotUnavailable,
// *domain.SlotTakenError, ErrDuplicateBooking, ErrRateLimited, ErrBookingsDown, ErrForbidden.
func (s *Service) CreateBooking(ctx context.Context, who authctx.Principal, in BookingInput) (BookingView, error) {
	if err := s.patientOnly(who); err != nil {
		return BookingView{}, err
	}
	fields := map[string]string{}
	if !uuidRe.MatchString(in.DoctorID) {
		fields["doctor_id"] = "must be a valid id"
	}
	if !uuidRe.MatchString(in.FamilyMemberID) {
		fields["family_member_id"] = "must be a valid id"
	}
	visit, ok := visitTypeFromAPI(in.VisitType)
	if !ok {
		fields["visit_type"] = "must be in_person or video"
	}
	starts, err := time.Parse(time.RFC3339, in.StartsAt)
	if err != nil {
		fields["starts_at"] = "must be an RFC 3339 time"
	}
	in.ReasonNote = strings.TrimSpace(in.ReasonNote)
	if utf8.RuneCountInString(in.ReasonNote) > domain.MaxReasonNoteRunes {
		fields["reason_note"] = fmt.Sprintf("must be at most %d characters", domain.MaxReasonNoteRunes)
	} else if hasControl(in.ReasonNote) {
		fields["reason_note"] = "contains characters that are not allowed"
	}
	if in.ReasonCode == "" {
		fields["reason_code"] = "required"
	}
	if len(fields) > 0 {
		return BookingView{}, &domain.ValidationError{Fields: fields}
	}
	now := s.now()
	if n, err := s.store.CountBookedSince(ctx, who.UserID, now.Add(-24*time.Hour)); err != nil {
		return BookingView{}, err
	} else if n >= domain.MaxBookingsPerDay {
		return BookingView{}, domain.ErrRateLimited
	}
	member, err := s.family.Member(ctx, who.UserID, in.FamilyMemberID)
	if err != nil {
		return BookingView{}, err
	}
	doc, err := s.dir.ByProfile(ctx, in.DoctorID)
	if err != nil {
		return BookingView{}, err
	}
	label := "Lainnya"
	if in.ReasonCode != domain.ReasonOther {
		label = ""
		for _, r := range doc.Reasons {
			if r.Code == in.ReasonCode {
				label = r.Label
			}
		}
		if label == "" {
			return BookingView{}, &domain.ValidationError{Fields: map[string]string{"reason_code": "unknown reason"}}
		}
	}
	fee := doc.FeeInPerson
	if visit == domain.VisitVideo {
		if doc.FeeVideo <= 0 {
			return BookingView{}, domain.ErrVisitTypeUnsupported
		}
		fee = doc.FeeVideo
	}
	starts = starts.UTC()
	switch {
	case starts.Before(now.Truncate(time.Minute)):
		return BookingView{}, domain.ErrBookingInPast
	case starts.After(now.AddDate(0, 0, domain.MaxBookingDaysAhead)):
		return BookingView{}, domain.ErrBookingTooFar
	}
	loc, err := time.LoadLocation(doc.Facility.Timezone)
	if err != nil {
		return BookingView{}, fmt.Errorf("load facility time zone: %w", err)
	}
	day := starts.In(loc).Format(dateLayout)
	grid, err := s.dir.Slots(ctx, doc.FacilityID, doc.UserID, day, day)
	if err != nil {
		return BookingView{}, fmt.Errorf("doctor slots: %w", err)
	}
	var slot *domain.OpenSlot
	for i := range grid {
		if grid[i].StartsAt.Equal(starts) {
			slot = &grid[i]
		}
	}
	switch {
	case slot == nil:
		return BookingView{}, domain.ErrSlotUnavailable // not on the grid, outside hours or on leave
	case !slot.Available:
		return BookingView{}, &domain.SlotTakenError{}
	}
	dup, err := s.store.DuplicateBooking(ctx, who.UserID, member.ID, doc.FacilityID, doc.UserID, starts.Add(-domain.DuplicateWindow), starts.Add(domain.DuplicateWindow))
	if err != nil {
		return BookingView{}, err
	}
	if dup {
		return BookingView{}, domain.ErrDuplicateBooking
	}
	res, err := s.Book(ctx, BookInput{
		FacilityID: doc.FacilityID, ActorID: who.UserID, ActorRole: "patient", DoctorID: doc.UserID,
		Requested:      &domain.RequestedPatient{FullName: member.FullName, BirthDate: member.BirthDate, Sex: member.Sex, FamilyMemberID: member.ID},
		FamilyMemberID: member.ID, StartsAt: starts, Minutes: doc.SlotMinutes, VisitType: visit, Reason: label,
		Source: domain.SourceBooking, ReasonCode: in.ReasonCode, ReasonNote: in.ReasonNote, FeeAmount: &fee,
	})
	var leave *domain.DoctorOnLeaveError
	if errors.As(err, &leave) {
		return BookingView{}, domain.ErrSlotUnavailable
	}
	if err != nil {
		return BookingView{}, err
	}
	return s.bookingView(ctx, res.Appointment, nil, false)
}

// bookingView adds what the patient app shows. docs caches the directory lookups of one call.
func (s *Service) bookingView(ctx context.Context, a domain.Appointment, docs map[string]domain.BookableDoctor, withQueue bool) (BookingView, error) {
	k := a.FacilityID + "/" + a.Doctor.ID
	doc, ok := docs[k]
	if !ok {
		var err error
		if doc, err = s.dir.ByUser(ctx, a.FacilityID, a.Doctor.ID); err != nil {
			if !errors.Is(err, domain.ErrDoctorNotFound) {
				return BookingView{}, err
			}
			doc = domain.BookableDoctor{UserID: a.Doctor.ID, FacilityID: a.FacilityID, Name: a.Doctor.FullName}
		}
		if docs != nil {
			docs[k] = doc
		}
	}
	tz := doc.Facility.Timezone
	if tz == "" {
		var err error
		if tz, err = s.store.Timezone(ctx, a.FacilityID); err != nil {
			return BookingView{}, err
		}
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return BookingView{}, fmt.Errorf("load facility time zone: %w", err)
	}
	doc.Facility.Timezone = tz
	now := s.now()
	local := a.StartsAt.In(loc)
	opens := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc).UTC()
	status := domain.BookingStatus(a.Status)
	v := BookingView{Appointment: a, Doctor: doc, Status: status, OpensAt: opens,
		CheckInOpen: status == domain.BookingConfirmed && !now.Before(opens) && !now.After(a.EndsAt),
		CanCancel:   a.Status == domain.StatusBooked && now.Before(a.StartsAt), ReasonLabel: a.Reason,
		QRPayload: "medikmu:checkin:" + a.BookingCode + ":" + shortID(a.ID)}
	if withQueue && (status == domain.BookingCheckedIn || status == domain.BookingInProgress) && a.VisitType == domain.VisitInPerson {
		q, err := s.queueOf(ctx, a, loc)
		if err != nil {
			return BookingView{}, err
		}
		v.Queue = &q
	}
	return v, nil
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func (s *Service) queueOf(ctx context.Context, a domain.Appointment, loc *time.Location) (QueueView, error) {
	q := QueueView{BookingID: a.ID, UpdatedAt: a.UpdatedAt}
	switch a.Status {
	case domain.StatusBooked:
		q.State = domain.QueueNotCheckedIn
		return q, nil
	case domain.StatusDone:
		q.State = domain.QueueDone
		return q, nil
	case domain.StatusInRoom, domain.StatusAtLab, domain.StatusBackFromLab:
		q.State = domain.QueueInRoom
		return q, nil
	case domain.StatusWaiting:
		q.State = domain.QueueWaiting
		if a.CalledAt != nil {
			q.State = domain.QueueCalled
		}
	default:
		q.State = domain.QueueNotCheckedIn
		return q, nil
	}
	local := a.StartsAt.In(loc)
	dayStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	ahead, err := s.store.QueueAhead(ctx, a.FacilityID, a.Doctor.ID, dayStart.UTC(), dayStart.AddDate(0, 0, 1).UTC(), a.StartsAt)
	if err != nil {
		return QueueView{}, err
	}
	q.Ahead, q.Position, q.WaitMinute = ahead, ahead+1, ahead*domain.EstimatedMinutesPerVisit
	return q, nil
}

// BookingQuery is GET /bookings.
type BookingQuery struct {
	Scope          string
	FamilyMemberID string
	Limit          int
	Cursor         string
}

// BookingPage is a page of bookings. Next is "" on the last page.
type BookingPage struct {
	Bookings []BookingView
	Next     string
}

// ListBookings lists the caller's bookings across their family members and facilities.
func (s *Service) ListBookings(ctx context.Context, who authctx.Principal, q BookingQuery) (BookingPage, error) {
	if err := s.patientOnly(who); err != nil {
		return BookingPage{}, err
	}
	fields := map[string]string{}
	if q.Scope == "" {
		q.Scope = "all"
	}
	if q.Scope != "all" && q.Scope != "upcoming" && q.Scope != "past" {
		fields["scope"] = "must be upcoming, past or all"
	}
	if q.FamilyMemberID != "" && !uuidRe.MatchString(q.FamilyMemberID) {
		fields["family_member_id"] = "must be a valid id"
	}
	limit := q.Limit
	if limit == 0 {
		limit = domain.DefaultBookingLimit
	}
	if limit < 1 || limit > domain.MaxBookingLimit {
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxBookingLimit)
	}
	offset, ok := decodeOffset(q.Cursor)
	if !ok {
		fields["cursor"] = "invalid"
	}
	if len(fields) > 0 {
		return BookingPage{}, &domain.ValidationError{Fields: fields}
	}
	rows, err := s.store.BookerList(ctx, who.UserID, domain.BookerFilter{Scope: q.Scope, FamilyMemberID: q.FamilyMemberID, Now: s.now(), Limit: limit, Offset: offset})
	if err != nil {
		return BookingPage{}, err
	}
	page := BookingPage{}
	if len(rows) > limit {
		rows = rows[:limit]
		page.Next = encodeOffset(offset + limit)
	}
	docs := map[string]domain.BookableDoctor{}
	for _, a := range rows {
		v, err := s.bookingView(ctx, a, docs, false)
		if err != nil {
			return BookingPage{}, err
		}
		page.Bookings = append(page.Bookings, v)
	}
	return page, nil
}

// GetBooking returns one of the caller's bookings, with the queue once checked in.
func (s *Service) GetBooking(ctx context.Context, who authctx.Principal, id string) (BookingView, error) {
	a, err := s.ownBooking(ctx, who, id)
	if err != nil {
		return BookingView{}, err
	}
	return s.bookingView(ctx, a, nil, true)
}

func (s *Service) ownBooking(ctx context.Context, who authctx.Principal, id string) (domain.Appointment, error) {
	if err := s.patientOnly(who); err != nil {
		return domain.Appointment{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Appointment{}, domain.ErrBookingNotFound
	}
	a, err := s.store.BookerGet(ctx, who.UserID, id)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Appointment{}, domain.ErrBookingNotFound
	}
	return a, err
}

// CancelBooking cancels a booking until it starts. Cancelling a cancelled booking is a no-op that answers the booking.
// Errors: ErrBookingNotFound, domain.ErrNotCancellable, *domain.ValidationError.
func (s *Service) CancelBooking(ctx context.Context, who authctx.Principal, id, reason string) (BookingView, error) {
	a, err := s.ownBooking(ctx, who, id)
	if err != nil {
		return BookingView{}, err
	}
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > domain.MaxCancelReasonRunes {
		return BookingView{}, &domain.ValidationError{Fields: map[string]string{"reason": fmt.Sprintf("must be at most %d characters", domain.MaxCancelReasonRunes)}}
	}
	if a.Status != domain.StatusCancelled {
		if a.Status != domain.StatusBooked || !s.now().Before(a.StartsAt) {
			return BookingView{}, domain.ErrNotCancellable
		}
		err := s.CancelAppointment(ctx, CancelInput{FacilityID: a.FacilityID, ActorID: who.UserID, ActorRole: "patient", ID: a.ID, Reason: reason, BookedBy: who.UserID})
		if errors.Is(err, domain.ErrNotFound) {
			return BookingView{}, domain.ErrBookingNotFound
		}
		if err != nil {
			return BookingView{}, err
		}
	}
	return s.GetBooking(ctx, who, id)
}

// CheckInBooking moves a confirmed booking to checked_in ("waiting" for the clinic) inside the check-in window: it opens
// at the start of the visit's local day and closes at the end of the visit. The patient record is linked by the front
// desk on arrival, so the check-in does not link one. Errors: ErrBookingNotFound, ErrCheckInNotOpen, ErrAlreadyCheckedIn,
// ErrBookingNotActive, *domain.ValidationError.
func (s *Service) CheckInBooking(ctx context.Context, who authctx.Principal, id, method string) (BookingView, error) {
	a, err := s.ownBooking(ctx, who, id)
	if err != nil {
		return BookingView{}, err
	}
	if method != domain.CheckInMethodApp && method != domain.CheckInMethodQR {
		return BookingView{}, &domain.ValidationError{Fields: map[string]string{"method": "must be app or qr"}}
	}
	switch a.Status {
	case domain.StatusBooked:
	case domain.StatusWaiting, domain.StatusInRoom, domain.StatusAtLab, domain.StatusBackFromLab:
		return BookingView{}, domain.ErrAlreadyCheckedIn
	default:
		return BookingView{}, domain.ErrBookingNotActive
	}
	v, err := s.bookingView(ctx, a, nil, false)
	if err != nil {
		return BookingView{}, err
	}
	now := s.now()
	switch {
	case now.After(a.EndsAt):
		return BookingView{}, domain.ErrBookingNotActive
	case now.Before(v.OpensAt):
		return BookingView{}, domain.ErrCheckInNotOpen
	}
	done, err := s.store.Transition(ctx, a.FacilityID, a.ID, domain.Transition{From: []string{domain.StatusBooked}, To: domain.StatusWaiting, ActorID: who.UserID, At: now, Unlinked: true})
	var inv *domain.InvalidTransitionError
	if errors.As(err, &inv) { // a concurrent check-in or cancel won
		return BookingView{}, s.afterLostTransition(inv.From)
	}
	if err != nil {
		return BookingView{}, err
	}
	if err := s.record(ctx, a.FacilityID, who.UserID, "patient", "visit.check_in", done, map[string]any{"doctor_id": done.Doctor.ID, "method": method, "patient_linked": false}); err != nil {
		return BookingView{}, err
	}
	s.changed(done)
	return s.bookingView(ctx, done, nil, true)
}

func (s *Service) afterLostTransition(from string) error {
	if from == domain.StatusCancelled || from == domain.StatusDone || from == domain.StatusNoShow {
		return domain.ErrBookingNotActive
	}
	return domain.ErrAlreadyCheckedIn
}

// BookingQueue returns the live queue position of a checked-in in-person booking (ErrNotCheckedIn before that).
func (s *Service) BookingQueue(ctx context.Context, who authctx.Principal, id string) (QueueView, error) {
	a, err := s.ownBooking(ctx, who, id)
	if err != nil {
		return QueueView{}, err
	}
	if a.Status == domain.StatusBooked || a.Status == domain.StatusCancelled || a.Status == domain.StatusNoShow || a.VisitType != domain.VisitInPerson {
		return QueueView{}, domain.ErrNotCheckedIn
	}
	tz, err := s.store.Timezone(ctx, a.FacilityID)
	if err != nil {
		return QueueView{}, err
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return QueueView{}, fmt.Errorf("load facility time zone: %w", err)
	}
	return s.queueOf(ctx, a, loc)
}

func encodeOffset(n int) string {
	return base64.RawURLEncoding.EncodeToString([]byte("o" + strconv.Itoa(n)))
}

func decodeOffset(c string) (int, bool) {
	if c == "" {
		return 0, true
	}
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil || len(raw) < 2 || raw[0] != 'o' {
		return 0, false
	}
	n, err := strconv.Atoi(string(raw[1:]))
	return n, err == nil && n >= 0
}

// LinkFacts are the facts of an appointment the links module needs to link a booking's family member to a patient
// record at check-in.
type LinkFacts struct {
	ID             string
	FamilyMemberID string
	BookedByUserID string
	PatientID      string
}

// LinkFactsOf returns them for an appointment of the facility (domain.ErrNotFound otherwise). Like Visit it neither
// authorizes nor audits: the links module does both.
func (s *Service) LinkFactsOf(ctx context.Context, facilityID, id string) (LinkFacts, error) {
	a, err := s.store.Get(ctx, facilityID, id)
	if err != nil {
		return LinkFacts{}, err
	}
	f := LinkFacts{ID: a.ID, FamilyMemberID: a.FamilyMemberID, BookedByUserID: a.BookedByUserID}
	if a.Patient != nil {
		f.PatientID = a.Patient.ID
	}
	return f, nil
}

// SetPatient sets the patient of an appointment that has none (idempotent for the same patient). Errors:
// domain.ErrNotFound, domain.ErrPatientNotFound, domain.ErrPatientConflict.
func (s *Service) SetPatient(ctx context.Context, facilityID, id, patientID string) error {
	return s.store.LinkPatient(ctx, facilityID, id, patientID)
}

// DoneVisits lists a patient's completed visits at the facility, newest first, for the patient app's history. Like Visit
// it neither authorizes nor audits: the patientview module resolves the link and audits the read.
func (s *Service) DoneVisits(ctx context.Context, facilityID, patientID string, from, to time.Time, limit, offset int) ([]domain.Appointment, error) {
	return s.store.DoneVisits(ctx, facilityID, patientID, from, to, limit, offset)
}

// HasVisitSince is the rule for a staff-initiated chat: the patient has a booking or visit at the facility that is not cancelled and
// starts at or after since. The caller (the chat service) has authorized the staff member.
func (s *Service) HasVisitSince(ctx context.Context, facilityID, patientID, familyMemberID string, since time.Time) (bool, error) {
	return s.store.HasVisitSince(ctx, facilityID, patientID, familyMemberID, since)
}

// HasBookingWith tells whether the account booked the family member with the doctor and the booking is not cancelled. It is the
// rule for opening a chat; the caller (the chat service) has authorized the account.
func (s *Service) HasBookingWith(ctx context.Context, userID, familyMemberID, facilityID, doctorUserID string) (bool, error) {
	return s.store.HasBookingWith(ctx, userID, familyMemberID, facilityID, doctorUserID)
}
