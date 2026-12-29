// Package service implements the prescriptions use cases. Authorization (role + facility) and auditing happen here,
// never only in the HTTP layer. Audit rows carry ids, counts and enum values only: no medicine text, no reasons.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const dateLayout = "2006-01-02"

// Service holds the prescriptions use cases.
type Service struct {
	store      domain.Store
	audit      audit.Recorder
	visits     domain.Visits
	patients   domain.Patients
	signer     domain.Signer        // required to sign (fail closed)
	weights    domain.Weights       // optional
	pharmacies domain.Pharmacies    // optional (#24)
	safety     domain.SafetyChecker // optional (#23)
	reference  domain.Reference     // optional (#23): formulary, compound agents, templates, frequent medicines
	stock      domain.Stock         // optional: the in-house pharmacy's stock

	pharmacyStore domain.PharmacyStore // optional (#24): the cross-facility hand-off
	settings      domain.Settings      // optional (#24): pharmacist_required
	notifier      domain.Notifier      // optional (#24)
	dispenser     domain.Dispenser     // optional (#24)
	planner       domain.StockPlanner  // optional (#60): the pharmacy's stock
	patientReader domain.PatientReader // optional (#31): the patient app's reads
	now           func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithSigner connects the signing PIN and signing tokens (auth module). Without it signing answers ErrSigningDown.
func WithSigner(g domain.Signer) Option { return func(s *Service) { s.signer = g } }

// WithWeights connects the latest measured weight of a patient (records module).
func WithWeights(w domain.Weights) Option { return func(s *Service) { s.weights = w } }

// WithPharmacies connects the pharmacy directory (#24). Without it a prescription cannot be sent: every pharmacy id
// is unknown.
func WithPharmacies(p domain.Pharmacies) Option { return func(s *Service) { s.pharmacies = p } }

// WithSafety connects the safety engine (#23). Without it signing runs no safety check.
func WithSafety(c domain.SafetyChecker) Option { return func(s *Service) { s.safety = c } }

// WithReference connects the prescribing reference data (#23). Without it the formulary endpoints answer
// ErrReferenceDown.
func WithReference(r domain.Reference) Option { return func(s *Service) { s.reference = r } }

// WithStock connects the in-house pharmacy's stock for the formulary (optional; stock stays empty without it).
func WithStock(st domain.Stock) Option { return func(s *Service) { s.stock = st } }

// New builds a Service. visits and patients are the consumer-side ports to the appointments and patients modules.
func New(store domain.Store, rec audit.Recorder, visits domain.Visits, patients domain.Patients, opts ...Option) *Service {
	s := &Service{store: store, audit: rec, visits: visits, patients: patients, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

// record writes an audit entry. Callers return the error: no audit, no data.
func (s *Service) record(ctx context.Context, who authctx.Principal, action, resource, resourceID, patientID string, meta map[string]any) error {
	err := s.audit.Record(ctx, audit.Entry{
		FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: action, Resource: resource, ResourceID: resourceID, PatientID: patientID, Metadata: meta,
	})
	if err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

// auditEntry builds an entry in facilityID's log for an action of who (a user of another facility).
func auditEntry(facilityID string, who authctx.Principal, action, resourceID, patientID string, meta map[string]any) audit.Entry {
	return audit.Entry{FacilityID: facilityID, ActorID: who.UserID, ActorRole: who.Role, Action: action, Resource: "prescription",
		ResourceID: resourceID, PatientID: patientID, Metadata: meta}
}

func invalid(fields map[string]string) error { return &domain.ValidationError{Fields: fields} }

func runes(s string) int { return utf8.RuneCountInString(s) }

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func validDate(s string) bool {
	t, err := time.Parse(dateLayout, s)
	return err == nil && t.Format(dateLayout) == s
}

// load reads a prescription of the caller's facility that the caller may see (a draft only its author).
func (s *Service) load(ctx context.Context, who authctx.Principal, id string) (domain.Prescription, error) {
	if !uuidRe.MatchString(id) {
		return domain.Prescription{}, domain.ErrNotFound
	}
	p, err := s.store.Get(ctx, who.FacilityID, id)
	if err != nil {
		return domain.Prescription{}, err
	}
	if !p.VisibleTo(who.UserID) {
		return domain.Prescription{}, domain.ErrNotFound
	}
	return p, nil
}

// checkVisit makes sure the visit is one of the patient in the caller's facility and still takes prescriptions.
func (s *Service) checkVisit(ctx context.Context, who authctx.Principal, patientID, visitID string) error {
	if visitID == "" {
		return nil
	}
	v, err := s.visits.Visit(ctx, who.FacilityID, visitID)
	if err != nil {
		return err
	}
	if v.PatientID != patientID {
		return invalid(map[string]string{"visit_id": "does not belong to this patient"})
	}
	if v.Closed() {
		return domain.ErrVisitClosed
	}
	return nil
}

// --- drafts ---

// Create saves a new draft for a patient (doctors only).
func (s *Service) Create(ctx context.Context, who authctx.Principal, in domain.DraftInput) (domain.Prescription, error) {
	if !who.HasFacility() || !domain.CanWrite(who.Role) {
		return domain.Prescription{}, domain.ErrForbidden
	}
	in.PatientID = strings.TrimSpace(in.PatientID)
	if err := validateDraft(&in, true); err != nil {
		return domain.Prescription{}, err
	}
	if _, err := s.patients.Profile(ctx, who.FacilityID, in.PatientID); err != nil {
		return domain.Prescription{}, err
	}
	if err := s.checkVisit(ctx, who, in.PatientID, in.VisitID); err != nil {
		return domain.Prescription{}, err
	}
	if err := s.defaultWeight(ctx, who.FacilityID, in.PatientID, &in); err != nil {
		return domain.Prescription{}, err
	}
	p, err := s.store.CreateDraft(ctx, who.FacilityID, domain.NewDraft{PatientID: in.PatientID, VisitID: in.VisitID, DoctorID: who.UserID,
		WeightKg: in.WeightKg, WeightSource: in.WeightSource, Items: in.Items, At: s.now()})
	if err != nil {
		return domain.Prescription{}, err
	}
	if err := s.record(ctx, who, "rx.create", "prescription", p.ID, p.Patient.ID, map[string]any{"items": len(p.Items)}); err != nil {
		s.discard(ctx, who, p.ID)
		return domain.Prescription{}, err
	}
	return p, nil
}

// discard removes a draft whose audit row could not be written (no audit, no data). Failures are logged: the caller
// already has an error.
func (s *Service) discard(ctx context.Context, who authctx.Principal, id string) {
	if err := s.store.DeleteDraft(context.WithoutCancel(ctx), who.FacilityID, id); err != nil {
		slog.Error("discard prescription draft failed", "error", err, "prescription_id", id)
	}
}

// defaultWeight fills a missing weight with the latest measured one.
func (s *Service) defaultWeight(ctx context.Context, facilityID, patientID string, in *domain.DraftInput) error {
	if in.WeightKg != nil || s.weights == nil {
		return nil
	}
	kg, ok, err := s.weights.LatestWeightKg(ctx, facilityID, patientID)
	if err != nil {
		return fmt.Errorf("latest weight: %w", err)
	}
	if ok {
		in.WeightKg, in.WeightSource = &kg, domain.WeightMeasured
	}
	return nil
}

// Update replaces the content of a draft (its author only).
func (s *Service) Update(ctx context.Context, who authctx.Principal, id string, in domain.DraftInput) (domain.Prescription, error) {
	if !who.HasFacility() || !domain.CanWrite(who.Role) {
		return domain.Prescription{}, domain.ErrForbidden
	}
	p, err := s.load(ctx, who, id)
	if err != nil {
		return domain.Prescription{}, err
	}
	if p.Doctor.ID != who.UserID {
		return domain.Prescription{}, domain.ErrForbidden
	}
	if p.Status != domain.StatusDraft && p.Status != domain.StatusReturnedToDoctor { // a returned prescription is corrected, then resent
		return domain.Prescription{}, domain.ErrSigned
	}
	in.PatientID = strings.TrimSpace(in.PatientID)
	if in.PatientID != "" && in.PatientID != p.Patient.ID {
		return domain.Prescription{}, invalid(map[string]string{"patient_id": "cannot be changed"})
	}
	in.PatientID = p.Patient.ID
	if err := validateDraft(&in, false); err != nil {
		return domain.Prescription{}, err
	}
	if err := s.checkVisit(ctx, who, p.Patient.ID, in.VisitID); err != nil {
		return domain.Prescription{}, err
	}
	if err := s.defaultWeight(ctx, who.FacilityID, p.Patient.ID, &in); err != nil {
		return domain.Prescription{}, err
	}
	updated, err := s.store.ReplaceDraft(ctx, who.FacilityID, id, domain.DraftContent{VisitID: in.VisitID, WeightKg: in.WeightKg,
		WeightSource: in.WeightSource, Items: in.Items, At: s.now()})
	if err != nil {
		return domain.Prescription{}, err
	}
	if err := s.record(ctx, who, "rx.update", "prescription", id, p.Patient.ID, map[string]any{"items": len(updated.Items)}); err != nil {
		return domain.Prescription{}, err
	}
	return updated, nil
}

// Delete removes a draft for good (its author only).
func (s *Service) Delete(ctx context.Context, who authctx.Principal, id string) error {
	if !who.HasFacility() || !domain.CanWrite(who.Role) {
		return domain.ErrForbidden
	}
	p, err := s.load(ctx, who, id)
	if err != nil {
		return err
	}
	if p.Doctor.ID != who.UserID {
		return domain.ErrForbidden
	}
	if p.Status != domain.StatusDraft {
		return domain.ErrSigned
	}
	if err := s.store.DeleteDraft(ctx, who.FacilityID, id); err != nil {
		return err
	}
	return s.record(ctx, who, "rx.delete", "prescription", id, p.Patient.ID, map[string]any{"items": len(p.Items)})
}

// --- signing ---

// SignRequest is the request to sign a draft.
type SignRequest struct {
	DestinationKind string
	PharmacyID      string
	CompleteVisit   bool
	SigningPin      string
	SigningToken    string
}

// Signed is the result of signing.
type Signed struct {
	ID          string
	Number      string
	Status      string
	SignedAt    time.Time
	Destination domain.Destination
	Issues      []domain.SafetyIssue // warnings (stop-level issues block the signature)
}

// Sign signs a draft as a paper copy or signs and sends it to a pharmacy (its author only). The order matters: state and
// request checks, pharmacy, safety check, and only then the signing PIN or token (a single-use token is not burned by a
// request that is refused anyway); the signature itself is one database transaction that also allocates the number.
// The audit rows and the optional completion of the visit follow it. The signature is never rolled back: when finishing
// the visit fails the error is ErrVisitNotComplete.
func (s *Service) Sign(ctx context.Context, who authctx.Principal, id string, req SignRequest) (Signed, error) {
	if !who.HasFacility() || !domain.CanWrite(who.Role) {
		return Signed{}, domain.ErrForbidden
	}
	p, err := s.load(ctx, who, id)
	if err != nil {
		return Signed{}, err
	}
	if p.Doctor.ID != who.UserID {
		return Signed{}, domain.ErrForbidden
	}
	if p.Status != domain.StatusDraft {
		return Signed{}, domain.ErrSigned
	}
	fields := map[string]string{}
	req.PharmacyID = strings.TrimSpace(req.PharmacyID)
	switch {
	case !contains(domain.DestKinds, req.DestinationKind):
		fields["destination.kind"] = "must be pharmacy or paper"
	case req.DestinationKind == domain.DestPharmacy && req.PharmacyID == "":
		fields["destination.pharmacy_id"] = "required"
	case req.DestinationKind == domain.DestPharmacy && !uuidRe.MatchString(req.PharmacyID):
		fields["destination.pharmacy_id"] = "must be a valid id"
	}
	if req.CompleteVisit && p.VisitID == "" {
		fields["complete_visit"] = "this prescription has no visit"
	}
	if len(fields) > 0 {
		return Signed{}, invalid(fields)
	}
	if s.signer == nil {
		return Signed{}, domain.ErrSigningDown
	}

	dest := domain.Destination{Kind: domain.DestPaper}
	status := domain.StatusSigned
	if req.DestinationKind == domain.DestPharmacy {
		if s.pharmacies == nil {
			return Signed{}, domain.ErrPharmacyNotFound
		}
		ph, err := s.pharmacies.Pharmacy(ctx, who.FacilityID, req.PharmacyID)
		if err != nil {
			return Signed{}, err
		}
		dest = domain.Destination{Kind: domain.DestPharmacy, PharmacyID: ph.ID, PharmacyName: ph.Name}
		status = domain.StatusSentToPharmacy
	}

	var issues []domain.SafetyIssue
	if s.safety != nil {
		profile, err := s.patients.Profile(ctx, who.FacilityID, p.Patient.ID)
		if err != nil {
			return Signed{}, err
		}
		res, err := s.safety.Check(ctx, domain.SafetyRequest{FacilityID: who.FacilityID, Patient: profile, WeightKg: p.WeightKg, Items: p.Items})
		if err != nil {
			return Signed{}, fmt.Errorf("safety check: %w", err)
		}
		issues = res.Issues
		if stops := domain.Blocking(issues); len(stops) > 0 {
			return Signed{}, &domain.SafetyFailedError{Issues: stops}
		}
	}

	if err := s.signer.Authorize(ctx, who.UserID, strings.TrimSpace(req.SigningPin), strings.TrimSpace(req.SigningToken)); err != nil {
		return Signed{}, err
	}

	at := s.now().UTC().Truncate(time.Microsecond)
	number, err := s.store.Sign(ctx, who.FacilityID, id, domain.SignInput{ActorID: who.UserID, Destination: dest, Status: status, Safety: issues,
		At: at, ExpectedUpdatedAt: p.UpdatedAt})
	if err != nil {
		return Signed{}, err
	}
	meta := map[string]any{"number": number, "destination": dest.Kind, "items": len(p.Items), "warnings": len(issues)}
	if err := s.record(ctx, who, "rx.sign", "prescription", id, p.Patient.ID, meta); err != nil {
		return Signed{}, err
	}
	if dest.Kind == domain.DestPharmacy {
		if err := s.record(ctx, who, "rx.send", "prescription", id, p.Patient.ID, map[string]any{"number": number, "pharmacy_id": dest.PharmacyID}); err != nil {
			return Signed{}, err
		}
	}
	out := Signed{ID: id, Number: number, Status: status, SignedAt: at, Destination: dest, Issues: issues}
	if req.CompleteVisit {
		if err := s.visits.Complete(ctx, who.FacilityID, who.UserID, p.VisitID); err != nil {
			slog.Error("complete visit after signing a prescription failed", "error", err, "prescription_id", id, "visit_id", p.VisitID)
			return out, domain.ErrVisitNotComplete
		}
	}
	return out, nil
}

// --- void ---

// Void voids a signed prescription that was not collected (its author, or an admin). Voiding a void prescription
// changes nothing.
func (s *Service) Void(ctx context.Context, who authctx.Principal, id, reason string) (domain.Prescription, error) {
	if !who.HasFacility() || !domain.CanVoid(who.Role) {
		return domain.Prescription{}, domain.ErrForbidden
	}
	p, err := s.load(ctx, who, id)
	if err != nil {
		return domain.Prescription{}, err
	}
	if who.Role == "doctor" && p.Doctor.ID != who.UserID {
		return domain.Prescription{}, domain.ErrForbidden
	}
	reason = strings.TrimSpace(reason)
	switch {
	case reason == "":
		return domain.Prescription{}, invalid(map[string]string{"reason": "required"})
	case runes(reason) > domain.MaxVoidReasonRunes:
		return domain.Prescription{}, invalid(map[string]string{"reason": fmt.Sprintf("must be at most %d characters", domain.MaxVoidReasonRunes)})
	}
	if p.Status == domain.StatusVoid {
		return p, nil
	}
	err = s.store.Void(ctx, who.FacilityID, id, domain.VoidInput{ActorID: who.UserID, Reason: reason, At: s.now().UTC().Truncate(time.Microsecond)})
	switch {
	case errors.Is(err, domain.ErrAlreadyVoid):
		return s.store.Get(ctx, who.FacilityID, id) // a simultaneous void: same result, no second audit row
	case err != nil:
		return domain.Prescription{}, err
	}
	if err := s.record(ctx, who, "rx.void", "prescription", id, p.Patient.ID, map[string]any{"number": p.Number, "from": p.Status}); err != nil {
		return domain.Prescription{}, err
	}
	return s.store.Get(ctx, who.FacilityID, id)
}

// --- reads ---

// Get returns one prescription (a draft only to its author).
func (s *Service) Get(ctx context.Context, who authctx.Principal, id string) (domain.Prescription, error) {
	if !who.HasFacility() || !domain.CanRead(who.Role) {
		return domain.Prescription{}, domain.ErrForbidden
	}
	p, err := s.load(ctx, who, id)
	if err != nil {
		return domain.Prescription{}, err
	}
	if err := s.record(ctx, who, "rx.read", "prescription", p.ID, p.Patient.ID, nil); err != nil {
		return domain.Prescription{}, err
	}
	return p, nil
}

// Page is a page of prescription summaries.
type Page struct {
	Rows []domain.Summary
	Next *domain.Cursor
}

// List lists prescriptions newest first: a doctor sees their own, an admin the facility's (never other doctors'
// drafts). The audit row holds the filters used, never any names.
func (s *Service) List(ctx context.Context, who authctx.Principal, f domain.ListFilter, statuses string) (Page, error) {
	if !who.HasFacility() || !domain.CanRead(who.Role) {
		return Page{}, domain.ErrForbidden
	}
	fields := map[string]string{}
	for name, id := range map[string]string{"patient_id": f.PatientID, "visit_id": f.VisitID} {
		if id != "" && !uuidRe.MatchString(id) {
			fields[name] = "must be a valid id"
		}
	}
	if statuses != "" {
		for _, st := range strings.Split(statuses, ",") {
			st = strings.TrimSpace(st)
			if !contains(domain.Statuses, st) {
				fields["status"] = "must be a comma list of " + strings.Join(domain.Statuses, ", ")
				break
			}
			f.Statuses = append(f.Statuses, st)
		}
	}
	for name, d := range map[string]string{"from": f.From, "to": f.To} {
		if d != "" && !validDate(d) {
			fields[name] = "must be a date (YYYY-MM-DD)"
		}
	}
	if f.From != "" && f.To != "" && f.From > f.To && fields["from"] == "" && fields["to"] == "" {
		fields["to"] = "must not be before from"
	}
	limit := f.Limit
	switch {
	case limit == 0:
		limit = domain.DefaultListLimit
	case limit < 0 || limit > domain.MaxListLimit:
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxListLimit)
	}
	if len(fields) > 0 {
		return Page{}, invalid(fields)
	}
	f.Limit, f.ViewerID = limit, who.UserID
	if who.Role == "doctor" {
		f.DoctorID = who.UserID
	}
	rows, err := s.store.List(ctx, who.FacilityID, f)
	if err != nil {
		return Page{}, fmt.Errorf("list prescriptions: %w", err)
	}
	page := Page{Rows: rows}
	if len(rows) > limit {
		page.Rows = rows[:limit]
		last := page.Rows[limit-1]
		page.Next = &domain.Cursor{At: last.CreatedAt, ID: last.ID}
	}
	meta := map[string]any{"filters": filterMeta(f, statuses), "count": len(page.Rows)}
	if err := s.record(ctx, who, "rx.list", "prescription", "", f.PatientID, meta); err != nil {
		return Page{}, err
	}
	return page, nil
}

// filterMeta names the filters that were set (ids and enum values only).
func filterMeta(f domain.ListFilter, statuses string) map[string]string {
	m := map[string]string{}
	for k, v := range map[string]string{"patient_id": f.PatientID, "visit_id": f.VisitID, "status": statuses, "from": f.From, "to": f.To} {
		if v != "" {
			m[k] = v
		}
	}
	return m
}

// --- medicines and ports for other modules ---

// Medications returns the current medicines of a patient (doctors; audited as medication.read).
func (s *Service) Medications(ctx context.Context, who authctx.Principal, patientID string) ([]domain.Medicine, error) {
	if !who.HasFacility() || !domain.CanReadMedications(who.Role) {
		return nil, domain.ErrForbidden
	}
	if !uuidRe.MatchString(patientID) {
		return nil, domain.ErrNotFound
	}
	if _, err := s.patients.Profile(ctx, who.FacilityID, patientID); err != nil {
		return nil, err
	}
	meds, err := s.CurrentMedicines(ctx, who.FacilityID, patientID)
	if err != nil {
		return nil, err
	}
	if err := s.record(ctx, who, "medication.read", "patient", patientID, patientID, map[string]any{"count": len(meds)}); err != nil {
		return nil, err
	}
	return meds, nil
}

// CurrentMedicines is the port other modules use (the chart summary of records, the patient app's /me/medications):
// the medicines of the signed, not void prescriptions of the last 90 days, newest first. It writes no audit row and
// checks no role: the calling module authorizes and audits its own access (and the patient app checks the link).
func (s *Service) CurrentMedicines(ctx context.Context, facilityID, patientID string) ([]domain.Medicine, error) {
	if !uuidRe.MatchString(patientID) {
		return nil, nil
	}
	now := s.now()
	rows, err := s.store.CurrentMedicines(ctx, facilityID, patientID, now.AddDate(0, 0, -domain.MedicationDays))
	if err != nil {
		return nil, fmt.Errorf("current medicines: %w", err)
	}
	return domain.BuildMedicines(rows, now), nil
}

// PrescriptionIDsForVisit lists the signed, not void prescriptions of a visit, for the prescription_ids of the visit
// note. Like CurrentMedicines it writes no audit row.
func (s *Service) PrescriptionIDsForVisit(ctx context.Context, facilityID, visitID string) ([]string, error) {
	if !uuidRe.MatchString(visitID) {
		return nil, nil
	}
	return s.store.IDsForVisit(ctx, facilityID, visitID)
}

// WithPatientReader connects the patient app's reads (#31).
func WithPatientReader(r domain.PatientReader) Option {
	return func(s *Service) { s.patientReader = r }
}

// PatientPrescriptions lists a patient's prescriptions (no drafts) for the patient app, newest first. Like
// CurrentMedicines it neither authorizes nor audits: the patientview module resolved the account's link and audits the
// read. Without a reader (not wired) it returns nothing.
func (s *Service) PatientPrescriptions(ctx context.Context, facilityID, patientID string, limit int) ([]domain.Prescription, error) {
	if s.patientReader == nil {
		return nil, nil
	}
	return s.patientReader.PatientPrescriptions(ctx, facilityID, patientID, limit)
}

// PharmacyContact returns how to reach the pharmacy of a prescription.
func (s *Service) PharmacyContact(ctx context.Context, pharmacyFacilityID string) (domain.PharmacyContact, error) {
	if s.patientReader == nil {
		return domain.PharmacyContact{}, domain.ErrNotFound
	}
	return s.patientReader.PharmacyContact(ctx, pharmacyFacilityID)
}
