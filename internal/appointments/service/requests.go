package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// WithRequestNotifier tells the parent when a request is approved, declined or expired (push through the
// notifications module). Without it nothing is sent and the patient app polls.
func WithRequestNotifier(n domain.RequestNotifier) Option { return func(s *Service) { s.notifier = n } }

// --- creating a request (the patient app, #27) ---

// CreateRequestInput is a booking request outside the instant-booking rules. It is independent of who makes it: the
// patient app's POST /bookings calls CreateRequest after it has authorized the account (the family member belongs to
// the caller) and found that the slot is not bookable instantly.
type CreateRequestInput struct {
	FacilityID string // the facility of the doctor, or the chosen facility when no doctor was chosen
	ActorID    string // the patient-app account making the request
	// DoctorID is optional: the patient may not choose a doctor.
	DoctorID string
	// Requested is the patient snapshot (full name, birth date, sex). FamilyMemberID is copied into it.
	Requested         domain.RequestedPatient
	FamilyMemberID    string
	PreferredStartsAt time.Time
	VisitType         string // default inperson
	Reason            string
	WhyRequest        string // outside_working_hours | new_patient | no_slot_chosen
	ContactPhone      string // PII: shown to staff only
}

// CreateRequest stores a pending request and audits it (ids only). It performs no role check: the caller has
// authorized the actor. Errors: *domain.ValidationError, domain.ErrDoctorNotFound, domain.ErrForbidden (no facility).
func (s *Service) CreateRequest(ctx context.Context, in CreateRequestInput) (domain.Request, error) {
	if in.FacilityID == "" {
		return domain.Request{}, domain.ErrForbidden
	}
	if in.VisitType == "" {
		in.VisitType = domain.VisitInPerson
	}
	in.Reason, in.ContactPhone = strings.TrimSpace(in.Reason), strings.TrimSpace(in.ContactPhone)
	snapshot := in.Requested
	snapshot.Phone = "" // the phone lives in contact_phone, staff only
	if snapshot.FamilyMemberID == "" {
		snapshot.FamilyMemberID = in.FamilyMemberID
	}
	f := map[string]string{}
	validateRequested(snapshot, f)
	if in.FamilyMemberID != "" && !uuidRe.MatchString(in.FamilyMemberID) {
		f["family_member_id"] = "must be a valid id"
	}
	if !domain.ValidVisitType(in.VisitType) {
		f["visit_type"] = "must be one of inperson, video"
	}
	if !domain.ValidWhy(in.WhyRequest) {
		f["why_request"] = "must be one of outside_working_hours, new_patient, no_slot_chosen"
	}
	now := s.now()
	switch {
	case in.PreferredStartsAt.IsZero():
		f["preferred_starts_at"] = "required"
	case in.PreferredStartsAt.Before(now.Truncate(time.Minute)):
		f["preferred_starts_at"] = "must not be in the past"
	}
	if utf8.RuneCountInString(in.Reason) > domain.MaxReasonRunes {
		f["reason"] = fmt.Sprintf("must be at most %d characters", domain.MaxReasonRunes)
	}
	if utf8.RuneCountInString(in.ContactPhone) > domain.MaxPhoneRunes {
		f["contact_phone"] = fmt.Sprintf("must be at most %d characters", domain.MaxPhoneRunes)
	}
	if len(f) > 0 {
		return domain.Request{}, &domain.ValidationError{Fields: f}
	}
	r := domain.Request{
		FacilityID: in.FacilityID, RequestedByUserID: in.ActorID, FamilyMemberID: in.FamilyMemberID, Patient: snapshot,
		PreferredStartsAt: in.PreferredStartsAt.UTC(), VisitType: in.VisitType, Reason: in.Reason,
		WhyRequest: in.WhyRequest, ContactPhone: in.ContactPhone, CreatedAt: now,
	}
	if in.DoctorID != "" {
		r.Doctor = &domain.Person{ID: in.DoctorID}
	}
	created, err := s.store.CreateRequest(ctx, r)
	if err != nil {
		return domain.Request{}, err
	}
	meta := map[string]any{"why_request": created.WhyRequest}
	if created.Doctor != nil {
		meta["doctor_id"] = created.Doctor.ID
	}
	if err := s.recordRequest(ctx, in.FacilityID, in.ActorID, "patient", "appointment_request.create", created, meta); err != nil {
		return domain.Request{}, err
	}
	return created, nil
}

// --- staff side ---

// RequestQuery filters ListRequests. Status "" means pending; "all" means every status.
type RequestQuery struct {
	Status string
	Limit  int
	Cursor *domain.RequestCursor
}

// RequestPage is a page of requests plus the facility's pending total.
type RequestPage struct {
	Requests     []domain.Request
	Next         *domain.RequestCursor
	PendingTotal int
}

// ListRequests returns requests oldest first. Admin, doctor (addressed to them or to nobody), nurse, staff.
func (s *Service) ListRequests(ctx context.Context, who authctx.Principal, q RequestQuery) (RequestPage, error) {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return RequestPage{}, domain.ErrForbidden
	}
	status := q.Status
	switch status {
	case "":
		status = domain.RequestPending
	case "all":
		status = ""
	}
	f := map[string]string{}
	if status != "" && !domain.ValidRequestStatus(status) {
		f["status"] = "must be one of pending, approved, declined, expired, all"
	}
	limit := q.Limit
	if limit == 0 {
		limit = domain.DefaultRequestLimit
	}
	if limit < 1 || limit > domain.MaxRequestLimit {
		f["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxRequestLimit)
	}
	if len(f) > 0 {
		return RequestPage{}, &domain.ValidationError{Fields: f}
	}
	loc, err := s.location(ctx, who.FacilityID)
	if err != nil {
		return RequestPage{}, err
	}
	filter := domain.RequestFilter{Status: status, Cursor: q.Cursor, Limit: limit}
	if domain.OwnVisitsOnly(who.Role) {
		filter.DoctorID = who.UserID
	}
	rows, err := s.store.ListRequests(ctx, who.FacilityID, filter)
	if err != nil {
		return RequestPage{}, err
	}
	total, err := s.store.PendingRequestTotal(ctx, who.FacilityID)
	if err != nil {
		return RequestPage{}, err
	}
	page := RequestPage{Requests: rows, PendingTotal: total}
	if len(rows) > limit {
		page.Requests = rows[:limit]
		last := rows[limit-1]
		page.Next = &domain.RequestCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	for i := range page.Requests {
		page.Requests[i].Date, page.Requests[i].Time = localDate(page.Requests[i].PreferredStartsAt, loc)
	}
	meta := map[string]any{"status": q.Status}
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: "appointment_request.list", Resource: "appointment_request", Metadata: meta}); err != nil {
		return RequestPage{}, fmt.Errorf("audit appointment_request.list: %w", err)
	}
	return page, nil
}

// ApproveInput is the staff's choice when accepting a request; zero values mean the defaults.
type ApproveInput struct {
	DoctorID  string     // required when the request names no doctor (a doctor caller defaults to themself)
	StartsAt  *time.Time // default: the preferred time
	Minutes   int        // default 30
	PatientID string     // optional: link an existing patient
}

// ApproveResult is the resolved request, the appointment it created and the booking warnings.
type ApproveResult struct {
	Request     domain.Request
	Appointment domain.Appointment
	Warnings    []string
}

// ApproveRequest accepts a pending request: the request becomes approved and the appointment is created in one
// transaction (the store's), so any failure leaves the request pending. Admin, nurse, staff, and a doctor for
// requests addressed to them or to nobody (a request for a colleague is not found; a doctor cannot hand the visit to
// a colleague). The appointment follows the booking rules (past start, leave, working hours as a warning, overlap).
func (s *Service) ApproveRequest(ctx context.Context, who authctx.Principal, id string, in ApproveInput) (ApproveResult, error) {
	req, err := s.loadRequest(ctx, who, id)
	if err != nil {
		return ApproveResult{}, err
	}
	if req.Status != domain.RequestPending {
		return ApproveResult{}, domain.ErrRequestResolved
	}
	doctorID := in.DoctorID
	if doctorID == "" && req.Doctor != nil {
		doctorID = req.Doctor.ID
	}
	if doctorID == "" && domain.OwnVisitsOnly(who.Role) {
		doctorID = who.UserID
	}
	if doctorID == "" {
		return ApproveResult{}, domain.ErrDoctorRequired
	}
	if domain.OwnVisitsOnly(who.Role) && !strings.EqualFold(doctorID, who.UserID) {
		return ApproveResult{}, domain.ErrForbidden
	}
	startsAt := req.PreferredStartsAt
	if in.StartsAt != nil {
		startsAt = *in.StartsAt
	}
	minutes := in.Minutes
	if minutes == 0 {
		minutes = domain.DefaultApproveMinute
	}
	bi := BookInput{
		FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role, DoctorID: doctorID,
		FamilyMemberID: req.FamilyMemberID, StartsAt: startsAt, Minutes: minutes, Kind: domain.KindInPerson,
		VisitType: req.VisitType, Reason: req.Reason, Source: domain.SourceRequest,
	}
	if req.WhyRequest == domain.WhyNewPatient {
		bi.Kind = domain.KindNew
	}
	if in.PatientID != "" {
		bi.PatientID = in.PatientID
	} else {
		snapshot := req.Patient
		bi.Requested = &snapshot
	}
	a, warnings, loc, err := s.prepareBook(ctx, bi)
	if err != nil {
		return ApproveResult{}, err
	}
	now := s.now()
	var resolved domain.Request
	var created domain.Appointment
	err = withBookingCode(a.Kind, func(code string) error {
		a.BookingCode = code
		var err error
		resolved, created, err = s.store.ApproveRequest(ctx, who.FacilityID, req.ID, domain.Approval{Appointment: a, ActorID: who.UserID, At: now})
		return err
	})
	if err != nil {
		return ApproveResult{}, err
	}
	meta := map[string]any{"appointment_id": created.ID, "doctor_id": created.Doctor.ID, "source": created.Source}
	if created.Patient != nil {
		meta["patient_id"] = created.Patient.ID
	}
	if err := s.recordRequest(ctx, who.FacilityID, who.UserID, who.Role, "appointment_request.approve", resolved, meta); err != nil {
		return ApproveResult{}, err
	}
	res, err := s.bookedResult(ctx, bi, created, warnings, loc)
	if err != nil {
		return ApproveResult{}, err
	}
	resolved.Date, resolved.Time = localDate(resolved.PreferredStartsAt, loc)
	s.notify(ctx, resolved)
	return ApproveResult{Request: resolved, Appointment: res.Appointment, Warnings: res.Warnings}, nil
}

// DeclineRequest declines a pending request; the optional reason (300 characters) is shown to the parent and is never
// audited. Same roles and visibility as ApproveRequest.
func (s *Service) DeclineRequest(ctx context.Context, who authctx.Principal, id, reason string) (domain.Request, error) {
	req, err := s.loadRequest(ctx, who, id)
	if err != nil {
		return domain.Request{}, err
	}
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > domain.MaxDeclineRunes {
		return domain.Request{}, &domain.ValidationError{Fields: map[string]string{
			"reason": fmt.Sprintf("must be at most %d characters", domain.MaxDeclineRunes)}}
	}
	if req.Status != domain.RequestPending {
		return domain.Request{}, domain.ErrRequestResolved
	}
	done, err := s.store.DeclineRequest(ctx, who.FacilityID, req.ID, who.UserID, reason, s.now())
	if err != nil {
		return domain.Request{}, err
	}
	meta := map[string]any{"had_reason": reason != ""}
	if err := s.recordRequest(ctx, who.FacilityID, who.UserID, who.Role, "appointment_request.decline", done, meta); err != nil {
		return domain.Request{}, err
	}
	s.notify(ctx, done)
	return done, nil
}

// loadRequest checks the role and fetches a request visible to the caller.
func (s *Service) loadRequest(ctx context.Context, who authctx.Principal, id string) (domain.Request, error) {
	if !who.HasFacility() || !domain.CanUse(who.Role) {
		return domain.Request{}, domain.ErrForbidden
	}
	req, err := s.store.GetRequest(ctx, who.FacilityID, id)
	if err != nil {
		return domain.Request{}, err
	}
	if domain.OwnVisitsOnly(who.Role) && req.Doctor != nil && !strings.EqualFold(req.Doctor.ID, who.UserID) {
		return domain.Request{}, domain.ErrNotFound
	}
	return req, nil
}

// ExpireRequests marks pending requests whose preferred time has passed, or that are older than domain.RequestMaxAge,
// as expired and notifies the parents. It is the job body the in-process worker runs; it is cross-facility on purpose.
// Returns the number expired.
func (s *Service) ExpireRequests(ctx context.Context) (int, error) {
	now := s.now()
	expired, err := s.store.ExpireRequests(ctx, now, now.Add(-domain.RequestMaxAge))
	if err != nil {
		return 0, err
	}
	for _, r := range expired {
		// The status change is already committed: a failing audit row is logged, not retried by failing the job.
		if err := s.recordRequest(ctx, r.FacilityID, "", "system", "appointment_request.expire", r, nil); err != nil {
			slog.Error("audit appointment request expiry failed", "error", err, "request_id", r.ID)
		}
		s.notify(ctx, r)
	}
	return len(expired), nil
}

// notify tells the parent a request was resolved. Delivery is the notifier's business and never fails the caller.
func (s *Service) notify(ctx context.Context, r domain.Request) {
	if s.notifier != nil {
		s.notifier.RequestResolved(ctx, r)
	}
}

// recordRequest writes an audit row for a request. Metadata holds ids and enums only: never the patient snapshot,
// phone number or decline reason.
func (s *Service) recordRequest(ctx context.Context, facilityID, actorID, role, action string, r domain.Request, meta map[string]any) error {
	e := audit.Entry{FacilityID: facilityID, ActorID: actorID, ActorRole: role, Action: action,
		Resource: "appointment_request", ResourceID: r.ID, Metadata: meta}
	if err := s.audit.Record(ctx, e); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}
