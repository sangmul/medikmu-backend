package service_test

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	prodCef   = "0192b000-0000-7000-8000-000000000001"
	prodPara  = "0192b000-0000-7000-8000-000000000002"
	prodMorph = "0192b000-0000-7000-8000-000000000003"
	prodPen   = "0192b000-0000-7000-8000-000000000004"
	prodOld   = "0192b000-0000-7000-8000-000000000005"
	prodIns   = "0192b000-0000-7000-8000-000000000006"
	checkerID = "0192f000-0000-7000-8000-000000000030"
	outsider  = "0192f000-0000-7000-8000-000000000031"
	adminID   = "0192f000-0000-7000-8000-000000000032"
)

func wibLoc() *time.Location { return time.FixedZone("WIB", 7*3600) }

// marNow is 2026-12-22 10:00 in Jakarta.
func marNow() time.Time { return time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC) }

func slotAt(hm string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", "2026-12-22 "+hm, wibLoc())
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

type marAdm struct {
	domain.AdmissionStore
	status string
}

func (f *marAdm) Get(_ context.Context, _, id string) (domain.Admission, error) {
	if id != admID {
		return domain.Admission{}, domain.ErrAdmissionNotFound
	}
	return domain.Admission{ID: id, Number: "RI-26-001", PatientID: patID, Name: "Aisyah Putri", Status: f.status, AdmittedAt: marNow().Add(-48 * time.Hour), BPJS: true}, nil
}

// marMed is an in-memory MedStore. GiveDose is all or nothing like the real transaction: a hook error records nothing.
type marMed struct {
	orders map[string]*domain.MedOrder
	doses  []domain.Dose
	events []string
	next   int
	status string // "" = admitted
}

func newMarMed() *marMed { return &marMed{orders: map[string]*domain.MedOrder{}} }

func (m *marMed) admittedErr() error {
	if m.status != "" && m.status != domain.Admitted {
		return domain.ErrNotAdmitted
	}
	return nil
}

func (m *marMed) CreateMedOrder(_ context.Context, _ string, n domain.NewMedOrder) (domain.MedOrder, error) {
	for _, o := range m.orders {
		if o.ProductID == n.ProductID && o.Stopped == nil {
			return domain.MedOrder{}, domain.ErrDuplicateOrder
		}
	}
	m.next++
	o := domain.MedOrder{ID: fmt.Sprintf("0192c100-0000-7000-8000-%012d", m.next), AdmissionID: n.AdmissionID, ProductID: n.ProductID, Name: n.Name, Strength: n.Strength, Unit: n.Unit,
		Route: n.Route, Freq: n.Freq, QtyPerDose: n.QtyPerDose, Note: n.Note, StartDate: n.StartDate, Days: n.Days, NeedsSecondCheck: n.NeedsSecondCheck, OrderedByID: n.ByID, OrderedBy: n.ByName, OrderedAt: n.Now}
	m.orders[o.ID] = &o
	return o, nil
}
func (m *marMed) MedOrder(_ context.Context, _, _, id string) (domain.MedOrder, error) {
	if o, ok := m.orders[id]; ok {
		return *o, nil
	}
	return domain.MedOrder{}, domain.ErrOrderNotFound
}
func (m *marMed) MedOrders(_ context.Context, _, _ string, includeStopped bool) ([]domain.MedOrder, error) {
	var out []domain.MedOrder
	for _, o := range m.orders {
		if o.Stopped == nil || includeStopped {
			out = append(out, *o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
func (m *marMed) StopMedOrder(_ context.Context, _, _, id, _, by, reason string, now time.Time) (domain.MedOrder, error) {
	o, ok := m.orders[id]
	switch {
	case !ok:
		return domain.MedOrder{}, domain.ErrOrderNotFound
	case o.Stopped != nil:
		return domain.MedOrder{}, domain.ErrOrderAlreadyStop
	}
	o.Stopped = &domain.Mark{At: now, By: by, Reason: reason}
	return *o, nil
}
func (m *marMed) HoldMedOrder(_ context.Context, _, _, id, _, by, reason string, now time.Time) (domain.MedOrder, error) {
	o, ok := m.orders[id]
	if !ok || o.Stopped != nil {
		return domain.MedOrder{}, domain.ErrOrderNotFound
	}
	if reason == "" {
		o.Held = nil
	} else {
		o.Held = &domain.Mark{At: now, By: by, Reason: reason}
	}
	return *o, nil
}
func (m *marMed) Doses(_ context.Context, _, _ string, from, to time.Time) ([]domain.Dose, error) {
	var out []domain.Dose
	for _, d := range m.doses {
		if !d.Slot.Before(from) && d.Slot.Before(to) {
			out = append(out, d)
		}
	}
	return out, nil
}
func (m *marMed) GetDose(_ context.Context, _, orderID string, slot time.Time) (domain.Dose, bool, error) {
	for _, d := range m.doses {
		if d.OrderID == orderID && d.Slot.Equal(slot) {
			return d, true, nil
		}
	}
	return domain.Dose{}, false, nil
}
func (m *marMed) GiveDose(ctx context.Context, _ string, w domain.DoseWrite, hook func(context.Context, domain.MedOrder, string) (domain.DoseGiven, error)) (domain.Dose, error) {
	if err := m.admittedErr(); err != nil {
		return domain.Dose{}, err
	}
	o, ok := m.orders[w.OrderID]
	if !ok {
		return domain.Dose{}, domain.ErrOrderNotFound
	}
	if _, found, _ := m.GetDose(ctx, "", w.OrderID, w.Slot); found {
		return domain.Dose{}, domain.ErrDoseRecorded
	}
	m.next++
	id := fmt.Sprintf("0192c200-0000-7000-8000-%012d", m.next)
	g, err := hook(ctx, *o, id)
	if err != nil {
		return domain.Dose{}, err
	}
	d := domain.Dose{ID: id, OrderID: w.OrderID, Slot: w.Slot, Status: w.Status, At: w.At, ByID: w.ByID, By: w.By, CheckerID: w.CheckerID, Checker: w.Checker, Note: w.Note, Qty: g.Qty, Allocations: g.Allocations, BillLineID: g.BillLineID}
	m.doses = append(m.doses, d)
	m.events = append(m.events, w.EventText)
	return d, nil
}
func (m *marMed) RecordNotGiven(ctx context.Context, _ string, w domain.DoseWrite) (domain.Dose, error) {
	if _, found, _ := m.GetDose(ctx, "", w.OrderID, w.Slot); found {
		return domain.Dose{}, domain.ErrDoseRecorded
	}
	m.next++
	d := domain.Dose{ID: fmt.Sprintf("0192c200-0000-7000-8000-%012d", m.next), OrderID: w.OrderID, Slot: w.Slot, Status: w.Status, At: w.At, By: w.By, Note: w.Note}
	m.doses = append(m.doses, d)
	m.events = append(m.events, w.EventText)
	return d, nil
}
func (m *marMed) Due(_ context.Context, _, _ string, from, to time.Time) ([]domain.DueOrder, error) {
	var out []domain.DueOrder
	for _, o := range m.orders {
		if o.Stopped != nil {
			continue
		}
		d := domain.DueOrder{Admission: domain.DueAdmission{ID: admID, Number: "RI-26-001", PatientName: "Aisyah Putri", Bed: "A-03"}, Order: *o}
		for _, x := range m.doses {
			if x.OrderID == o.ID && !x.Slot.Before(from) && x.Slot.Before(to) {
				d.Doses = append(d.Doses, x)
			}
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Order.Name < out[j].Order.Name })
	return out, nil
}

type marPharm struct {
	products map[string]domain.MedProduct
	stock    map[string]int
	deducted []domain.WardDeduct
}

func (p *marPharm) Product(_ context.Context, _, id string) (domain.MedProduct, bool, error) {
	pr, ok := p.products[id]
	return pr, ok, nil
}
func (p *marPharm) Deduct(_ context.Context, _ domain.Actor, d domain.WardDeduct) ([]domain.DoseAlloc, error) {
	if p.stock[d.ProductID] < d.Qty {
		return nil, &domain.InsufficientStockError{Have: p.stock[d.ProductID]}
	}
	p.stock[d.ProductID] -= d.Qty
	p.deducted = append(p.deducted, d)
	return []domain.DoseAlloc{{BatchID: "b1", BatchNo: "CX-2409", Expiry: "2027-09-30", Qty: d.Qty}}, nil
}

type marBill struct {
	closed bool
	lines  []domain.ChargeLine
}

func (b *marBill) Open(context.Context, domain.Actor, domain.Admission) (domain.BillRef, error) {
	if b.closed {
		return domain.BillRef{}, domain.ErrBillClosed
	}
	return domain.BillRef{ID: "bill1", BPJS: true}, nil
}
func (b *marBill) Charge(_ context.Context, _ domain.Actor, _ domain.BillRef, l domain.ChargeLine) (string, error) {
	if b.closed {
		return "", domain.ErrBillClosed
	}
	b.lines = append(b.lines, l)
	return fmt.Sprintf("0192c300-0000-7000-8000-%012d", len(b.lines)), nil
}

type marEnv struct {
	svc   *service.Service
	med   *marMed
	adm   *marAdm
	ph    *marPharm
	bill  *marBill
	audit *fakeAudit
	clock *time.Time
}

func newMarEnv(patients fakePatients) *marEnv {
	e := &marEnv{med: newMarMed(), adm: &marAdm{status: domain.Admitted}, bill: &marBill{}, audit: &fakeAudit{}}
	e.ph = &marPharm{
		products: map[string]domain.MedProduct{
			prodCef:   {ID: prodCef, Name: "Ceftriaxone injection", Strength: "1 g", Group: "Cephalosporin", Unit: "vial", Price: 25000, Active: true},
			prodPara:  {ID: prodPara, Name: "Paracetamol", Strength: "500 mg", Group: "Analgesic", Unit: "tablet", Price: 0, Active: true},
			prodMorph: {ID: prodMorph, Name: "Morphine", Strength: "10 mg", Group: "Opioid", Unit: "ampoule", Price: 30000, Active: true, Controlled: true},
			prodPen:   {ID: prodPen, Name: "Amoxicillin", Strength: "500 mg", Group: "Penicillin antibiotic", Unit: "tablet", Price: 1000, Active: true},
			prodOld:   {ID: prodOld, Name: "Old drug", Unit: "tablet", Active: false},
			prodIns:   {ID: prodIns, Name: "Insulin aspart", Strength: "100 IU/mL", Group: "Antidiabetic", Unit: "vial", Price: 90000, Active: true},
		},
		stock: map[string]int{prodCef: 5, prodPara: 100, prodMorph: 3, prodPen: 10, prodIns: 2},
	}
	staff := fakeStaff{
		docID: {ID: docID, Name: "dr. Rina Hartono", Role: "doctor"}, nurseID: {ID: nurseID, Name: "Ns. Wulan", Role: "nurse"},
		checkerID: {ID: checkerID, Name: "Ns. Dewi", Role: "nurse"}, outsider: {ID: outsider, Name: "Front Desk", Role: "staff"}, adminID: {ID: adminID, Name: "Admin", Role: "admin"},
	}
	now := marNow()
	e.clock = &now
	e.svc = service.New(&settingsStore{set: openSettings}, fakeFacilities{"clinic"}, e.audit, service.WithAdmissions(e.adm, staff, patients), service.WithMedication(e.med, e.ph, e.bill),
		service.WithClock(func() time.Time { return *e.clock }))
	return e
}

func pr(role, id string) authctx.Principal {
	return authctx.Principal{UserID: id, FacilityID: "f1", Role: role}
}

var (
	doctor = pr("doctor", docID)
	nurse  = pr("nurse", nurseID)
)

func ip2(n int) *int { return &n }

func (e *marEnv) order(t *testing.T, product, route, freq string, days *int) domain.MedOrder {
	t.Helper()
	v, err := e.svc.CreateMedOrder(context.Background(), doctor, admID, domain.MedOrderInput{ProductID: product, Route: route, Freq: freq, QtyPerDose: 1, Days: days})
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	return v.MedOrder
}

func goodGive(o domain.MedOrder, hm string) service.GiveInput {
	in := service.GiveInput{OrderID: o.ID, IDChecked: true, AllergyChecked: true, HasIdemKey: true}
	if hm != "" {
		s := slotAt(hm)
		in.Slot = &s
	}
	return in
}

func TestCreateMedOrder(t *testing.T) {
	ctx := context.Background()
	in := domain.MedOrderInput{ProductID: prodCef, Route: "iv", Freq: "tid", QtyPerDose: 1, Note: "after food", Days: ip2(5)}
	t.Run("roles", func(t *testing.T) {
		e := newMarEnv(fakePatients{})
		for _, p := range []authctx.Principal{nurse, pr("admin", adminID), pr("staff", outsider), pr("pharmacist", "u9"), pr("finance", "u9")} {
			if _, err := e.svc.CreateMedOrder(ctx, p, admID, in); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("%s: %v, want forbidden", p.Role, err)
			}
		}
	})
	t.Run("created with snapshot, second check and audit", func(t *testing.T) {
		e := newMarEnv(fakePatients{err: domain.ErrPatientNotFound})
		v, err := e.svc.CreateMedOrder(ctx, doctor, admID, in)
		if err != nil {
			t.Fatal(err)
		}
		if v.Name != "Ceftriaxone injection" || v.Strength != "1 g" || v.Unit != "vial" || !v.NeedsSecondCheck || !v.Running || v.DayOfCourse != 1 || v.StartDate != "2026-12-22" || v.OrderedBy != "dr. Rina Hartono" {
			t.Fatalf("order = %+v", v)
		}
		if len(e.audit.actions) != 1 || e.audit.actions[0] != "inpatient.medication_order" {
			t.Fatalf("audit = %v", e.audit.actions)
		}
	})
	t.Run("second check rules", func(t *testing.T) {
		for _, c := range []struct {
			product, route string
			want           bool
		}{{prodCef, "iv", true}, {prodIns, "under_the_skin", true}, {prodMorph, "by_mouth", true}, {prodPara, "by_mouth", false}} {
			e := newMarEnv(fakePatients{err: domain.ErrPatientNotFound})
			v, err := e.svc.CreateMedOrder(ctx, doctor, admID, domain.MedOrderInput{ProductID: c.product, Route: c.route, Freq: "qd", QtyPerDose: 1})
			if err != nil || v.NeedsSecondCheck != c.want {
				t.Errorf("%+v: second check %v err %v", c, v.NeedsSecondCheck, err)
			}
		}
	})
	t.Run("errors", func(t *testing.T) {
		tests := []struct {
			name string
			edit func(*domain.MedOrderInput)
			want string
		}{
			{"unknown product", func(m *domain.MedOrderInput) { m.ProductID = "0192b000-0000-7000-8000-0000000000ff" }, "product_not_found"},
			{"inactive product", func(m *domain.MedOrderInput) { m.ProductID = prodOld }, "product_not_found"},
			{"allergy", func(m *domain.MedOrderInput) { m.ProductID = prodPen }, "allergy"},
			{"qty", func(m *domain.MedOrderInput) { m.QtyPerDose = 21 }, "validation"},
			{"route", func(m *domain.MedOrderInput) { m.Route = "rectal" }, "validation"},
			{"freq", func(m *domain.MedOrderInput) { m.Freq = "hourly" }, "validation"},
			{"days", func(m *domain.MedOrderInput) { m.Days = ip2(31) }, "validation"},
		}
		for _, c := range tests {
			e := newMarEnv(fakePatients{})
			m := in
			c.edit(&m)
			_, err := e.svc.CreateMedOrder(ctx, doctor, admID, m)
			var ve *domain.ValidationError
			var al *domain.AllergyConflictError
			switch c.want {
			case "product_not_found":
				if !errors.Is(err, domain.ErrMedProductNotFound) {
					t.Errorf("%s: %v", c.name, err)
				}
			case "allergy":
				if !errors.As(err, &al) || al.Allergy != "Penicillin" {
					t.Errorf("%s: %v", c.name, err)
				}
			default:
				if !errors.As(err, &ve) {
					t.Errorf("%s: %v", c.name, err)
				}
			}
			if len(e.med.orders) != 0 {
				t.Errorf("%s: an order was written", c.name)
			}
		}
	})
	t.Run("duplicate and not admitted", func(t *testing.T) {
		e := newMarEnv(fakePatients{err: domain.ErrPatientNotFound})
		o := e.order(t, prodCef, "iv", "tid", nil)
		if _, err := e.svc.CreateMedOrder(ctx, doctor, admID, in); !errors.Is(err, domain.ErrDuplicateOrder) {
			t.Fatalf("duplicate: %v", err)
		}
		if _, err := e.svc.StopMedOrder(ctx, doctor, admID, o.ID, "Course changed"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.CreateMedOrder(ctx, doctor, admID, in); err != nil {
			t.Fatalf("after stopping the old order: %v", err)
		}
		e.adm.status = domain.Discharged
		if _, err := e.svc.CreateMedOrder(ctx, doctor, admID, domain.MedOrderInput{ProductID: prodPara, Route: "by_mouth", Freq: "qd", QtyPerDose: 1}); !errors.Is(err, domain.ErrNotAdmitted) {
			t.Fatalf("discharged: %v", err)
		}
	})
	t.Run("unknown admission", func(t *testing.T) {
		e := newMarEnv(fakePatients{})
		if _, err := e.svc.CreateMedOrder(ctx, doctor, "0192b200-0000-7000-8000-0000000000ff", in); !errors.Is(err, domain.ErrAdmissionNotFound) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestStopAndHold(t *testing.T) {
	ctx := context.Background()
	e := newMarEnv(fakePatients{err: domain.ErrPatientNotFound})
	o := e.order(t, prodCef, "iv", "tid", nil)
	if _, err := e.svc.StopMedOrder(ctx, nurse, admID, o.ID, "Course changed to oral"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("nurse stop: %v", err)
	}
	if _, err := e.svc.HoldMedOrder(ctx, nurse, admID, o.ID, false, "BP 88/50"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("nurse hold: %v", err)
	}
	var ve *domain.ValidationError
	if _, err := e.svc.HoldMedOrder(ctx, doctor, admID, o.ID, false, "ab"); !errors.As(err, &ve) {
		t.Fatalf("short hold reason: %v", err)
	}
	if _, err := e.svc.StopMedOrder(ctx, doctor, admID, o.ID, " x "); !errors.As(err, &ve) {
		t.Fatalf("short stop reason: %v", err)
	}
	h, err := e.svc.HoldMedOrder(ctx, doctor, admID, o.ID, false, "BP 88/50, hold antihypertensive")
	if err != nil || h.Held == nil || h.Held.Reason != "BP 88/50, hold antihypertensive" || h.Held.By != "dr. Rina Hartono" || !h.Running {
		t.Fatalf("hold = %+v err=%v", h, err)
	}
	if r, err := e.svc.HoldMedOrder(ctx, doctor, admID, o.ID, true, ""); err != nil || r.Held != nil {
		t.Fatalf("release = %+v err=%v", r, err)
	}
	s, err := e.svc.StopMedOrder(ctx, doctor, admID, o.ID, "Course changed to oral")
	if err != nil || s.Stopped == nil || s.Stopped.Reason != "Course changed to oral" || s.Running {
		t.Fatalf("stop = %+v err=%v", s, err)
	}
	if _, err := e.svc.StopMedOrder(ctx, doctor, admID, o.ID, "Again please"); !errors.Is(err, domain.ErrOrderAlreadyStop) {
		t.Fatalf("second stop: %v", err)
	}
	if _, err := e.svc.HoldMedOrder(ctx, doctor, admID, o.ID, false, "Should not work"); !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("hold a stopped order: %v", err)
	}
	if _, err := e.svc.StopMedOrder(ctx, doctor, admID, "0192c100-0000-7000-8000-0000000000ff", "Whatever"); !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("unknown order: %v", err)
	}
	want := []string{"inpatient.medication_order", "inpatient.medication_hold", "inpatient.medication_release", "inpatient.medication_stop"}
	if fmt.Sprint(e.audit.actions) != fmt.Sprint(want) {
		t.Fatalf("audit = %v, want %v", e.audit.actions, want)
	}
}

// The order of the checks is part of the contract: each case breaks the named check and everything after it, so the first one must win.
func TestGiveDoseCheckOrder(t *testing.T) {
	ctx := context.Background()
	type setup struct {
		e *marEnv
		o domain.MedOrder
		a authctx.Principal
		g service.GiveInput
	}
	// Ceftriaxone iv: a second check is needed. The patient (Penicillin allergy) can take it.
	fresh := func(t *testing.T) setup {
		e := newMarEnv(fakePatients{})
		o := e.order(t, prodCef, "iv", "tid", ip2(5))
		g := goodGive(o, "14:00")
		g.CheckerID = checkerID
		return setup{e, o, nurse, g}
	}
	tests := []struct {
		name   string
		break_ func(*setup)
		check  func(error) bool
		code   string
	}{
		{"1 unknown order", func(s *setup) { s.g.OrderID = "0192c100-0000-7000-8000-0000000000ff" }, func(e error) bool { return errors.Is(e, domain.ErrOrderNotFound) }, "order_not_found"},
		{"1 not admitted", func(s *setup) { s.e.adm.status = domain.Discharged }, func(e error) bool { return errors.Is(e, domain.ErrNotAdmitted) }, "not_admitted"},
		{"2 stopped", func(s *setup) { s.e.med.orders[s.o.ID].Stopped = &domain.Mark{} }, func(e error) bool { return errors.Is(e, domain.ErrOrderStopped) }, "order_stopped"},
		{"2 held", func(s *setup) { s.e.med.orders[s.o.ID].Held = &domain.Mark{Reason: "BP low"} }, func(e error) bool {
			var h *domain.OrderHeldError
			return errors.As(e, &h) && h.Reason == "BP low"
		}, "order_held"},
		{"2 finished", func(s *setup) { *s.e.clock = s.e.clock.Add(6 * 24 * time.Hour) }, func(e error) bool { return errors.Is(e, domain.ErrCourseFinished) }, "course_finished"},
		{"3 slot required", func(s *setup) { s.g.Slot = nil }, func(e error) bool { return errors.Is(e, domain.ErrSlotRequired) }, "slot_required"},
		{"3 slot not planned", func(s *setup) { t := slotAt("15:00"); s.g.Slot = &t }, func(e error) bool { return errors.Is(e, domain.ErrSlotNotPlanned) }, "slot_not_planned"},
		{"3 already recorded", func(s *setup) {
			s.e.med.doses = append(s.e.med.doses, domain.Dose{OrderID: s.o.ID, Slot: slotAt("14:00"), Status: domain.StatusGiven})
		}, func(e error) bool { return errors.Is(e, domain.ErrDoseRecorded) }, "dose_already_recorded"},
		{"4 id check", func(s *setup) { s.g.IDChecked = false }, func(e error) bool { return errors.Is(e, domain.ErrIDCheckRequired) }, "id_check_required"},
		{"4 allergy check", func(s *setup) { s.g.AllergyChecked = false }, func(e error) bool { return errors.Is(e, domain.ErrAllergyCheckReq) }, "allergy_check_required"},
		{"5 allergy conflict", func(s *setup) {
			s.e.med.orders[s.o.ID].Name = "Penicillin G"
		}, func(e error) bool {
			var a *domain.AllergyConflictError
			return errors.As(e, &a) && a.Allergy == "Penicillin"
		}, "allergy_conflict"},
		{"6 product unavailable", func(s *setup) {
			p := s.e.ph.products[prodCef]
			p.Active = false
			s.e.ph.products[prodCef] = p
		}, func(e error) bool { return errors.Is(e, domain.ErrProductUnavailable) }, "product_unavailable"},
		{"7 second check required", func(s *setup) { s.g.CheckerID = "" }, func(e error) bool { return errors.Is(e, domain.ErrSecondCheckReq) }, "second_check_required"},
		{"7 checker same as giver", func(s *setup) { s.g.CheckerID = nurseID }, func(e error) bool { return errors.Is(e, domain.ErrCheckerSame) }, "checker_same_as_giver"},
		{"7 witness not a member", func(s *setup) { s.g.CheckerID = "0192f000-0000-7000-8000-0000000000aa" }, func(e error) bool { return errors.Is(e, domain.ErrWitnessInvalid) }, "witness_invalid"},
		{"7 witness wrong role", func(s *setup) { s.g.CheckerID = outsider }, func(e error) bool { return errors.Is(e, domain.ErrWitnessInvalid) }, "witness_invalid"},
		{"7 witness not an id", func(s *setup) { s.g.CheckerID = "nobody" }, func(e error) bool { return errors.Is(e, domain.ErrWitnessInvalid) }, "witness_invalid"},
		{"8 insufficient stock", func(s *setup) { s.e.ph.stock[prodCef] = 0 }, func(e error) bool {
			var st *domain.InsufficientStockError
			return errors.As(e, &st) && st.Have == 0 && st.Unit == "vial"
		}, "insufficient_stock"},
		{"bill closed", func(s *setup) { s.e.bill.closed = true }, func(e error) bool { return errors.Is(e, domain.ErrBillClosed) }, "bill_closed"},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			s := fresh(t)
			c.break_(&s)
			_, err := s.e.svc.GiveDose(ctx, s.a, admID, s.g)
			if err == nil || !c.check(err) {
				t.Fatalf("err = %v, want %s", err, c.code)
			}
			if len(s.e.med.doses) != boolInt(c.name == "3 already recorded") {
				t.Fatalf("doses = %d: a dose was written", len(s.e.med.doses))
			}
			if len(s.e.ph.deducted) != 0 || len(s.e.bill.lines) != 0 {
				t.Fatalf("stock or bill changed: %v %v", s.e.ph.deducted, s.e.bill.lines)
			}
		})
	}
	// Everything wrong at once: the earliest check wins, in the contract order.
	s := fresh(t)
	s.g.Slot, s.g.IDChecked, s.g.AllergyChecked, s.g.CheckerID = nil, false, false, ""
	s.e.ph.stock[prodCef] = 0
	if _, err := s.e.svc.GiveDose(ctx, s.a, admID, s.g); !errors.Is(err, domain.ErrSlotRequired) {
		t.Fatalf("multi-fault = %v, want slot_required first", err)
	}
	s.g.Slot = func() *time.Time { x := slotAt("14:00"); return &x }()
	if _, err := s.e.svc.GiveDose(ctx, s.a, admID, s.g); !errors.Is(err, domain.ErrIDCheckRequired) {
		t.Fatalf("multi-fault = %v, want id_check_required next", err)
	}
	s.g.IDChecked = true
	if _, err := s.e.svc.GiveDose(ctx, s.a, admID, s.g); !errors.Is(err, domain.ErrAllergyCheckReq) {
		t.Fatalf("multi-fault = %v, want allergy_check_required next", err)
	}
	s.g.AllergyChecked = true
	if _, err := s.e.svc.GiveDose(ctx, s.a, admID, s.g); !errors.Is(err, domain.ErrSecondCheckReq) {
		t.Fatalf("multi-fault = %v, want second_check_required before stock", err)
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestGiveDoseSuccessAndSecondCheckKinds(t *testing.T) {
	ctx := context.Background()
	e := newMarEnv(fakePatients{err: domain.ErrPatientNotFound})
	cef := e.order(t, prodCef, "iv", "tid", ip2(5))
	g := goodGive(cef, "14:00")
	g.CheckerID, g.Note = checkerID, "Given slowly over 5 min"
	d, err := e.svc.GiveDose(ctx, nurse, admID, g)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != "given" || !d.Slot.Equal(slotAt("14:00")) || !d.At.Equal(marNow()) || d.By != "Ns. Wulan" || d.Checker != "Ns. Dewi" || d.Qty != 1 || len(d.Allocations) != 1 || d.BillLineID == "" {
		t.Fatalf("dose = %+v", d)
	}
	if len(e.ph.deducted) != 1 || e.ph.deducted[0].Ref != "RI-26-001" || e.ph.deducted[0].Reason != "Ward dose: Given slowly over 5 min" || e.ph.deducted[0].WitnessID != "" {
		t.Fatalf("deduct = %+v", e.ph.deducted)
	}
	if len(e.bill.lines) != 1 || e.bill.lines[0].Kind != "medicine" || e.bill.lines[0].Amount != 25000 || e.bill.lines[0].SourceID != d.ID {
		t.Fatalf("bill = %+v", e.bill.lines)
	}
	if e.med.events[0] != "Given: Ceftriaxone injection (14:00)." {
		t.Fatalf("event = %q", e.med.events[0])
	}
	if got := e.audit.actions[len(e.audit.actions)-1]; got != "inpatient.dose.given" {
		t.Fatalf("audit = %v", e.audit.actions)
	}
	// The same slot a second time.
	if _, err := e.svc.GiveDose(ctx, nurse, admID, g); !errors.Is(err, domain.ErrDoseRecorded) {
		t.Fatalf("repeat = %v", err)
	}
	// A doctor may give a dose too; a front-desk member and the admin may not.
	g2 := goodGive(cef, "22:00")
	g2.CheckerID = checkerID
	if _, err := e.svc.GiveDose(ctx, doctor, admID, g2); err != nil {
		t.Fatalf("doctor dose: %v", err)
	}
	for _, p := range []authctx.Principal{pr("admin", adminID), pr("staff", outsider), pr("finance", "u9")} {
		if _, err := e.svc.GiveDose(ctx, p, admID, goodGive(cef, "06:00")); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", p.Role, err)
		}
	}
	// Paracetamol: no second check, price 0 so no bill line.
	para := e.order(t, prodPara, "by_mouth", "qd", nil)
	pd, err := e.svc.GiveDose(ctx, nurse, admID, goodGive(para, "08:00"))
	if err != nil || pd.BillLineID != "" || len(e.bill.lines) != 2 || pd.Checker != "" {
		t.Fatalf("paracetamol dose = %+v err=%v lines=%d", pd, err, len(e.bill.lines))
	}
	// Insulin by an under-the-skin route still needs a checker; morphine books the checker as the witness.
	ins := e.order(t, prodIns, "under_the_skin", "qd", nil)
	if _, err := e.svc.GiveDose(ctx, nurse, admID, goodGive(ins, "08:00")); !errors.Is(err, domain.ErrSecondCheckReq) {
		t.Fatalf("insulin without a checker: %v", err)
	}
	mo := e.order(t, prodMorph, "by_mouth", "qid", nil)
	mg := goodGive(mo, "12:00")
	if _, err := e.svc.GiveDose(ctx, nurse, admID, mg); !errors.Is(err, domain.ErrSecondCheckReq) {
		t.Fatalf("controlled without a checker: %v", err)
	}
	mg.CheckerID = checkerID
	if _, err := e.svc.GiveDose(ctx, nurse, admID, mg); err != nil {
		t.Fatalf("controlled: %v", err)
	}
	if last := e.ph.deducted[len(e.ph.deducted)-1]; last.ProductID != prodMorph || last.WitnessID != checkerID {
		t.Fatalf("controlled deduct = %+v", last)
	}
}

func TestPRNDoses(t *testing.T) {
	ctx := context.Background()
	e := newMarEnv(fakePatients{err: domain.ErrPatientNotFound})
	o := e.order(t, prodPara, "by_mouth", "prn", nil)
	g := service.GiveInput{OrderID: o.ID, IDChecked: true, AllergyChecked: true, HasIdemKey: false}
	var ve *domain.ValidationError
	if _, err := e.svc.GiveDose(ctx, nurse, admID, g); !errors.As(err, &ve) || ve.Fields["idempotency_key"] == "" {
		t.Fatalf("no key: %v", err)
	}
	g.HasIdemKey = true
	s := slotAt("08:00")
	g.Slot = &s
	if _, err := e.svc.GiveDose(ctx, nurse, admID, g); !errors.Is(err, domain.ErrSlotNotPlanned) {
		t.Fatalf("a slot on a prn order: %v", err)
	}
	g.Slot = nil
	d, err := e.svc.GiveDose(ctx, nurse, admID, g)
	if err != nil || !d.Slot.Equal(marNow()) || !d.At.Equal(marNow()) {
		t.Fatalf("prn dose = %+v err=%v", d, err)
	}
	*e.clock = e.clock.Add(time.Hour)
	if _, err := e.svc.GiveDose(ctx, nurse, admID, g); err != nil {
		t.Fatalf("a second prn dose an hour later: %v", err)
	}
	rows, err := e.svc.ListMedOrders(ctx, nurse, admID, "", false)
	if err != nil || len(rows) != 1 || len(rows[0].Slots) != 2 || rows[0].Slots[0].State != "given" {
		t.Fatalf("prn list = %+v err=%v", rows, err)
	}
}

func TestRecordNotGiven(t *testing.T) {
	ctx := context.Background()
	e := newMarEnv(fakePatients{err: domain.ErrPatientNotFound})
	o := e.order(t, prodCef, "iv", "tid", nil)
	s := slotAt("14:00")
	in := service.NotGivenInput{OrderID: o.ID, Slot: &s, Reason: "BP 92/60, doctor told"}
	if _, err := e.svc.RecordNotGiven(ctx, pr("admin", adminID), admID, in); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("admin: %v", err)
	}
	var ve *domain.ValidationError
	short := in
	short.Reason = "no"
	if _, err := e.svc.RecordNotGiven(ctx, nurse, admID, short); !errors.As(err, &ve) {
		t.Fatalf("short reason: %v", err)
	}
	bad := in
	other := slotAt("15:00")
	bad.Slot = &other
	if _, err := e.svc.RecordNotGiven(ctx, nurse, admID, bad); !errors.Is(err, domain.ErrSlotNotPlanned) {
		t.Fatalf("off-plan slot: %v", err)
	}
	bad.OrderID = "0192c100-0000-7000-8000-0000000000ff"
	if _, err := e.svc.RecordNotGiven(ctx, nurse, admID, bad); !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("unknown order: %v", err)
	}
	d, err := e.svc.RecordNotGiven(ctx, nurse, admID, in)
	if err != nil || d.Status != "held" || d.Note != "BP 92/60, doctor told" || d.Qty != 0 || len(e.ph.deducted) != 0 || len(e.bill.lines) != 0 {
		t.Fatalf("dose = %+v err=%v", d, err)
	}
	if _, err := e.svc.RecordNotGiven(ctx, nurse, admID, in); !errors.Is(err, domain.ErrDoseRecorded) {
		t.Fatalf("repeat: %v", err)
	}
	g := goodGive(o, "14:00")
	g.CheckerID = checkerID
	if _, err := e.svc.GiveDose(ctx, nurse, admID, g); !errors.Is(err, domain.ErrDoseRecorded) {
		t.Fatalf("giving a slot recorded as not given: %v", err)
	}
	if e.med.events[0] != "Not given: Ceftriaxone injection (14:00)." {
		t.Fatalf("event = %q", e.med.events[0])
	}
}

func TestListStatesAndDueBoard(t *testing.T) {
	ctx := context.Background()
	e := newMarEnv(fakePatients{err: domain.ErrPatientNotFound})
	cef := e.order(t, prodCef, "iv", "tid", ip2(5)) // 06:00, 14:00, 22:00; now is 10:00
	g := goodGive(cef, "06:00")
	g.CheckerID = checkerID
	if _, err := e.svc.GiveDose(ctx, nurse, admID, g); err != nil {
		t.Fatal(err)
	}
	*e.clock = e.clock.Add(3*time.Hour + 30*time.Minute) // 13:30: 14:00 is soon
	rows, err := e.svc.ListMedOrders(ctx, doctor, admID, "", false)
	if err != nil || len(rows) != 1 {
		t.Fatalf("list = %v err=%v", rows, err)
	}
	var states []string
	for _, s := range rows[0].Slots {
		states = append(states, s.State)
	}
	if fmt.Sprint(states) != "[given soon later]" || rows[0].Slots[0].Local != "2026-12-22 06:00" || rows[0].Slots[0].Dose == nil {
		t.Fatalf("states = %v slots=%+v", states, rows[0].Slots)
	}
	*e.clock = e.clock.Add(time.Hour) // 14:30: 14:00 is not late yet; 14:31 is
	if rows, _ = e.svc.ListMedOrders(ctx, doctor, admID, "", false); rows[0].Slots[1].State != "soon" {
		t.Fatalf("at +30 min = %s", rows[0].Slots[1].State)
	}
	*e.clock = e.clock.Add(time.Minute)
	if rows, _ = e.svc.ListMedOrders(ctx, doctor, admID, "", false); rows[0].Slots[1].State != "late" {
		t.Fatalf("at +31 min = %s", rows[0].Slots[1].State)
	}
	// A held order shows order_held on its open slots; a stopped order disappears unless asked for.
	if _, err := e.svc.HoldMedOrder(ctx, doctor, admID, cef.ID, false, "BP 88/50"); err != nil {
		t.Fatal(err)
	}
	rows, _ = e.svc.ListMedOrders(ctx, doctor, admID, "", false)
	if rows[0].Slots[1].State != "order_held" || rows[0].Slots[0].State != "given" {
		t.Fatalf("held states = %+v", rows[0].Slots)
	}
	board, err := e.svc.MedicinesDue(ctx, nurse, "", "", "")
	if err != nil || board.Summary.HeldOrders != 1 || len(board.Rows) != 1 || board.Rows[0].Order.Held == nil || board.Summary.GivenToday != 1 {
		t.Fatalf("board = %+v err=%v", board, err)
	}
	if _, err := e.svc.HoldMedOrder(ctx, doctor, admID, cef.ID, true, ""); err != nil {
		t.Fatal(err)
	}
	board, _ = e.svc.MedicinesDue(ctx, nurse, "", "afternoon", "")
	if board.Summary.Late != 1 || board.Summary.Soon != 0 || len(board.Rows) != 1 || len(board.Rows[0].Slots) != 1 || board.Rows[0].Slots[0].State != "late" || board.Rows[0].Admission.Bed != "A-03" {
		t.Fatalf("afternoon board = %+v", board)
	}
	if board, _ = e.svc.MedicinesDue(ctx, nurse, "", "morning", ""); len(board.Rows) != 0 {
		t.Fatalf("no tid slot is in the morning shift: %+v", board)
	}
	board, _ = e.svc.MedicinesDue(ctx, nurse, "", "night", "") // 06:00 and 22:00 are both night shift
	if len(board.Rows) != 1 || len(board.Rows[0].Slots) != 2 || board.Rows[0].Slots[0].State != "given" || board.Rows[0].Slots[1].State != "later" {
		t.Fatalf("night board = %+v", board)
	}
	if board, _ = e.svc.MedicinesDue(ctx, nurse, "2026-12-23", "afternoon", ""); board.Summary.Late != 0 || board.Summary.Soon != 0 || board.Rows[0].Slots[0].State != "later" {
		t.Fatalf("tomorrow = %+v", board)
	}
	var ve *domain.ValidationError
	if _, err := e.svc.MedicinesDue(ctx, nurse, "", "dawn", ""); !errors.As(err, &ve) {
		t.Fatalf("bad shift: %v", err)
	}
	if _, err := e.svc.MedicinesDue(ctx, nurse, "22-12-2026", "", ""); !errors.As(err, &ve) {
		t.Fatalf("bad date: %v", err)
	}
	if _, err := e.svc.MedicinesDue(ctx, nurse, "", "", "Z"); !errors.As(err, &ve) {
		t.Fatalf("bad ward: %v", err)
	}
	if _, err := e.svc.MedicinesDue(ctx, pr("staff", outsider), "", "", ""); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("staff: %v", err)
	}
	if _, err := e.svc.StopMedOrder(ctx, doctor, admID, cef.ID, "Course changed"); err != nil {
		t.Fatal(err)
	}
	if rows, _ = e.svc.ListMedOrders(ctx, doctor, admID, "", false); len(rows) != 0 {
		t.Fatalf("a stopped order is listed: %v", rows)
	}
	rows, _ = e.svc.ListMedOrders(ctx, doctor, admID, "", true)
	if len(rows) != 1 || rows[0].Running || len(rows[0].Slots) != 1 || rows[0].Slots[0].State != "given" {
		t.Fatalf("stopped list = %+v", rows)
	}
	if board, _ = e.svc.MedicinesDue(ctx, nurse, "", "", ""); len(board.Rows) != 0 {
		t.Fatalf("stopped order on the board: %+v", board)
	}
}

func TestMarReadsAreAuditedAndFailClosed(t *testing.T) {
	ctx := context.Background()
	e := newMarEnv(fakePatients{err: domain.ErrPatientNotFound})
	e.order(t, prodPara, "by_mouth", "qd", nil)
	if _, err := e.svc.ListMedOrders(ctx, pr("staff", outsider), admID, "", false); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("staff list: %v", err)
	}
	if _, err := e.svc.ListMedOrders(ctx, pr("admin", adminID), admID, "", false); err != nil {
		t.Fatalf("admin list: %v", err)
	}
	if _, err := e.svc.MedicinesDue(ctx, nurse, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if n := len(e.audit.actions); e.audit.actions[n-2] != "inpatient.medication_orders_list" || e.audit.actions[n-1] != "inpatient.medicines_due" {
		t.Fatalf("audit = %v", e.audit.actions)
	}
	e.audit.fail = true
	if _, err := e.svc.MedicinesDue(ctx, nurse, "", "", ""); err == nil {
		t.Fatal("an audit failure must fail the read")
	}
	if _, err := e.svc.ListMedOrders(ctx, nurse, admID, "", false); err == nil {
		t.Fatal("an audit failure must fail the read")
	}
}
