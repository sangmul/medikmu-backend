// Package labstest holds in-memory fakes of the labs module's ports for service and HTTP tests.
package labstest

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
)

var (
	_ domain.Store    = (*Store)(nil)
	_ domain.Visits   = (*Visits)(nil)
	_ domain.Patients = (*Patients)(nil)
	_ domain.Billing  = (*Billing)(nil)
	_ domain.Notifier = (*Notifier)(nil)
	_ domain.Files    = (*Files)(nil)
)

// Store is an in-memory domain.Store. Catalog is the list of tests every facility can order (set by the test).
type Store struct {
	mu    sync.Mutex
	Tests []domain.Test
	// Hidden lists test codes switched off for a facility ("facility|code").
	Hidden map[string]bool
	// People maps user and patient ids to the names shown on orders.
	People map[string]string

	orders map[string]*domain.Order // by id
	// results are the rows behind the items of the orders (see results.go); the items mirror their status.
	results map[string]*domain.Result
	owner   map[string]string // order id -> facility
	dests   map[string][]domain.Destination
	seq     int
	counts  map[string]int
	// Visit and patient facility checks: nil means every id is accepted.
	PatientFacility map[string]string
	VisitFacility   map[string]string
}

// NewStore returns a Store with the given catalog.
func NewStore(catalog ...domain.Test) *Store {
	return &Store{Tests: catalog, Hidden: map[string]bool{}, People: map[string]string{}, orders: map[string]*domain.Order{}, results: map[string]*domain.Result{},
		owner: map[string]string{}, dests: map[string][]domain.Destination{}, counts: map[string]int{}}
}

// Catalog lists the visible tests matching q.
func (s *Store) Catalog(_ context.Context, facilityID, q string, limit int) ([]domain.Test, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.Test
	for _, t := range s.Tests {
		if s.Hidden[facilityID+"|"+t.Code] {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(t.Name+" "+t.Label+" "+t.Code), strings.ToLower(q)) {
			continue
		}
		out = append(out, t)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

// TestsByCode returns the visible tests among codes.
func (s *Store) TestsByCode(_ context.Context, facilityID string, codes []string) (map[string]domain.Test, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]domain.Test{}
	for _, t := range s.Tests {
		if slices.Contains(codes, t.Code) && !s.Hidden[facilityID+"|"+t.Code] {
			out[t.Code] = t
		}
	}
	return out, nil
}

// Destinations lists the facility's own outside labs.
func (s *Store) Destinations(_ context.Context, facilityID string) ([]domain.Destination, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.dests[facilityID]), nil
}

// AddDestination stores a name, refusing a duplicate ignoring case.
func (s *Store) AddDestination(_ context.Context, facilityID, _, name string, _ time.Time) (domain.Destination, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.dests[facilityID] {
		if strings.EqualFold(d.Name, name) {
			return domain.Destination{}, domain.ErrNameTaken
		}
	}
	s.seq++
	d := domain.Destination{ID: fmt.Sprintf("d1000000-0000-4000-8000-%012d", s.seq), Name: name, Scope: domain.ScopeFacility}
	s.dests[facilityID] = append(s.dests[facilityID], d)
	return d, nil
}

func (s *Store) number(facilityID, kind string, year, n int) int {
	k := fmt.Sprintf("%s|%s|%d", facilityID, kind, year)
	first := s.counts[k] + 1
	s.counts[k] += n
	return first
}

// CreateOrder inserts an order and numbers it like the database does.
func (s *Store) CreateOrder(_ context.Context, facilityID string, in domain.NewOrder) (domain.Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.PatientFacility[in.PatientID]; s.PatientFacility != nil && (!ok || f != facilityID) {
		return domain.Order{}, domain.ErrNotFound
	}
	if f, ok := s.VisitFacility[in.VisitID]; in.VisitID != "" && s.VisitFacility != nil && (!ok || f != facilityID) {
		return domain.Order{}, domain.ErrNotFound
	}
	year := in.At.UTC().Year()
	s.seq++
	o := domain.Order{ID: fmt.Sprintf("o1000000-0000-4000-8000-%012d", s.seq),
		OrderNumber: fmt.Sprintf("ORD-%02d-%06d", year%100, s.number(facilityID, "order", year, 1)),
		Patient:     domain.PatientRef{ID: in.PatientID, FullName: s.People[in.PatientID], MRN: "RM-" + in.PatientID[:4]},
		VisitID:     in.VisitID, OrderedBy: domain.Person{ID: in.OrderedBy, FullName: s.People[in.OrderedBy]}, Priority: in.Priority,
		Destination: in.Destination, ExternalLabName: in.ExternalLabName, WaitForVisit: in.WaitForVisit, Reason: in.Reason,
		Status: domain.OrderOpen, OrderedAt: in.At.UTC()}
	acc := s.number(facilityID, "accession", year, len(in.Tests))
	status := domain.ItemWaitingForSample
	if in.Destination == domain.DestExternal {
		status = domain.ItemSentExternal
	}
	for i, t := range in.Tests {
		s.seq++
		it := domain.Item{ResultID: fmt.Sprintf("r1000000-0000-4000-8000-%012d", s.seq), TestCode: t.Code, TestName: t.Name,
			Accession: fmt.Sprintf("LAB-%02d-%06d", year%100, acc+i), Status: status,
			BPJSCovered: in.Destination == domain.DestInternal && in.BPJSPatient && t.BPJSCovered, Fasting: t.FastingRequired}
		o.Items = append(o.Items, it)
		s.results[it.ResultID] = &domain.Result{ID: it.ResultID, Accession: it.Accession, OrderID: o.ID, OrderNumber: o.OrderNumber, Patient: domain.ResultPatient{
			ID: in.PatientID, FullName: o.Patient.FullName, MRN: o.Patient.MRN, BirthDate: "2019-02-11", Sex: "F"}, VisitID: in.VisitID,
			TestCode: t.Code, TestName: t.Name, Status: status, Priority: in.Priority, Destination: in.Destination, ExternalLabName: in.ExternalLabName,
			WaitForVisit: in.WaitForVisit, Reason: in.Reason, OrderedBy: o.OrderedBy, OrderStatus: domain.OrderOpen, Analytes: slices.Clone(t.Analytes),
			Values: []domain.Value{}, CreatedAt: in.At.UTC()}
	}
	s.orders[o.ID] = &o
	s.owner[o.ID] = facilityID
	return clone(o), nil
}

func clone(o domain.Order) domain.Order {
	o.Items = slices.Clone(o.Items)
	return o
}

func (s *Store) get(facilityID, id string) (*domain.Order, error) {
	o, ok := s.orders[id]
	if !ok || s.owner[id] != facilityID {
		return nil, domain.ErrNotFound
	}
	return o, nil
}

// GetOrder returns an order of the facility.
func (s *Store) GetOrder(_ context.Context, facilityID, id string) (domain.Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, err := s.get(facilityID, id)
	if err != nil {
		return domain.Order{}, err
	}
	return clone(*o), nil
}

// ListOrders filters like the database does (day filters compare UTC dates here).
func (s *Store) ListOrders(_ context.Context, facilityID string, f domain.OrderFilter) ([]domain.Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.Order
	for id, o := range s.orders {
		day := o.OrderedAt.Format("2006-01-02")
		switch {
		case s.owner[id] != facilityID,
			f.PatientID != "" && o.Patient.ID != f.PatientID,
			f.VisitID != "" && o.VisitID != f.VisitID,
			f.Status != "" && o.Status != f.Status,
			f.Destination != "" && o.Destination != f.Destination,
			f.From != "" && day < f.From,
			f.To != "" && day > f.To:
			continue
		}
		out = append(out, clone(*o))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].OrderedAt.Equal(out[j].OrderedAt) {
			return out[i].OrderedAt.After(out[j].OrderedAt)
		}
		return out[i].ID > out[j].ID
	})
	if f.Cursor != nil {
		var rest []domain.Order
		for _, o := range out {
			if o.OrderedAt.Before(f.Cursor.At) || (o.OrderedAt.Equal(f.Cursor.At) && o.ID < f.Cursor.ID) {
				rest = append(rest, o)
			}
		}
		out = rest
	}
	if len(out) > f.Limit+1 {
		out = out[:f.Limit+1]
	}
	return out, nil
}

// CancelOrder cancels an open order without results.
func (s *Store) CancelOrder(_ context.Context, facilityID, id, _ string, _ time.Time) (domain.Order, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, err := s.get(facilityID, id)
	if err != nil {
		return domain.Order{}, false, err
	}
	if o.Status == domain.OrderCancelled {
		return clone(*o), false, nil
	}
	if o.Status != domain.OrderOpen {
		return domain.Order{}, false, domain.ErrOrderHasResults
	}
	for _, it := range o.Items {
		if it.Status == domain.ItemResulted {
			return domain.Order{}, false, domain.ErrOrderHasResults
		}
	}
	for i := range o.Items {
		o.Items[i].Status = domain.ItemCancelled
		s.results[o.Items[i].ResultID].Status = domain.ItemCancelled
	}
	o.Status, o.WaitForVisit = domain.OrderCancelled, false
	s.syncOrder(o)
	return clone(*o), true, nil
}

// SetWaitForVisit changes the wait flag.
func (s *Store) SetWaitForVisit(_ context.Context, facilityID, id string, wait bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, err := s.get(facilityID, id)
	if err != nil {
		return err
	}
	o.WaitForVisit = wait
	s.syncOrder(o)
	return nil
}

// HeldOrders counts open orders that hold the visit.
func (s *Store) HeldOrders(_ context.Context, facilityID, visitID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for id, o := range s.orders {
		if s.owner[id] == facilityID && o.VisitID == visitID && o.Status == domain.OrderOpen && o.WaitForVisit {
			n++
		}
	}
	return n, nil
}

// VisitCounts counts live orders per visit.
func (s *Store) VisitCounts(_ context.Context, facilityID string, visitIDs []string) (map[string]domain.VisitCount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]domain.VisitCount{}
	for id, o := range s.orders {
		if s.owner[id] != facilityID || o.Status == domain.OrderCancelled || !slices.Contains(visitIDs, o.VisitID) {
			continue
		}
		c := out[o.VisitID]
		c.Total++
		for _, it := range o.Items {
			if it.Status == domain.ItemWaitingForSample || it.Status == domain.ItemSentExternal {
				c.Pending++
				break
			}
		}
		out[o.VisitID] = c
	}
	return out, nil
}

// OrderIDsForVisit lists the live orders of a visit.
func (s *Store) OrderIDsForVisit(_ context.Context, facilityID, visitID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows []*domain.Order
	for id, o := range s.orders {
		if s.owner[id] == facilityID && o.VisitID == visitID && o.Status != domain.OrderCancelled {
			rows = append(rows, o)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].OrderedAt.Before(rows[j].OrderedAt) })
	var out []string
	for _, o := range rows {
		out = append(out, o.ID)
	}
	return out, nil
}

// Visits is an in-memory domain.Visits. Visit ids map to refs per facility; Hold and Release change the status.
type Visits struct {
	mu       sync.Mutex
	rows     map[string]domain.VisitRef
	facility map[string]string
	// Calls records "hold:<id>" and "release:<id>" in order.
	Calls []string
	Err   error // returned by Hold and Release when set
}

// NewVisits returns an empty fake.
func NewVisits() *Visits {
	return &Visits{rows: map[string]domain.VisitRef{}, facility: map[string]string{}}
}

// Add registers a visit of a facility.
func (v *Visits) Add(facilityID string, ref domain.VisitRef) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.rows[ref.ID] = ref
	v.facility[ref.ID] = facilityID
}

// Visit returns a visit of the facility.
func (v *Visits) Visit(_ context.Context, facilityID, id string) (domain.VisitRef, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	r, ok := v.rows[id]
	if !ok || v.facility[id] != facilityID {
		return domain.VisitRef{}, domain.ErrNotFound
	}
	return r, nil
}

// Hold moves in_room to at_lab.
func (v *Visits) Hold(_ context.Context, facilityID, _, _, visitID string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.Err != nil {
		return v.Err
	}
	r, ok := v.rows[visitID]
	if !ok || v.facility[visitID] != facilityID {
		return domain.ErrNotFound
	}
	if r.Status != "in_room" {
		return domain.ErrNotInRoom
	}
	r.Status = "at_lab"
	v.rows[visitID] = r
	v.Calls = append(v.Calls, "hold:"+visitID)
	return nil
}

// Release moves at_lab back to in_room (anything else is left alone).
func (v *Visits) Release(_ context.Context, facilityID, _, _, visitID string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.Err != nil {
		return v.Err
	}
	r, ok := v.rows[visitID]
	if !ok || v.facility[visitID] != facilityID {
		return domain.ErrNotFound
	}
	if r.Status == "at_lab" {
		r.Status = "in_room"
		v.rows[visitID] = r
	}
	v.Calls = append(v.Calls, "release:"+visitID)
	return nil
}

// BackFromLab moves at_lab to back_from_lab (anything else is left alone).
func (v *Visits) BackFromLab(_ context.Context, facilityID, _, _, visitID string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.Err != nil {
		return v.Err
	}
	r, ok := v.rows[visitID]
	if !ok || v.facility[visitID] != facilityID {
		return domain.ErrNotFound
	}
	if r.Status == "at_lab" {
		r.Status = "back_from_lab"
		v.rows[visitID] = r
		v.Calls = append(v.Calls, "back:"+visitID)
	}
	return nil
}

// Status returns the current status of a visit.
func (v *Visits) Status(id string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.rows[id].Status
}

// Patients is an in-memory domain.Patients: patient id -> facility and payment type.
type Patients struct {
	rows map[string]patientRow
}

type patientRow struct{ facility, payment string }

// NewPatients returns an empty fake.
func NewPatients() *Patients { return &Patients{rows: map[string]patientRow{}} }

// Add registers a patient.
func (p *Patients) Add(facilityID, id, paymentType string) {
	p.rows[id] = patientRow{facilityID, paymentType}
}

// Profile returns the patient projection.
func (p *Patients) Profile(_ context.Context, facilityID, id string) (domain.PatientProfile, error) {
	r, ok := p.rows[id]
	if !ok || r.facility != facilityID {
		return domain.PatientProfile{}, domain.ErrNotFound
	}
	return domain.PatientProfile{ID: id, PaymentType: r.payment}, nil
}

// Billing records the lines added and the orders voided.
type Billing struct {
	mu     sync.Mutex
	Lines  map[string][]domain.BillLine // order id -> lines
	Voided []string
	Err    error
}

// AddLabLines records the lines.
func (b *Billing) AddLabLines(_ context.Context, _, _, orderID string, lines []domain.BillLine) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Err != nil {
		return b.Err
	}
	if b.Lines == nil {
		b.Lines = map[string][]domain.BillLine{}
	}
	b.Lines[orderID] = lines
	return nil
}

// VoidLabLines records the void.
func (b *Billing) VoidLabLines(_ context.Context, _, orderID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Voided = append(b.Voided, orderID)
	return nil
}

// Notifier records the urgent orders and the abnormal results (as "doctor:result").
type Notifier struct {
	mu       sync.Mutex
	Urgent   []string
	Abnormal []string
}

// AbnormalResult records the doctor and the result id.
func (n *Notifier) AbnormalResult(_ context.Context, _, doctorID, resultID string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.Abnormal = append(n.Abnormal, doctorID+":"+resultID)
	return nil
}

// UrgentOrder records the order id.
func (n *Notifier) UrgentOrder(_ context.Context, _, orderID string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.Urgent = append(n.Urgent, orderID)
	return nil
}

// MarkResulted flags the first item of an order as resulted (what entering a result does in #21).
func (s *Store) MarkResulted(orderID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o, ok := s.orders[orderID]; ok && len(o.Items) > 0 {
		o.Items[0].Status = domain.ItemResulted
		s.results[o.Items[0].ResultID].Status = domain.ItemResulted
	}
}
