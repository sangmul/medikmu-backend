// Package service implements the labs use cases. Authorization (role + facility) and auditing happen here, never only
// in the HTTP layer. Audit rows carry ids and test codes only: no reason text, no names.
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

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const dateLayout = "2006-01-02"

// Service holds the labs use cases.
type Service struct {
	store    domain.Store
	audit    audit.Recorder
	visits   domain.Visits
	patients domain.Patients
	billing  domain.Billing  // optional
	notifier domain.Notifier // optional
	files    domain.Files    // optional
	now      func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithBilling connects the billing module: internal orders add lab lines to the visit bill and cancelling voids them.
// Without it nothing is billed.
func WithBilling(b domain.Billing) Option { return func(s *Service) { s.billing = b } }

// WithNotifier connects the notification of lab staff about urgent orders. Without it urgent orders are not announced.
func WithNotifier(n domain.Notifier) Option { return func(s *Service) { s.notifier = n } }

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

func invalid(fields map[string]string) error { return &domain.ValidationError{Fields: fields} }

func pageLimit(limit, def, maxLimit int) (int, error) {
	if limit == 0 {
		return def, nil
	}
	if limit < 0 || limit > maxLimit {
		return 0, invalid(map[string]string{"limit": fmt.Sprintf("must be between 1 and %d", maxLimit)})
	}
	return limit, nil
}

func validDate(s string) bool {
	t, err := time.Parse(dateLayout, s)
	return err == nil && t.Format(dateLayout) == s
}

func runes(s string) int { return utf8.RuneCountInString(s) }

// --- catalog and destinations ---

// Catalog lists the tests the facility can order. q searches code, name and label; limit 0 means the default.
func (s *Service) Catalog(ctx context.Context, who authctx.Principal, q string, limit int) ([]domain.Test, error) {
	if !who.HasFacility() || !domain.CanReadCatalog(who.Role) {
		return nil, domain.ErrForbidden
	}
	q = strings.TrimSpace(q)
	if runes(q) > domain.MaxQueryRunes {
		return nil, invalid(map[string]string{"q": fmt.Sprintf("must be at most %d characters", domain.MaxQueryRunes)})
	}
	limit, err := pageLimit(limit, domain.DefaultCatalogLimit, domain.MaxCatalogLimit)
	if err != nil {
		return nil, err
	}
	tests, err := s.store.Catalog(ctx, who.FacilityID, q, limit)
	if err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	return tests, nil
}

// Destinations lists the outside-lab suggestions: the global ones, then the facility's own.
func (s *Service) Destinations(ctx context.Context, who authctx.Principal) ([]domain.Destination, error) {
	if !who.HasFacility() || !domain.CanReadCatalog(who.Role) {
		return nil, domain.ErrForbidden
	}
	own, err := s.store.Destinations(ctx, who.FacilityID)
	if err != nil {
		return nil, fmt.Errorf("destinations: %w", err)
	}
	return append(domain.GlobalDestinations(), own...), nil
}

// AddDestination adds an outside lab to the facility's suggestions (admin).
func (s *Service) AddDestination(ctx context.Context, who authctx.Principal, name string) (domain.Destination, error) {
	if !who.HasFacility() || !domain.CanAddDestination(who.Role) {
		return domain.Destination{}, domain.ErrForbidden
	}
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return domain.Destination{}, invalid(map[string]string{"name": "required"})
	case runes(name) > domain.MaxDestinationRunes:
		return domain.Destination{}, invalid(map[string]string{"name": fmt.Sprintf("must be at most %d characters", domain.MaxDestinationRunes)})
	}
	d, err := s.store.AddDestination(ctx, who.FacilityID, who.UserID, name, s.now())
	if err != nil {
		return domain.Destination{}, err
	}
	return d, nil
}

// --- orders ---

// Created is a new order with the warnings of the request.
type Created struct {
	Order    domain.Order
	Warnings []string
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// validateOrder checks the shape of the request and resolves the tests (unknown codes are field errors too).
func (s *Service) validateOrder(ctx context.Context, who authctx.Principal, in *domain.OrderInput) ([]domain.Test, error) {
	in.PatientID = strings.TrimSpace(in.PatientID)
	in.VisitID = strings.TrimSpace(in.VisitID)
	in.ExternalLabName = strings.TrimSpace(in.ExternalLabName)
	in.Reason = strings.TrimSpace(in.Reason)
	f := map[string]string{}
	switch {
	case in.PatientID == "":
		f["patient_id"] = "required"
	case !uuidRe.MatchString(in.PatientID):
		f["patient_id"] = "must be a valid id"
	}
	if in.VisitID != "" && !uuidRe.MatchString(in.VisitID) {
		f["visit_id"] = "must be a valid id"
	}
	if !contains(domain.Priorities, in.Priority) {
		f["priority"] = "must be routine or urgent"
	}
	if !contains(domain.Destinations, in.Destination) {
		f["destination"] = "must be internal or external"
	}
	switch {
	case in.Destination == domain.DestExternal && in.ExternalLabName == "":
		f["external_lab_name"] = "required for an outside lab"
	case runes(in.ExternalLabName) > domain.MaxExternalLabRunes:
		f["external_lab_name"] = fmt.Sprintf("must be at most %d characters", domain.MaxExternalLabRunes)
	}
	if runes(in.Reason) > domain.MaxReasonRunes {
		f["reason"] = fmt.Sprintf("must be at most %d characters", domain.MaxReasonRunes)
	}
	var tests []domain.Test
	switch {
	case len(in.Tests) == 0:
		f["tests"] = "add at least one test"
	case len(in.Tests) > domain.MaxTests:
		f["tests"] = fmt.Sprintf("at most %d tests per order", domain.MaxTests)
	default:
		found, err := s.store.TestsByCode(ctx, who.FacilityID, in.Tests)
		if err != nil {
			return nil, fmt.Errorf("tests by code: %w", err)
		}
		seen := map[string]bool{}
		for i, code := range in.Tests {
			key := fmt.Sprintf("tests[%d]", i)
			t, ok := found[code]
			switch {
			case seen[code]:
				f[key] = "duplicate test " + printable(code)
			case !ok:
				f[key] = "unknown test code " + printable(code)
			default:
				tests = append(tests, t)
			}
			seen[code] = true
		}
	}
	if len(f) > 0 {
		return nil, invalid(f)
	}
	return tests, nil
}

// printable keeps an echoed client value short and free of control characters.
func printable(s string) string {
	if utf8.RuneCountInString(s) > 40 {
		s = string([]rune(s)[:40])
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// CreateOrder orders tests for a patient (doctors only). With wait_for_visit on an internal order the visit moves
// in_room to at_lab; an outside lab never touches the visit or the bill. Order, items and numbers are one database
// transaction; the visit move, billing and the notification follow it, and a failure of the move or the bill undoes
// the order (cancels it) so no half-made order remains.
func (s *Service) CreateOrder(ctx context.Context, who authctx.Principal, in domain.OrderInput) (Created, error) {
	if !who.HasFacility() || !domain.CanOrder(who.Role) {
		return Created{}, domain.ErrForbidden
	}
	tests, err := s.validateOrder(ctx, who, &in)
	if err != nil {
		return Created{}, err
	}
	patient, err := s.patients.Profile(ctx, who.FacilityID, in.PatientID)
	if err != nil {
		return Created{}, err
	}
	var visit *domain.VisitRef
	if in.VisitID != "" {
		v, err := s.visits.Visit(ctx, who.FacilityID, in.VisitID)
		if err != nil {
			return Created{}, err
		}
		if v.PatientID != in.PatientID {
			// A visit of another patient (or a not yet registered one) cannot carry this patient's order.
			return Created{}, invalid(map[string]string{"visit_id": "does not belong to this patient"})
		}
		if v.Closed() {
			return Created{}, domain.ErrVisitClosed
		}
		visit = &v
	}

	// wait_for_visit is honoured for an internal order of the doctor's own visit while the patient is in the room.
	var warnings = []string{}
	hold := false
	if in.WaitForVisit && in.Destination == domain.DestInternal {
		if visit != nil && visit.Status == "in_room" && visit.DoctorID == who.UserID {
			hold = true
		} else {
			warnings = append(warnings, domain.WarnVisitNotInRoom)
		}
	}

	order, err := s.store.CreateOrder(ctx, who.FacilityID, domain.NewOrder{
		PatientID: in.PatientID, VisitID: in.VisitID, OrderedBy: who.UserID, Priority: in.Priority, Destination: in.Destination,
		ExternalLabName: in.ExternalLabName, WaitForVisit: hold, Reason: in.Reason, Tests: tests,
		BPJSPatient: patient.PaymentType == "bpjs", At: s.now(),
	})
	if err != nil {
		return Created{}, err
	}
	meta := map[string]any{"tests": order.TestCodes(), "priority": order.Priority, "destination": order.Destination}
	if err := s.record(ctx, who, "lab.order.create", "lab_order", order.ID, order.Patient.ID, meta); err != nil {
		s.undo(ctx, who, order, false)
		return Created{}, err
	}

	if hold {
		switch err := s.visits.Hold(ctx, who.FacilityID, who.UserID, who.Role, in.VisitID); {
		case err == nil:
		case isNotInRoom(err):
			// The patient left the room between the read and the move: keep the order, drop the wait.
			if err := s.store.SetWaitForVisit(ctx, who.FacilityID, order.ID, false); err != nil {
				s.undo(ctx, who, order, false)
				return Created{}, err
			}
			order.WaitForVisit = false
			warnings = append(warnings, domain.WarnVisitNotInRoom)
			hold = false
		default:
			s.undo(ctx, who, order, false)
			return Created{}, fmt.Errorf("hold visit: %w", err)
		}
	}

	if s.billing != nil && order.Destination == domain.DestInternal && in.VisitID != "" {
		lines := make([]domain.BillLine, len(tests))
		for i, t := range tests {
			lines[i] = domain.BillLine{TestCode: t.Code, Name: t.Name, PriceIDR: t.PriceIDR, BPJSCovered: order.Items[i].BPJSCovered}
		}
		if err := s.billing.AddLabLines(ctx, who.FacilityID, in.VisitID, order.ID, lines); err != nil {
			s.undo(ctx, who, order, hold)
			return Created{}, fmt.Errorf("bill lab order: %w", err)
		}
	}

	if order.Priority == domain.PriorityUrgent && s.notifier != nil {
		if err := s.notifier.UrgentOrder(ctx, who.FacilityID, order.ID); err != nil {
			slog.Error("urgent lab order notification failed", "error", err, "order_id", order.ID) // delivery is best effort
		}
	}
	return Created{Order: order, Warnings: warnings}, nil
}

func isNotInRoom(err error) bool { return errors.Is(err, domain.ErrNotInRoom) }

// undo cancels an order whose follow-up steps failed and puts a held visit back. It runs with a fresh context so a
// cancelled request does not leave the order behind; failures are logged because the caller already has an error.
func (s *Service) undo(ctx context.Context, who authctx.Principal, o domain.Order, held bool) {
	ctx = context.WithoutCancel(ctx)
	if _, _, err := s.store.CancelOrder(ctx, who.FacilityID, o.ID, who.UserID, s.now()); err != nil {
		slog.Error("undo lab order failed", "error", err, "order_id", o.ID)
	}
	if held {
		if err := s.visits.Release(ctx, who.FacilityID, who.UserID, who.Role, o.VisitID); err != nil {
			slog.Error("release visit after failed lab order", "error", err, "visit_id", o.VisitID)
		}
	}
}

// GetOrder returns one order of the facility (staff included: they print the requisition; no result values here).
func (s *Service) GetOrder(ctx context.Context, who authctx.Principal, id string) (domain.Order, error) {
	if !who.HasFacility() || !domain.CanReadOrder(who.Role) {
		return domain.Order{}, domain.ErrForbidden
	}
	o, err := s.store.GetOrder(ctx, who.FacilityID, id)
	if err != nil {
		return domain.Order{}, err
	}
	if err := s.record(ctx, who, "lab.order.read", "lab_order", o.ID, o.Patient.ID, nil); err != nil {
		return domain.Order{}, err
	}
	return o, nil
}

// OrderPage is a page of orders.
type OrderPage struct {
	Orders []domain.Order
	Next   *domain.Cursor
}

// ListOrders lists orders of the facility, newest first. The audit row holds the filters used, never any names.
func (s *Service) ListOrders(ctx context.Context, who authctx.Principal, f domain.OrderFilter) (OrderPage, error) {
	if !who.HasFacility() || !domain.CanListOrders(who.Role) {
		return OrderPage{}, domain.ErrForbidden
	}
	fields := map[string]string{}
	for name, id := range map[string]string{"patient_id": f.PatientID, "visit_id": f.VisitID} {
		if id != "" && !uuidRe.MatchString(id) {
			fields[name] = "must be a valid id"
		}
	}
	if f.Status != "" && !contains(domain.OrderStatuses, f.Status) {
		fields["status"] = "must be open, completed or cancelled"
	}
	if f.Destination != "" && !contains(domain.Destinations, f.Destination) {
		fields["destination"] = "must be internal or external"
	}
	for name, d := range map[string]string{"from": f.From, "to": f.To} {
		if d != "" && !validDate(d) {
			fields[name] = "must be a date (YYYY-MM-DD)"
		}
	}
	if f.From != "" && f.To != "" && f.From > f.To && fields["from"] == "" && fields["to"] == "" {
		fields["to"] = "must not be before from"
	}
	if len(fields) > 0 {
		return OrderPage{}, invalid(fields)
	}
	limit, err := pageLimit(f.Limit, domain.DefaultOrderLimit, domain.MaxOrderLimit)
	if err != nil {
		return OrderPage{}, err
	}
	f.Limit = limit
	rows, err := s.store.ListOrders(ctx, who.FacilityID, f)
	if err != nil {
		return OrderPage{}, fmt.Errorf("list orders: %w", err)
	}
	page := OrderPage{Orders: rows}
	if len(rows) > limit {
		page.Orders = rows[:limit]
		last := page.Orders[limit-1]
		page.Next = &domain.Cursor{At: last.OrderedAt, ID: last.ID}
	}
	meta := map[string]any{"filters": filterMeta(f), "count": len(page.Orders)}
	if err := s.record(ctx, who, "lab.order.list", "lab_order", "", f.PatientID, meta); err != nil {
		return OrderPage{}, err
	}
	return page, nil
}

// filterMeta names the filters that were set (ids and enum values only).
func filterMeta(f domain.OrderFilter) map[string]string {
	m := map[string]string{}
	for k, v := range map[string]string{"patient_id": f.PatientID, "visit_id": f.VisitID, "status": f.Status, "destination": f.Destination, "from": f.From, "to": f.To} {
		if v != "" {
			m[k] = v
		}
	}
	return m
}

// CancelOrder cancels an order while every test is still pending: the ordering doctor or an admin. The visit the order
// held returns from at_lab to in_room (unless another open order still holds it) and billing lines are voided.
// Cancelling an order that is already cancelled changes nothing and succeeds.
func (s *Service) CancelOrder(ctx context.Context, who authctx.Principal, id, reason string) (domain.Order, error) {
	if !who.HasFacility() || !domain.CanCancelOrder(who.Role) {
		return domain.Order{}, domain.ErrForbidden
	}
	reason = strings.TrimSpace(reason)
	if runes(reason) > domain.MaxCancelReasonRunes {
		return domain.Order{}, invalid(map[string]string{"reason": fmt.Sprintf("must be at most %d characters", domain.MaxCancelReasonRunes)})
	}
	o, err := s.store.GetOrder(ctx, who.FacilityID, id)
	if err != nil {
		return domain.Order{}, err
	}
	if domain.OwnOrdersOnly(who.Role) && o.OrderedBy.ID != who.UserID {
		return domain.Order{}, domain.ErrForbidden
	}
	done, changed, err := s.store.CancelOrder(ctx, who.FacilityID, id, who.UserID, s.now())
	if err != nil {
		return domain.Order{}, err
	}
	if !changed {
		return done, nil
	}
	if err := s.record(ctx, who, "lab.order.cancel", "lab_order", done.ID, done.Patient.ID, map[string]any{"tests": done.TestCodes()}); err != nil {
		return domain.Order{}, err
	}
	if o.WaitForVisit && o.VisitID != "" {
		if err := s.releaseIfFree(ctx, who, o.VisitID); err != nil {
			return domain.Order{}, err
		}
	}
	if s.billing != nil && o.Destination == domain.DestInternal && o.VisitID != "" {
		if err := s.billing.VoidLabLines(ctx, who.FacilityID, o.ID); err != nil {
			return domain.Order{}, fmt.Errorf("void lab lines: %w", err)
		}
	}
	return done, nil
}

// releaseIfFree puts a visit back in the room when no other open order holds it at the lab.
func (s *Service) releaseIfFree(ctx context.Context, who authctx.Principal, visitID string) error {
	held, err := s.store.HeldOrders(ctx, who.FacilityID, visitID)
	if err != nil {
		return fmt.Errorf("held orders: %w", err)
	}
	if held > 0 {
		return nil
	}
	v, err := s.visits.Visit(ctx, who.FacilityID, visitID)
	if err != nil || v.Status != "at_lab" {
		return err
	}
	if err := s.visits.Release(ctx, who.FacilityID, who.UserID, who.Role, visitID); err != nil {
		return fmt.Errorf("release visit: %w", err)
	}
	return nil
}

// --- ports for other modules (no audit and no role rule: the calling module authorizes and audits its own access) ---

// VisitCounts counts the live lab orders of each visit for the queue (GET /visits), in one query. Visits without
// orders are absent from the map.
func (s *Service) VisitCounts(ctx context.Context, facilityID string, visitIDs []string) (map[string]domain.VisitCount, error) {
	return s.store.VisitCounts(ctx, facilityID, visitIDs)
}

// OrderIDsForVisit lists the live lab orders of a visit, for the lab_order_ids of the visit note.
func (s *Service) OrderIDsForVisit(ctx context.Context, facilityID, visitID string) ([]string, error) {
	return s.store.OrderIDsForVisit(ctx, facilityID, visitID)
}

// AllTests lists the facility's whole catalog for another module (billing's tariff list). It neither authorizes nor audits: the
// calling module has authorized the caller, and the catalog holds no patient data.
func (s *Service) AllTests(ctx context.Context, facilityID string) ([]domain.Test, error) {
	tests, err := s.store.Catalog(ctx, facilityID, "", domain.MaxCatalogLimit)
	if err != nil {
		return nil, fmt.Errorf("all tests: %w", err)
	}
	return tests, nil
}
