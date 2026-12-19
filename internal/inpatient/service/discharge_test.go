package service_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
)

// fakeBilling keeps lines in memory and adds a line once per source id, like the real billing module.
type fakeBilling struct {
	lines  []domain.BillLine
	seen   map[string]bool
	paid   bool
	opened bool
}

func (b *fakeBilling) info() domain.BillInfo {
	out := domain.BillInfo{ID: "bill1", Number: "BIL-26-00001", Status: "open", Lines: append([]domain.BillLine(nil), b.lines...)}
	if b.paid {
		out.Status = "paid"
	}
	for _, l := range b.lines {
		out.Total += l.Amount
	}
	out.Payable = out.Total
	return out
}

func (b *fakeBilling) Bill(context.Context, string, string) (domain.BillInfo, bool, error) {
	return b.info(), b.opened, nil
}

func (b *fakeBilling) Charge(_ context.Context, _ domain.Actor, _ domain.Admission, lines []domain.ChargeLine) (domain.BillInfo, int, error) {
	if b.paid {
		return domain.BillInfo{}, 0, domain.ErrBillClosed
	}
	if b.seen == nil {
		b.seen = map[string]bool{}
	}
	b.opened = true
	added := 0
	for _, l := range lines {
		if l.SourceID != "" && b.seen[l.SourceID] {
			continue
		}
		b.seen[l.SourceID] = true
		b.lines = append(b.lines, domain.BillLine{ID: fmt.Sprint("l", len(b.lines)), Kind: l.Kind, Label: l.Label, Amount: l.Amount, Date: l.Date, Ref: l.Ref})
		added++
	}
	return b.info(), added, nil
}

type dischargeAdm struct {
	fakeAdm
	admittedAt  time.Time
	charged     int
	setCharged  int
	file        domain.DischargeFile
	signed      []string
	leaveSettle *bool
}

func (d *dischargeAdm) Get(_ context.Context, _, id string) (domain.Admission, error) {
	return domain.Admission{ID: id, Number: "RI-26-001", Name: "Aisyah", Status: domain.Admitted, AdmittedAt: d.admittedAt, ChargedDays: d.charged, Diagnosis: "Dengue"}, nil
}
func (d *dischargeAdm) Chart(context.Context, string, string) (domain.Chart, error) {
	var c domain.Chart
	for _, date := range d.signed {
		c.Rounds = append(c.Rounds, domain.Round{Date: date, Status: "signed", A: "Dengue, improving."})
	}
	return c, nil
}
func (d *dischargeAdm) Discharge(context.Context, string, string) (domain.DischargeFile, error) {
	return d.file, nil
}
func (d *dischargeAdm) SetChargedDays(_ context.Context, _, _ string, n int) error {
	d.setCharged = n
	return nil
}
func (d *dischargeAdm) Leave(_ context.Context, _, _, _ string, settled bool, _ *time.Location, _ time.Time) (domain.Admission, error) {
	d.leaveSettle = &settled
	return domain.Admission{}, nil
}

func jakarta() *time.Location {
	l, _ := time.LoadLocation("Asia/Jakarta")
	return l
}

func newDischarge(adm *dischargeAdm, bill *fakeBilling, now time.Time) *service.Service {
	staff := fakeStaff{docID: {ID: docID, Name: "dr. Rina Hartono", Role: "doctor"}, "u1": {ID: "u1", Name: "Actor", Role: "nurse"}}
	return service.New(&settingsStore{set: openSettings}, fakeFacilities{"clinic"}, &fakeAudit{},
		service.WithAdmissions(adm, staff, fakePatients{}), service.WithBilling(bill), service.WithClock(func() time.Time { return now }))
}

func TestRoomDaysIsIdempotentAndDatedAcrossMonthEnd(t *testing.T) {
	loc := jakarta()
	admitted := time.Date(2026, 10, 30, 22, 0, 0, 0, loc)
	now := time.Date(2026, 11, 2, 9, 0, 0, 0, loc) // day 4: Oct 30, Oct 31, Nov 1, Nov 2
	adm, bill := &dischargeAdm{admittedAt: admitted}, &fakeBilling{}
	s := newDischarge(adm, bill, now)
	got, err := s.ChargeRoomDays(context.Background(), who("nurse"), admID)
	if err != nil || got.Added != 4 || got.ChargedDays != 4 || adm.setCharged != 4 {
		t.Fatalf("first call = %+v err=%v setCharged=%d", got, err, adm.setCharged)
	}
	want := []string{"2026-10-30", "2026-10-31", "2026-11-01", "2026-11-02"}
	for i, d := range want {
		if bill.lines[i].Date != d || bill.lines[i].Label != fmt.Sprintf("Room and nursing care, day %d", i+1) || bill.lines[i].Amount != 350000 {
			t.Fatalf("line %d = %+v, want date %s", i, bill.lines[i], d)
		}
	}
	// The store's charged_days has not been persisted in this fake, so the same four lines are offered again: none is added twice.
	again, err := s.ChargeRoomDays(context.Background(), who("nurse"), admID)
	if err != nil || again.Added != 0 || len(bill.lines) != 4 {
		t.Fatalf("second call added %d, %d lines, err=%v", again.Added, len(bill.lines), err)
	}
	// After charged_days is saved only the new day is offered.
	adm.charged = 4
	s = newDischarge(adm, bill, now.Add(24*time.Hour))
	third, err := s.ChargeRoomDays(context.Background(), who("finance"), admID)
	if err != nil || third.Added != 1 || bill.lines[4].Date != "2026-11-03" {
		t.Fatalf("third call = %+v err=%v lines=%d", third, err, len(bill.lines))
	}
}

func TestRoomDaysAddsSignedRoundsOnce(t *testing.T) {
	loc := jakarta()
	adm := &dischargeAdm{admittedAt: time.Date(2026, 10, 1, 8, 0, 0, 0, loc), signed: []string{"2026-10-01", "2026-10-02"}}
	bill := &fakeBilling{}
	s := newDischarge(adm, bill, time.Date(2026, 10, 2, 12, 0, 0, 0, loc))
	for i := 0; i < 2; i++ {
		if _, err := s.ChargeRoomDays(context.Background(), who("admin"), admID); err != nil {
			t.Fatal(err)
		}
	}
	visites := 0
	for _, l := range bill.lines {
		if l.Kind == "consultation" {
			visites++
			if l.Amount != 150000 {
				t.Errorf("visite amount = %d", l.Amount)
			}
		}
	}
	if visites != 2 || len(bill.lines) != 4 {
		t.Fatalf("%d visites, %d lines: %+v", visites, len(bill.lines), bill.lines)
	}
}

func TestChargeRules(t *testing.T) {
	loc := jakarta()
	now := time.Date(2026, 10, 22, 9, 0, 0, 0, loc)
	ctx := context.Background()
	mk := func() (*service.Service, *fakeBilling) {
		b := &fakeBilling{}
		return newDischarge(&dischargeAdm{admittedAt: now.Add(-48 * time.Hour)}, b, now), b
	}
	s, bill := mk()
	c, err := s.Charge(ctx, who("nurse"), admID, service.ChargeInput{Label: "Oxygen, per hour", Amount: 60000, Qty: 6, Date: "2026-10-22"})
	if err != nil || c.Line.Amount != 360000 || c.Line.Label != "Oxygen, per hour × 6" || c.Line.Kind != "other" || c.Bill.Total != 360000 {
		t.Fatalf("charge = %+v err=%v", c, err)
	}
	if c.Line.Ref != "RI-26-001" || c.Line.Date != "2026-10-22" {
		t.Fatalf("line = %+v", c.Line)
	}
	if c2, _ := s.Charge(ctx, who("nurse"), admID, service.ChargeInput{Label: "Nebulizer", Amount: 80000}); c2.Line.Label != "Nebulizer" || c2.Line.Date != "2026-10-22" {
		t.Fatalf("defaults: %+v", c2.Line)
	}
	bad := []struct {
		name string
		in   service.ChargeInput
		key  string
	}{
		{"zero amount", service.ChargeInput{Label: "Oxygen", Amount: 0}, "amount"},
		{"negative amount", service.ChargeInput{Label: "Oxygen", Amount: -5}, "amount"},
		{"no label", service.ChargeInput{Label: " ", Amount: 10}, "label"},
		{"qty too big", service.ChargeInput{Label: "Oxygen", Amount: 10, Qty: 100}, "qty"},
		{"qty negative", service.ChargeInput{Label: "Oxygen", Amount: 10, Qty: -1}, "qty"},
		{"bad kind", service.ChargeInput{Label: "Oxygen", Amount: 10, Kind: "document"}, "kind"},
		{"bad date", service.ChargeInput{Label: "Oxygen", Amount: 10, Date: "22/10/2026"}, "date"},
		{"line over the limit", service.ChargeInput{Label: "Oxygen", Amount: 60_000_000, Qty: 2}, "amount"},
	}
	for _, tc := range bad {
		var ve *domain.ValidationError
		if _, err := s.Charge(ctx, who("nurse"), admID, tc.in); !errors.As(err, &ve) || ve.Fields[tc.key] == "" {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	n := len(bill.lines)
	bill.paid = true
	if _, err := s.Charge(ctx, who("nurse"), admID, service.ChargeInput{Label: "Oxygen", Amount: 10}); !errors.Is(err, domain.ErrBillClosed) || len(bill.lines) != n {
		t.Fatalf("paid bill: %v", err)
	}
	for _, role := range []string{"staff", "pharmacist"} {
		s, _ := mk()
		if _, err := s.Charge(ctx, who(role), admID, service.ChargeInput{Label: "Oxygen", Amount: 10}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s charging: %v", role, err)
		}
	}
	s, _ = mk()
	if _, err := s.ChargeRoomDays(ctx, who("doctor"), admID); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("a doctor does not run the room-day catch-up: %v", err)
	}
}

func TestBillViewByDayAndBPJS(t *testing.T) {
	loc := jakarta()
	lines := []domain.BillLine{
		{Kind: "other", Label: "Room and nursing care, day 1", Amount: 350000, Date: "2026-10-21"},
		{Kind: "consultation", Label: "Doctor round (visite), 2026-10-21", Amount: 150000, Date: "2026-10-21"},
		{Kind: "medicine", Label: "Paracetamol", Amount: 28000, Date: "2026-10-21"},
		{Kind: "lab", Label: "Complete blood count", Amount: 95000, Date: "2026-10-21"},
		{Kind: "other", Label: "Oxygen", Amount: 60000}, // no date: counts on the admission day
		{Kind: "other", Label: "Room and nursing care, day 2", Amount: 350000, Date: "2026-10-22"},
	}
	rows := service.ByDay(lines, "2026-10-21")
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	d1 := rows[0]
	if d1.Date != "2026-10-21" || d1.Room != 350000 || d1.Doctor != 150000 || d1.Medicines != 28000 || d1.Tests != 95000 || d1.Other != 60000 || d1.Sum != 683000 {
		t.Fatalf("day 1 = %+v", d1)
	}
	if rows[1].Room != 350000 || rows[1].Sum != 350000 {
		t.Fatalf("day 2 = %+v", rows[1])
	}
	pkg := int64(4200000)
	adm := &dischargeAdm{admittedAt: time.Date(2026, 10, 21, 8, 0, 0, 0, loc)}
	bill := &fakeBilling{opened: true, lines: lines}
	s := newDischarge(adm, bill, time.Date(2026, 10, 22, 8, 0, 0, 0, loc))
	v, err := s.Bill(context.Background(), who("finance"), admID)
	if err != nil || v.Total != 1033000 || v.ToPay != 1033000 || v.IsBPJS {
		t.Fatalf("view = %+v err=%v", v, err)
	}
	_ = pkg
	empty := newDischarge(adm, &fakeBilling{}, time.Now())
	if v, err := empty.Bill(context.Background(), who("doctor"), admID); err != nil || v.Bill != nil || v.Total != 0 || len(v.ByDay) != 0 {
		t.Fatalf("no bill yet: %+v err=%v", v, err)
	}
}

func TestSaveDischargeRoles(t *testing.T) {
	loc := jakarta()
	now := time.Date(2026, 10, 25, 9, 0, 0, 0, loc)
	ctx := context.Background()
	s := newDischarge(&dischargeAdm{admittedAt: now.Add(-72 * time.Hour)}, &fakeBilling{}, now)
	text := "Dengue fever"
	if _, err := s.SaveDischarge(ctx, who("nurse"), admID, domain.DischargeSave{Diagnosis: &text}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("nurse editing the summary: %v", err)
	}
	if _, err := s.SaveDischarge(ctx, who("finance"), admID, domain.DischargeSave{}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("finance: %v", err)
	}
	var ve *domain.ValidationError
	meds := []domain.HomeMed{{Name: " ", Qty: "1"}}
	if _, err := s.SaveDischarge(ctx, who("doctor"), admID, domain.DischargeSave{HomeMeds: &meds}); !errors.As(err, &ve) {
		t.Fatalf("a home medicine needs a name: %v", err)
	}
	if _, err := s.SignDischarge(ctx, who("nurse"), admID); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("only a doctor signs: %v", err)
	}
}

func TestFollowUpMustBeAfterToday(t *testing.T) {
	loc := jakarta()
	now := time.Date(2026, 10, 25, 23, 30, 0, 0, loc)
	ctx := context.Background()
	s := newDischarge(&dischargeAdm{admittedAt: now.Add(-72 * time.Hour)}, &fakeBilling{}, now)
	for name, at := range map[string]time.Time{
		"later today":    time.Date(2026, 10, 25, 23, 59, 0, 0, loc),
		"an hour ago":    now.Add(-time.Hour),
		"just after now": now.Add(time.Minute),
	} {
		if _, err := s.SetFollowUp(ctx, who("nurse"), admID, service.FollowUpInput{At: at, DoctorID: docID}); !errors.Is(err, domain.ErrFollowUpNotFuture) {
			t.Errorf("%s: %v", name, err)
		}
	}
	var ve *domain.ValidationError
	if _, err := s.SetFollowUp(ctx, who("nurse"), admID, service.FollowUpInput{At: now.Add(48 * time.Hour), DoctorID: nurseID}); !errors.As(err, &ve) {
		t.Fatalf("follow-up with a nurse as doctor: %v", err)
	}
}

func TestLeavePassesBillState(t *testing.T) {
	loc := jakarta()
	now := time.Date(2026, 10, 25, 9, 0, 0, 0, loc)
	for name, tc := range map[string]struct {
		bill    *fakeBilling
		settled bool
	}{
		"no bill is nothing to pay": {&fakeBilling{}, true},
		"open bill with an amount":  {&fakeBilling{opened: true, lines: []domain.BillLine{{Amount: 100}}}, false},
		"paid bill":                 {&fakeBilling{opened: true, paid: true, lines: []domain.BillLine{{Amount: 100}}}, true},
	} {
		adm := &dischargeAdm{admittedAt: now.Add(-72 * time.Hour)}
		if _, err := newDischarge(adm, tc.bill, now).Leave(context.Background(), who("nurse"), admID); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if adm.leaveSettle == nil || *adm.leaveSettle != tc.settled {
			t.Errorf("%s: settled = %v, want %v", name, adm.leaveSettle, tc.settled)
		}
	}
	if _, err := newDischarge(&dischargeAdm{admittedAt: now}, &fakeBilling{}, now).Leave(context.Background(), who("finance"), admID); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("finance leaving: %v", err)
	}
}

func TestLetterNeedsSignedSummary(t *testing.T) {
	loc := jakarta()
	now := time.Date(2026, 10, 25, 9, 0, 0, 0, loc)
	adm := &dischargeAdm{admittedAt: now.Add(-96 * time.Hour)}
	s := newDischarge(adm, &fakeBilling{}, now)
	if _, err := s.DischargeLetter(context.Background(), who("doctor"), admID); !errors.Is(err, domain.ErrDischargeNotSigned) {
		t.Fatalf("unsigned: %v", err)
	}
	adm.file = domain.DischargeFile{Exists: true, Signed: &domain.Stamp{At: now, By: "dr. Rina"}}
	l, err := s.DischargeLetter(context.Background(), who("doctor"), admID)
	if err != nil || l.Facility.Name != "Klinik Utama Sehat" || l.StayDays != 5 {
		t.Fatalf("letter = %+v err=%v", l, err)
	}
	if _, err := s.DischargeLetter(context.Background(), who("finance"), admID); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("finance reading a letter: %v", err)
	}
}

func TestServicePricesForFinance(t *testing.T) {
	s := newDischarge(&dischargeAdm{}, &fakeBilling{}, time.Now())
	ps, err := s.ServicePrices(context.Background(), who("finance"))
	if err != nil || len(ps) != 8 || ps[0].Code != "room_day" || ps[0].Amount != 350000 {
		t.Fatalf("prices = %+v err=%v", ps, err)
	}
	if _, err := s.ServicePrices(context.Background(), who("staff")); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("staff: %v", err)
	}
}
