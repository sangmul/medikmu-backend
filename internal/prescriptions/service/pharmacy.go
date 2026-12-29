package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

// WithPharmacyStore connects the cross-facility persistence of the hand-off (#24). Without it the pharmacy endpoints
// answer ErrPharmacyDown.
func WithPharmacyStore(p domain.PharmacyStore) Option {
	return func(s *Service) { s.pharmacyStore = p }
}

// WithSettings connects the facility settings (the pharmacist_required switch). Without it a pharmacist is not required.
func WithSettings(st domain.Settings) Option { return func(s *Service) { s.settings = st } }

// WithNotifier connects the notifications (a return tells the doctor, ready tells the patient).
func WithNotifier(n domain.Notifier) Option { return func(s *Service) { s.notifier = n } }

// WithDispenser connects the pharmacy agent's dispense hook, called when the medicine is handed over.
func WithDispenser(d domain.Dispenser) Option { return func(s *Service) { s.dispenser = d } }

// ErrPharmacyDown means the pharmacy hand-off is not connected.
var ErrPharmacyDown = errors.New("pharmacy hand-off is not available")

// --- the "Send to" directory ---

// Pharmacies lists the destinations of the caller's facility (doctors and admins). It holds no patient data and writes no
// audit row.
func (s *Service) Pharmacies(ctx context.Context, who authctx.Principal, q domain.PharmacyQuery) ([]domain.PharmacyListing, error) {
	if !who.HasFacility() || !domain.CanListPharmacies(who.Role) {
		return nil, domain.ErrForbidden
	}
	q.Q = strings.TrimSpace(q.Q)
	fields := map[string]string{}
	if runes(q.Q) > 100 {
		fields["q"] = "must be at most 100 characters"
	}
	switch {
	case q.Limit == 0:
		q.Limit = domain.DefaultPharmacyLimit
	case q.Limit < 0 || q.Limit > domain.MaxPharmacyLimit:
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxPharmacyLimit)
	}
	if len(fields) > 0 {
		return nil, invalid(fields)
	}
	if s.pharmacies == nil {
		return []domain.PharmacyListing{}, nil
	}
	out, err := s.pharmacies.Directory(ctx, who.FacilityID, q)
	if err != nil {
		return nil, fmt.Errorf("pharmacy directory: %w", err)
	}
	if out == nil {
		out = []domain.PharmacyListing{}
	}
	return out, nil
}

// --- the pharmacy's queue ---

// PharmacyQueue is a request for the queue.
type PharmacyQueue struct {
	Statuses string // comma list
	Q        string
	From, To string
	Limit    int
	Cursor   *domain.Cursor
}

// PharmacyPage is a page of the queue.
type PharmacyPage struct {
	Rows   []domain.PharmacyRx
	Next   *domain.Cursor
	Counts domain.PharmacyCounts
}

func (s *Service) pharmacyReader(who authctx.Principal) error {
	if s.pharmacyStore == nil {
		return ErrPharmacyDown
	}
	if !who.HasFacility() || !domain.CanReadPharmacy(who.Role) {
		return domain.ErrForbidden
	}
	return nil
}

// PharmacyList returns the queue of the caller's pharmacy. It shows only what dispensing needs.
func (s *Service) PharmacyList(ctx context.Context, who authctx.Principal, req PharmacyQueue) (PharmacyPage, error) {
	if err := s.pharmacyReader(who); err != nil {
		return PharmacyPage{}, err
	}
	fields := map[string]string{}
	statuses := domain.DefaultQueue
	if strings.TrimSpace(req.Statuses) != "" {
		statuses = nil
		for _, st := range strings.Split(req.Statuses, ",") {
			st = strings.TrimSpace(st)
			if !contains(domain.PharmacyStatuses, st) {
				fields["status"] = "must be a comma list of " + strings.Join(domain.PharmacyStatuses, ", ")
				break
			}
			statuses = append(statuses, st)
		}
	}
	req.Q = strings.TrimSpace(req.Q)
	if runes(req.Q) > 100 {
		fields["q"] = "must be at most 100 characters"
	}
	for name, d := range map[string]string{"from": req.From, "to": req.To} {
		if d != "" && !validDate(d) {
			fields[name] = "must be a date (YYYY-MM-DD)"
		}
	}
	if req.From != "" && req.To != "" && req.From > req.To && fields["from"] == "" && fields["to"] == "" {
		fields["to"] = "must not be before from"
	}
	limit := req.Limit
	switch {
	case limit == 0:
		limit = domain.DefaultPharmacyLimit
	case limit < 0 || limit > domain.MaxPharmacyLimit:
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxPharmacyLimit)
	}
	if len(fields) > 0 {
		return PharmacyPage{}, invalid(fields)
	}
	rows, counts, err := s.pharmacyStore.PharmacyList(ctx, domain.PharmacyFilter{PharmacyID: who.FacilityID, Statuses: statuses, Q: req.Q,
		From: req.From, To: req.To, Limit: limit, Cursor: req.Cursor, Now: s.now()})
	if err != nil {
		return PharmacyPage{}, fmt.Errorf("pharmacy queue: %w", err)
	}
	page := PharmacyPage{Rows: rows, Counts: counts}
	if len(rows) > limit {
		page.Rows = rows[:limit]
		last := page.Rows[limit-1]
		page.Next = &domain.Cursor{At: last.SentAt, ID: last.ID}
	}
	// The audit row holds the status filter and the count, never a name or a search text.
	if err := s.record(ctx, who, "rx.pharmacy_list", "prescription", "", "", map[string]any{"status": strings.Join(statuses, ","), "count": len(page.Rows)}); err != nil {
		return PharmacyPage{}, err
	}
	return page, nil
}

// PharmacyGet returns one prescription addressed to the caller's pharmacy. The read is recorded in the pharmacy's log and
// in the prescribing facility's log (its patient's data was read).
func (s *Service) PharmacyGet(ctx context.Context, who authctx.Principal, id string) (domain.PharmacyRx, error) {
	if err := s.pharmacyReader(who); err != nil {
		return domain.PharmacyRx{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.PharmacyRx{}, domain.ErrNotFound
	}
	p, err := s.pharmacyStore.PharmacyGet(ctx, who.FacilityID, id)
	if err != nil {
		return domain.PharmacyRx{}, err
	}
	if err := s.recordBoth(ctx, who, "rx.pharmacy_read", p, map[string]any{"number": p.Number}); err != nil {
		return domain.PharmacyRx{}, err
	}
	return p, nil
}

// recordBoth writes the audit row in the acting pharmacy's log and one in the prescribing facility's log.
func (s *Service) recordBoth(ctx context.Context, who authctx.Principal, action string, p domain.PharmacyRx, meta map[string]any) error {
	if err := s.record(ctx, who, action, "prescription", p.ID, p.PatientID, meta); err != nil {
		return err
	}
	theirs := map[string]any{"pharmacy_id": who.FacilityID, "event": action}
	for k, v := range meta {
		theirs[k] = v
	}
	return s.audit.Record(ctx, auditEntry(p.PrescriberFacilityID, who, "rx.pharmacy_event", p.ID, p.PatientID, theirs))
}

// --- the actions ---

// ActionRequest is the body of verify, return, ready and collect.
type ActionRequest struct {
	Note          string
	Reason        string // return
	CollectedBy   string // collect
	CollectorName string // collect
	IDChecked     bool   // collect
	ForceReason   string // verify: the reason to go on past a stop-level check
}

// pharmacyActor checks the role and the pharmacist_required switch of the caller's pharmacy.
func (s *Service) pharmacyActor(ctx context.Context, who authctx.Principal) error {
	if err := s.pharmacyReader(who); err != nil {
		return err
	}
	required := false
	if s.settings != nil {
		var err error
		if required, err = s.settings.PharmacistRequired(ctx, who.FacilityID); err != nil {
			return fmt.Errorf("pharmacist_required: %w", err)
		}
	}
	if domain.CanActPharmacy(who.Role, required) {
		return nil
	}
	if required && domain.CanReadPharmacy(who.Role) {
		return domain.ErrPharmacistRequired
	}
	return domain.ErrForbidden
}

// Verify accepts a prescription for preparation (sent_to_pharmacy to preparing).
func (s *Service) Verify(ctx context.Context, who authctx.Principal, id string, req ActionRequest) (domain.PharmacyRx, error) {
	return s.act(ctx, who, id, domain.StatusPreparing, req)
}

// Return sends a prescription back to the doctor with a reason.
func (s *Service) Return(ctx context.Context, who authctx.Principal, id string, req ActionRequest) (domain.PharmacyRx, error) {
	return s.act(ctx, who, id, domain.StatusReturnedToDoctor, req)
}

// Ready marks a prepared prescription ready for pickup.
func (s *Service) Ready(ctx context.Context, who authctx.Principal, id string, req ActionRequest) (domain.PharmacyRx, error) {
	return s.act(ctx, who, id, domain.StatusReadyForPickup, req)
}

// Collect records the hand-over. The pharmacy agent's dispense hook runs first, under the row lock; when it fails the
// status does not change.
func (s *Service) Collect(ctx context.Context, who authctx.Principal, id string, req ActionRequest) (domain.PharmacyRx, error) {
	return s.act(ctx, who, id, domain.StatusCollected, req)
}

var actionAudit = map[string]string{
	domain.StatusPreparing: "rx.verify", domain.StatusReturnedToDoctor: "rx.return",
	domain.StatusReadyForPickup: "rx.ready", domain.StatusCollected: "rx.collect",
}

func (s *Service) act(ctx context.Context, who authctx.Principal, id, to string, req ActionRequest) (domain.PharmacyRx, error) {
	return s.actHook(ctx, who, id, to, req, nil)
}

// CollectWith hands the prescription over like Collect and runs hook first, under the prescription's row lock and inside its
// transaction (the context carries it, see platform/db.TxFrom). The pharmacy module books the sale and the stock there, so
// they commit or roll back together with the status. An error from the hook aborts the hand-over.
func (s *Service) CollectWith(ctx context.Context, who authctx.Principal, id string, req ActionRequest, hook func(ctx context.Context, p domain.PharmacyRx) error) (domain.PharmacyRx, error) {
	return s.actHook(ctx, who, id, domain.StatusCollected, req, hook)
}

func (s *Service) actHook(ctx context.Context, who authctx.Principal, id, to string, req ActionRequest, hook func(ctx context.Context, p domain.PharmacyRx) error) (domain.PharmacyRx, error) {
	if err := s.pharmacyActor(ctx, who); err != nil {
		return domain.PharmacyRx{}, err
	}
	in := domain.TransitionInput{To: to, ActorID: who.UserID}
	req.Note = strings.TrimSpace(req.Note)
	fields := map[string]string{}
	if runes(req.Note) > domain.MaxPharmacyNoteRunes {
		fields["note"] = fmt.Sprintf("must be at most %d characters", domain.MaxPharmacyNoteRunes)
	}
	in.Note = req.Note
	switch to {
	case domain.StatusReturnedToDoctor:
		req.Reason = strings.TrimSpace(req.Reason)
		switch {
		case runes(req.Reason) < domain.MinReturnReasonRunes:
			fields["reason"] = "Tell the doctor why, in a few words."
		case runes(req.Reason) > domain.MaxReturnReasonRunes:
			fields["reason"] = fmt.Sprintf("must be at most %d characters", domain.MaxReturnReasonRunes)
		}
		in.Reason = req.Reason
	case domain.StatusCollected:
		req.CollectorName = strings.TrimSpace(req.CollectorName)
		switch {
		case !contains(domain.CollectedByKinds, req.CollectedBy):
			fields["collected_by"] = "must be patient_or_guardian or other"
		case req.CollectedBy == domain.CollectedByOther && runes(req.CollectorName) < domain.MinCollectorRunes:
			fields["collector_name"] = "Write who is collecting."
		case req.CollectedBy == domain.CollectedByOther && runes(req.CollectorName) > domain.MaxCollectorRunes:
			fields["collector_name"] = fmt.Sprintf("must be at most %d characters", domain.MaxCollectorRunes)
		}
		in.Collection = &domain.Collection{Kind: req.CollectedBy, CollectorName: req.CollectorName}
	}
	if len(fields) > 0 {
		return domain.PharmacyRx{}, invalid(fields)
	}
	if to == domain.StatusCollected && !req.IDChecked {
		return domain.PharmacyRx{}, domain.ErrIDNotChecked
	}
	if !uuidRe.MatchString(id) {
		return domain.PharmacyRx{}, domain.ErrNotFound
	}
	switch to {
	case domain.StatusPreparing:
		req.ForceReason = strings.TrimSpace(req.ForceReason)
		if runes(req.ForceReason) > domain.MaxReturnReasonRunes {
			return domain.PharmacyRx{}, invalid(map[string]string{"force_reason": fmt.Sprintf("must be at most %d characters", domain.MaxReturnReasonRunes)})
		}
		if s.safety != nil || s.planner != nil {
			in.Guard = s.verifyGuard(who, req.ForceReason)
		}
	case domain.StatusReadyForPickup:
		in.Guard = s.readyGuard(who)
	}
	if to == domain.StatusCollected && (s.dispenser != nil || hook != nil) {
		in.Dispense = func(ctx context.Context, p domain.PharmacyRx) error {
			if s.dispenser != nil {
				if err := s.dispenser.Dispense(ctx, p); err != nil {
					return fmt.Errorf("dispense: %w", err)
				}
			}
			if hook != nil {
				return hook(ctx, p)
			}
			return nil
		}
	}
	in.At = s.now().UTC().Truncate(time.Microsecond)
	p, err := s.pharmacyStore.PharmacyTransition(ctx, who.FacilityID, id, in)
	if err != nil {
		return domain.PharmacyRx{}, err
	}
	// Counts and enum values only: never the reason, the note or the collector's name.
	if err := s.recordBoth(ctx, who, actionAudit[to], p, map[string]any{"number": p.Number, "status": to}); err != nil {
		return domain.PharmacyRx{}, err
	}
	s.notify(ctx, who, to, p)
	return p, nil
}

// notify tells the doctor about a return and the patient about a ready prescription. Best effort: a failure is logged
// with ids only.
func (s *Service) notify(ctx context.Context, who authctx.Principal, to string, p domain.PharmacyRx) {
	if s.notifier == nil || (to != domain.StatusReturnedToDoctor && to != domain.StatusReadyForPickup) {
		return
	}
	n := domain.Notice{PharmacyFacilityID: who.FacilityID, PrescriberFacilityID: p.PrescriberFacilityID, PrescriberID: p.PrescriberID,
		PatientID: p.PatientID, PrescriptionID: p.ID, Number: p.Number}
	var err error
	if to == domain.StatusReturnedToDoctor {
		err = s.notifier.Returned(context.WithoutCancel(ctx), n)
	} else {
		err = s.notifier.Ready(context.WithoutCancel(ctx), n)
	}
	if err != nil {
		slog.Error("prescription notification failed", "error", err, "prescription_id", p.ID, "status", to)
	}
}

// --- resend ---

// ResendRequest is the destination of a resend.
type ResendRequest struct {
	DestinationKind string
	PharmacyID      string
}

// Resend sends a prescription the pharmacy returned to a pharmacy again (its author only). The doctor may have
// corrected the lines with Update first; the safety check runs again and a stop-level issue blocks it. The number and the
// history are kept.
func (s *Service) Resend(ctx context.Context, who authctx.Principal, id string, req ResendRequest) (domain.Prescription, error) {
	if !who.HasFacility() || !domain.CanWrite(who.Role) {
		return domain.Prescription{}, domain.ErrForbidden
	}
	if s.pharmacyStore == nil {
		return domain.Prescription{}, ErrPharmacyDown
	}
	p, err := s.load(ctx, who, id)
	if err != nil {
		return domain.Prescription{}, err
	}
	if p.Doctor.ID != who.UserID {
		return domain.Prescription{}, domain.ErrForbidden
	}
	req.PharmacyID = strings.TrimSpace(req.PharmacyID)
	fields := map[string]string{}
	switch {
	case req.DestinationKind != domain.DestPharmacy:
		fields["destination.kind"] = "must be pharmacy"
	case req.PharmacyID == "":
		fields["destination.pharmacy_id"] = "required"
	case !uuidRe.MatchString(req.PharmacyID):
		fields["destination.pharmacy_id"] = "must be a valid id"
	}
	if len(fields) > 0 {
		return domain.Prescription{}, invalid(fields)
	}
	if p.Status != domain.StatusReturnedToDoctor {
		return domain.Prescription{}, &domain.InvalidTransitionError{From: p.Status, To: domain.StatusSentToPharmacy}
	}
	if s.pharmacies == nil {
		return domain.Prescription{}, domain.ErrPharmacyNotFound
	}
	ph, err := s.pharmacies.Pharmacy(ctx, who.FacilityID, req.PharmacyID)
	if err != nil {
		return domain.Prescription{}, err
	}
	var issues []domain.SafetyIssue
	if s.safety != nil {
		profile, err := s.patients.Profile(ctx, who.FacilityID, p.Patient.ID)
		if err != nil {
			return domain.Prescription{}, err
		}
		res, err := s.safety.Check(ctx, domain.SafetyRequest{FacilityID: who.FacilityID, Patient: profile, WeightKg: p.WeightKg, Items: p.Items})
		if err != nil {
			return domain.Prescription{}, fmt.Errorf("safety check: %w", err)
		}
		issues = res.Issues
		if stops := domain.Blocking(issues); len(stops) > 0 {
			return domain.Prescription{}, &domain.SafetyFailedError{Issues: stops}
		}
	}
	dest := domain.Destination{Kind: domain.DestPharmacy, PharmacyID: ph.ID, PharmacyName: ph.Name}
	if err := s.pharmacyStore.Resend(ctx, who.FacilityID, id, domain.ResendInput{ActorID: who.UserID, Destination: dest, Safety: issues,
		At: s.now().UTC().Truncate(time.Microsecond), ExpectedUpdatedAt: p.UpdatedAt}); err != nil {
		return domain.Prescription{}, err
	}
	if err := s.record(ctx, who, "rx.resend", "prescription", id, p.Patient.ID, map[string]any{"number": p.Number, "pharmacy_id": ph.ID, "warnings": len(issues)}); err != nil {
		return domain.Prescription{}, err
	}
	return s.store.Get(ctx, who.FacilityID, id)
}
