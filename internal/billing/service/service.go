// Package service implements the billing use cases (#39). Authorization is here: the cashier roles (admin, staff) write, finance
// reads, a doctor reads the bills of their own visits. Every amount is computed on the server from the stored lines, in integer
// rupiah. Audit rows carry ids and amounts, never names.
package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/billing/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// Service holds the use cases.
type Service struct {
	store     domain.Store
	visits    domain.Visits
	patients  domain.Patients
	fees      domain.Fees
	diagnoses domain.Diagnoses
	facility  domain.Facility
	tariffs   domain.TariffStore
	audit     audit.Recorder
	now       func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithDiagnoses adds the diagnosis block to a bill.
func WithDiagnoses(d domain.Diagnoses) Option { return func(s *Service) { s.diagnoses = d } }

// WithFacility adds receipt headers and the pharmacy billing setting.
func WithFacility(f domain.Facility) Option { return func(s *Service) { s.facility = f } }

// WithTariffs makes a new bill take the in-person fee from the doctor's saved fee list (the profile fee stays the fallback and the video fee).
func WithTariffs(t domain.TariffStore) Option { return func(s *Service) { s.tariffs = t } }

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds a Service.
func New(store domain.Store, visits domain.Visits, patients domain.Patients, fees domain.Fees, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, visits: visits, patients: patients, fees: fees, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

func canWrite(a authctx.Principal) bool {
	return a.HasFacility() && (a.Role == domain.RoleAdmin || a.Role == domain.RoleStaff)
}

func canRead(a authctx.Principal) bool {
	return canWrite(a) || (a.HasFacility() && (a.Role == domain.RoleFinance || a.Role == domain.RoleDoctor))
}

func canReadAll(a authctx.Principal) bool {
	return canWrite(a) || (a.HasFacility() && a.Role == domain.RoleFinance)
}

func (s *Service) rec(ctx context.Context, a authctx.Principal, action string, b domain.Bill, meta map[string]any) error {
	e := audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: action, Resource: "bill", ResourceID: b.ID, PatientID: b.PatientID, Metadata: meta}
	if err := s.audit.Record(ctx, e); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

// AgeLabel is the age text of a bill ("6 yr 2 mo", "5 mo", "12 d").
func AgeLabel(birth, on time.Time) string {
	if birth.IsZero() || on.Before(birth) {
		return ""
	}
	months := (on.Year()-birth.Year())*12 + int(on.Month()) - int(birth.Month())
	if on.Day() < birth.Day() {
		months--
	}
	switch {
	case months >= 12:
		y, m := months/12, months%12
		if m == 0 {
			return fmt.Sprintf("%d yr", y)
		}
		return fmt.Sprintf("%d yr %d mo", y, m)
	case months >= 1:
		return fmt.Sprintf("%d mo", months)
	}
	return fmt.Sprintf("%d d", int(on.Sub(birth).Hours()/24))
}

// Open opens the visit's bill, or returns it when it exists, with its diagnosis block.
func (s *Service) Open(ctx context.Context, a authctx.Principal, visitID string) (View, bool, error) {
	b, created, err := s.open(ctx, a, visitID)
	if err != nil {
		return View{}, false, err
	}
	v := s.view(ctx, a, b)
	return v.View, created, v.err
}

func (s *Service) open(ctx context.Context, a authctx.Principal, visitID string) (domain.Bill, bool, error) {
	if !canWrite(a) {
		return domain.Bill{}, false, domain.ErrForbidden
	}
	if !uuidRe.MatchString(visitID) {
		return domain.Bill{}, false, &domain.ValidationError{Fields: map[string]string{"visit_id": "must be a valid id"}}
	}
	v, err := s.visits.Visit(ctx, a.FacilityID, visitID)
	if err != nil {
		return domain.Bill{}, false, err
	}
	if v.Kind == "open" || v.PatientID == "" {
		return domain.Bill{}, false, domain.ErrNotBillable
	}
	if existing, err := s.store.ByVisit(ctx, a.FacilityID, v.ID); err == nil {
		return existing, false, nil
	} else if !errors.Is(err, domain.ErrBillNotFound) {
		return domain.Bill{}, false, err
	}
	switch v.Status {
	case "booked", "cancelled", "no_show":
		return domain.Bill{}, false, domain.ErrNotBillable
	}
	pt, err := s.patients.Patient(ctx, a, v.PatientID)
	if err != nil {
		return domain.Bill{}, false, err
	}
	date, _ := time.Parse(domain.BillDateLayout, v.Date)
	n := domain.NewBill{VisitID: v.ID, PatientID: v.PatientID, PatientName: pt.Name, AgeLabel: AgeLabel(pt.BirthDate, date), DoctorID: v.DoctorUserID,
		DoctorName: v.DoctorName, Date: v.Date, CreatedBy: a.UserID, BPJS: pt.BPJS}
	fee, err := s.consultationFee(ctx, a, v)
	if err != nil {
		return domain.Bill{}, false, err
	}
	if fee > 0 {
		label := "Konsultasi langsung"
		if v.VisitType == "video" {
			label = "Konsultasi video"
		}
		n.Consultation = &domain.Line{Kind: domain.KindConsultation, Label: label, Amount: fee, Covered: pt.BPJS, Date: v.Date}
	}
	b, created, err := s.store.Open(ctx, a.FacilityID, n)
	if err != nil {
		return domain.Bill{}, false, err
	}
	if created {
		if err := s.rec(ctx, a, "bill.open", b, map[string]any{"visit_id": b.VisitID}); err != nil {
			return domain.Bill{}, false, err
		}
	}
	return b, created, nil
}

// ListInput is GET /bills.
type ListInput struct {
	Date, From, To, Status, DoctorID, PatientID, VisitID, Query string
	Limit                                                       int
	Cursor                                                      string
}

// Page is a page of bills.
type Page struct {
	Bills []domain.Bill
	Next  string
}

// List returns bills; a doctor sees only the bills of their own visits.
func (s *Service) List(ctx context.Context, a authctx.Principal, in ListInput) (Page, error) {
	if !canRead(a) {
		return Page{}, domain.ErrForbidden
	}
	f := map[string]string{}
	for k, v := range map[string]string{"date": in.Date, "from": in.From, "to": in.To} {
		if v != "" && !validDate(v) {
			f[k] = "must be YYYY-MM-DD"
		}
	}
	if in.Status != "" && in.Status != domain.StatusOpen && in.Status != domain.StatusPaid {
		f["status"] = "must be open or paid"
	}
	for k, v := range map[string]string{"doctor_id": in.DoctorID, "patient_id": in.PatientID, "visit_id": in.VisitID} {
		if v != "" && !uuidRe.MatchString(v) {
			f[k] = "must be a valid id"
		}
	}
	if in.Limit < 0 || in.Limit > domain.MaxLimit {
		f["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxLimit)
	}
	q := strings.TrimSpace(in.Query)
	if utf8.RuneCountInString(q) > 80 {
		f["q"] = "must be at most 80 characters"
	}
	if len(f) > 0 {
		return Page{}, &domain.ValidationError{Fields: f}
	}
	lf := domain.ListFilter{From: in.From, To: in.To, Status: in.Status, DoctorID: in.DoctorID, PatientID: in.PatientID, VisitID: in.VisitID, Query: q, Limit: in.Limit, Cursor: in.Cursor}
	if in.Date != "" {
		lf.From, lf.To = in.Date, in.Date
	}
	if !canReadAll(a) {
		lf.DoctorID = a.UserID
	}
	rows, next, err := s.store.List(ctx, a.FacilityID, lf)
	if errors.Is(err, domain.ErrInvalidCursor) {
		return Page{}, &domain.ValidationError{Fields: map[string]string{"cursor": "invalid"}}
	}
	if err != nil {
		return Page{}, err
	}
	return Page{Bills: rows, Next: next}, nil
}

func validDate(v string) bool {
	if !dateRe.MatchString(v) {
		return false
	}
	_, err := time.Parse(domain.BillDateLayout, v)
	return err == nil
}

// Summary returns the stat cards of a day (default today in Asia/Jakarta).
func (s *Service) Summary(ctx context.Context, a authctx.Principal, date string) (domain.Summary, error) {
	if !canReadAll(a) {
		return domain.Summary{}, domain.ErrForbidden
	}
	if date == "" {
		loc, err := time.LoadLocation("Asia/Jakarta")
		if err != nil {
			loc = time.FixedZone("WIB", 7*3600)
		}
		date = s.now().In(loc).Format(domain.BillDateLayout)
	}
	if !validDate(date) {
		return domain.Summary{}, &domain.ValidationError{Fields: map[string]string{"date": "must be YYYY-MM-DD"}}
	}
	sum, err := s.store.Summary(ctx, a.FacilityID, date)
	if err != nil {
		return domain.Summary{}, err
	}
	ids, err := s.visits.VisitIDsOn(ctx, a.FacilityID, date)
	if err != nil {
		return domain.Summary{}, err
	}
	billed, err := s.store.BilledVisits(ctx, a.FacilityID, ids)
	if err != nil {
		return domain.Summary{}, err
	}
	for _, id := range ids {
		if !billed[id] {
			sum.VisitsWithoutBill++
		}
	}
	return sum, nil
}

// View is a bill with its diagnosis block.
type View struct {
	Bill      domain.Bill
	Primary   *domain.Diagnosis
	Secondary []domain.Diagnosis
	Problem   string
}

func (s *Service) own(a authctx.Principal, b domain.Bill) error {
	if !canReadAll(a) && b.DoctorID != a.UserID {
		return domain.ErrBillNotFound
	}
	return nil
}

// Get returns a bill with its diagnosis block; the read is audited.
func (s *Service) Get(ctx context.Context, a authctx.Principal, id string) (View, error) {
	b, err := s.load(ctx, a, id, canRead)
	if err != nil {
		return View{}, err
	}
	v := s.view(ctx, a, b)
	if v.err != nil {
		return View{}, v.err
	}
	if err := s.rec(ctx, a, "bill.read", b, nil); err != nil {
		return View{}, err
	}
	return v.View, nil
}

type viewResult struct {
	View
	err error
}

func (s *Service) view(ctx context.Context, a authctx.Principal, b domain.Bill) viewResult {
	v := View{Bill: b}
	if s.diagnoses == nil || (b.RefType != "" && b.RefType != "visit") {
		return viewResult{View: v}
	}
	ds, err := s.diagnoses.VisitDiagnoses(ctx, a.FacilityID, b.PatientID, b.VisitID)
	if err != nil {
		return viewResult{err: err}
	}
	switch {
	case len(ds) == 0:
		v.Problem = "The doctor has not entered a diagnosis for this visit."
	default:
		for i := range ds {
			d := ds[i]
			if d.Primary && v.Primary == nil {
				v.Primary = &d
			} else {
				v.Secondary = append(v.Secondary, d)
			}
		}
		switch {
		case v.Primary == nil:
			v.Problem = "No diagnosis is marked as primary."
		case v.Primary.Code == "":
			v.Problem = "The diagnosis has no ICD-10 code."
		}
	}
	return viewResult{View: v}
}

func (s *Service) load(ctx context.Context, a authctx.Principal, id string, allow func(authctx.Principal) bool) (domain.Bill, error) {
	if !allow(a) {
		return domain.Bill{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return domain.Bill{}, domain.ErrBillNotFound
	}
	b, err := s.store.Get(ctx, a.FacilityID, id)
	if err != nil {
		return domain.Bill{}, err
	}
	if err := s.own(a, b); err != nil {
		return domain.Bill{}, err
	}
	return b, nil
}

// LineInput is a cashier charge.
type LineInput struct {
	Kind    string
	Label   string
	Amount  int64
	Covered bool
}

// AddLine adds a cashier charge (kind other) to an open bill.
func (s *Service) AddLine(ctx context.Context, a authctx.Principal, id string, in LineInput) (domain.Bill, error) {
	b, err := s.load(ctx, a, id, canWrite)
	if err != nil {
		return domain.Bill{}, err
	}
	if in.Kind != domain.KindOther {
		if in.Kind == domain.KindConsultation || in.Kind == domain.KindLab || in.Kind == domain.KindMedicine || in.Kind == domain.KindDocument {
			return domain.Bill{}, &domain.ValidationError{Code: "kind_not_allowed", Fields: map[string]string{"kind": "lab, medicine, document and consultation lines come from their modules"}}
		}
		return domain.Bill{}, &domain.ValidationError{Fields: map[string]string{"kind": "must be other"}}
	}
	label := strings.TrimSpace(in.Label)
	f := map[string]string{}
	if n := utf8.RuneCountInString(label); n < domain.MinLabel || n > domain.MaxLabel {
		f["label"] = fmt.Sprintf("must be %d-%d characters", domain.MinLabel, domain.MaxLabel)
	}
	if in.Amount < 1 || in.Amount > domain.MaxAmount {
		f["amount"] = fmt.Sprintf("must be a whole number of rupiah from 1 to %d", domain.MaxAmount)
	}
	if in.Covered {
		f["covered"] = "must be false for a cashier line"
	}
	if len(f) > 0 {
		return domain.Bill{}, &domain.ValidationError{Fields: f}
	}
	out, err := s.store.AddLine(ctx, a.FacilityID, b.ID, domain.Line{Kind: domain.KindOther, Label: label, Amount: in.Amount, Date: b.Date})
	if err != nil {
		return domain.Bill{}, err
	}
	if err := s.rec(ctx, a, "bill.line.add", out, map[string]any{"kind": domain.KindOther, "amount": in.Amount}); err != nil {
		return domain.Bill{}, err
	}
	return out, nil
}

// ModuleLine is a line another module adds to a visit's bill.
type ModuleLine struct {
	Kind, Label, Ref, Note, Module, SourceID string
	Amount                                   int64
	Covered                                  bool
}

// AddLines is how lab, pharmacy and documents bill a visit. There is no principal: the calling module has authorized the work. A
// paid bill answers ErrAlreadyPaid so the caller bills separately; a repeat of the same (module, source id) adds nothing.
func (s *Service) AddLines(ctx context.Context, facilityID, visitID string, lines []ModuleLine) error {
	b, err := s.store.ByVisit(ctx, facilityID, visitID)
	if err != nil {
		return err
	}
	for _, l := range lines {
		if l.Kind != domain.KindLab && l.Kind != domain.KindMedicine && l.Kind != domain.KindDocument {
			return domain.ErrKindNotAllowed
		}
		if l.Amount < 0 || l.Amount > domain.MaxAmount || l.Module == "" || l.SourceID == "" || (l.Covered && !b.BPJS) {
			return &domain.ValidationError{Fields: map[string]string{"line": "invalid amount, source or covered flag"}}
		}
		if _, err := s.store.AddLine(ctx, facilityID, b.ID, domain.Line{Kind: l.Kind, Label: l.Label, Amount: l.Amount, Covered: l.Covered, Ref: l.Ref, Note: l.Note,
			Date: b.Date, SourceModule: l.Module, SourceID: l.SourceID}); err != nil {
			return err
		}
	}
	return s.audit.Record(ctx, audit.Entry{FacilityID: facilityID, ActorRole: "system", Action: "bill.line.add", Resource: "bill", ResourceID: b.ID, PatientID: b.PatientID,
		Metadata: map[string]any{"count": len(lines), "source": "module"}})
}

// RemoveLine removes a consultation, document or cashier line of an open bill.
func (s *Service) RemoveLine(ctx context.Context, a authctx.Principal, id, lineID string) (domain.Bill, error) {
	b, err := s.load(ctx, a, id, canWrite)
	if err != nil {
		return domain.Bill{}, err
	}
	if !uuidRe.MatchString(lineID) {
		return domain.Bill{}, domain.ErrLineNotFound
	}
	out, err := s.store.RemoveLine(ctx, a.FacilityID, b.ID, lineID, func(l domain.Line) bool {
		return l.Kind == domain.KindOther || l.Kind == domain.KindConsultation || l.Kind == domain.KindDocument
	})
	if err != nil {
		return domain.Bill{}, err
	}
	if err := s.rec(ctx, a, "bill.line.remove", out, map[string]any{"line_id": lineID}); err != nil {
		return domain.Bill{}, err
	}
	return out, nil
}

// PayInput is POST /bills/{id}/payments. Received is nil when omitted.
type PayInput struct {
	Method   string
	Received *int64
	Key      string
}

// CashError says how far short a cash payment is.
type CashError struct{ Due, Received int64 }

func (e *CashError) Error() string { return "cash insufficient" }

// Pay takes payment. The amounts come from the stored lines, never from the client; payment and status change are one
// transaction, and the bill is immutable afterwards.
func (s *Service) Pay(ctx context.Context, a authctx.Principal, id string, in PayInput) (domain.Bill, error) {
	b, err := s.load(ctx, a, id, canWrite)
	if err != nil {
		return domain.Bill{}, err
	}
	if in.Method != "" && in.Method != domain.MethodCash && in.Method != domain.MethodQRIS && in.Method != domain.MethodDebitCard {
		return domain.Bill{}, &domain.ValidationError{Fields: map[string]string{"method": "must be cash, qris or debit_card"}}
	}
	if in.Received != nil && (*in.Received < 0 || *in.Received > 10*domain.MaxAmount) {
		return domain.Bill{}, &domain.ValidationError{Fields: map[string]string{"received": "must be a whole number of rupiah, not negative"}}
	}
	var paid domain.Totals
	out, err := s.store.Pay(ctx, a.FacilityID, b.ID, in.Key, func(cur domain.Bill) (domain.Payment, error) {
		if len(cur.Lines) == 0 {
			return domain.Payment{}, domain.ErrNoLines
		}
		paid = cur.Totals()
		p := domain.Payment{PaidAt: s.now().UTC(), PaidByID: a.UserID}
		if paid.Payable == 0 {
			p.Method = domain.MethodBPJS
			return p, nil
		}
		if in.Method == "" {
			return domain.Payment{}, &domain.ValidationError{Fields: map[string]string{"method": "required"}}
		}
		p.Method, p.Due = in.Method, paid.Payable
		if in.Method == domain.MethodCash {
			if in.Received == nil || *in.Received < p.Due {
				got := int64(0)
				if in.Received != nil {
					got = *in.Received
				}
				return domain.Payment{}, &CashError{Due: p.Due, Received: got}
			}
			p.Received, p.Change = *in.Received, *in.Received-p.Due
		} else {
			p.Received = p.Due
		}
		return p, nil
	})
	if err != nil {
		return domain.Bill{}, err
	}
	if err := s.rec(ctx, a, "bill.payment.create", out, map[string]any{"method": out.Payment.Method, "due": paid.Payable}); err != nil {
		return domain.Bill{}, err
	}
	return out, nil
}

// Receipt is the printable receipt of a paid bill.
type Receipt struct {
	Facility domain.FacilityInfo
	Bill     domain.Bill
	Notes    []string
}

// Receipt returns the receipt of a paid bill.
func (s *Service) Receipt(ctx context.Context, a authctx.Principal, id string) (Receipt, error) {
	b, err := s.load(ctx, a, id, canReadAll)
	if err != nil {
		return Receipt{}, err
	}
	if b.Status != domain.StatusPaid || b.Payment == nil {
		return Receipt{}, domain.ErrNotPaid
	}
	r := Receipt{Bill: b}
	if s.facility != nil {
		if r.Facility, err = s.facility.Info(ctx, a); err != nil {
			return Receipt{}, err
		}
		mode, err := s.facility.PharmacyBilling(ctx, a)
		if err != nil {
			return Receipt{}, err
		}
		hasMed := false
		for _, l := range b.Lines {
			hasMed = hasMed || l.Kind == domain.KindMedicine
		}
		if mode == "separate" && !hasMed {
			r.Notes = append(r.Notes, "Medicines are paid separately at the pharmacy.")
		}
	}
	return r, nil
}

// consultationFee is the doctor's saved "consultation" row for an in-person visit, else the profile fee of the visit type.
func (s *Service) consultationFee(ctx context.Context, a authctx.Principal, v domain.Visit) (int64, error) {
	if s.tariffs != nil && v.VisitType != "video" {
		list, saved, err := s.tariffs.DoctorFees(ctx, a.FacilityID, v.DoctorUserID)
		if err != nil {
			return 0, err
		}
		if saved {
			for _, f := range list.Fees {
				if f.Code == domain.FeeConsultation {
					return f.Amount, nil
				}
			}
		}
	}
	return s.fees.ConsultationFee(ctx, a, v.DoctorUserID, v.VisitType)
}

// Charged says where ChargeVisit put a line.
type Charged struct{ BillID, LineID string }

// ChargeVisit adds one line from another module (the documents fee) to the visit's open bill and returns its ids. ErrBillNotFound
// when the visit has no bill and ErrAlreadyPaid when it is paid: the caller then bills separately. A repeat of the same
// (module, source id) adds nothing and returns the same line.
func (s *Service) ChargeVisit(ctx context.Context, facilityID, visitID string, l ModuleLine) (Charged, error) {
	if l.Kind != domain.KindDocument && l.Kind != domain.KindLab && l.Kind != domain.KindMedicine {
		return Charged{}, domain.ErrKindNotAllowed
	}
	if l.Amount < 0 || l.Amount > domain.MaxAmount || l.Module == "" || l.SourceID == "" {
		return Charged{}, &domain.ValidationError{Fields: map[string]string{"line": "invalid amount or source"}}
	}
	b, err := s.store.ByVisit(ctx, facilityID, visitID)
	if err != nil {
		return Charged{}, err
	}
	out, err := s.store.AddLine(ctx, facilityID, b.ID, domain.Line{Kind: l.Kind, Label: l.Label, Amount: l.Amount, Ref: l.Ref, Note: l.Note, Date: b.Date, SourceModule: l.Module, SourceID: l.SourceID})
	if err != nil {
		return Charged{}, err
	}
	for _, ln := range out.Lines {
		if ln.SourceModule == l.Module && ln.SourceID == l.SourceID {
			if err := s.audit.Record(ctx, audit.Entry{FacilityID: facilityID, ActorRole: "system", Action: "bill.line.add", Resource: "bill", ResourceID: b.ID, PatientID: b.PatientID, Metadata: map[string]any{"kind": l.Kind, "amount": l.Amount, "source": l.Module}}); err != nil {
				return Charged{}, fmt.Errorf("audit bill.line.add: %w", err)
			}
			return Charged{BillID: b.ID, LineID: ln.ID}, nil
		}
	}
	return Charged{BillID: b.ID}, nil
}

// VisitBillStatus is the status of the visit's bill ("" when it has none). The pharmacy's pickup panel shows it; nothing is written.
func (s *Service) VisitBillStatus(ctx context.Context, facilityID, visitID string) (string, error) {
	b, err := s.store.ByVisit(ctx, facilityID, visitID)
	if errors.Is(err, domain.ErrBillNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return b.Status, nil
}

// PatientBills returns the newest bills of a patient of the facility, for the patient app. There is no authorization here: the
// caller (the patientview module) has resolved the family link and audits the read. Nothing is written.
func (s *Service) PatientBills(ctx context.Context, facilityID, patientID string, limit int) ([]domain.Bill, error) {
	return s.store.ForPatient(ctx, facilityID, patientID, limit)
}

// PaidBetween returns the bills paid in [from, to) for the accounting books. No authorization here: the accounting service has
// checked the role, and nothing is written.
func (s *Service) PaidBetween(ctx context.Context, facilityID string, from, to time.Time) ([]domain.Bill, error) {
	return s.store.PaidBetween(ctx, facilityID, from, to)
}

// PaidByIDs returns the paid bills among ids (accounting claims).
func (s *Service) PaidByIDs(ctx context.Context, facilityID string, ids []string) ([]domain.Bill, error) {
	return s.store.PaidByIDs(ctx, facilityID, ids)
}

// OpenCount counts the unpaid bills of the facility.
func (s *Service) OpenCount(ctx context.Context, facilityID string) (int, error) {
	return s.store.OpenCount(ctx, facilityID)
}

// VisitDiagnoses returns the diagnoses of a bill's visit (accounting claims), primary first; empty when no records port is wired.
func (s *Service) VisitDiagnoses(ctx context.Context, facilityID string, b domain.Bill) ([]domain.Diagnosis, error) {
	if s.diagnoses == nil {
		return nil, nil
	}
	return s.diagnoses.VisitDiagnoses(ctx, facilityID, b.PatientID, b.VisitID)
}
