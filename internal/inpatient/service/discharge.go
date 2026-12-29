package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// WithBilling connects the stay's bill (charges, room days, the "bill settled" check).
func WithBilling(b domain.Billing) Option { return func(s *Service) { s.billing = b } }

var (
	dischargeReadRoles = []string{domain.RoleAdmin, domain.RoleDoctor, domain.RoleNurse, "pharmacist"}
	dischargeSaveRoles = []string{domain.RoleDoctor, domain.RoleNurse, "pharmacist"}
	followUpRoles      = []string{domain.RoleDoctor, domain.RoleNurse}
	leaveRoles         = []string{domain.RoleNurse, domain.RoleDoctor, domain.RoleAdmin}
	letterRoles        = []string{domain.RoleAdmin, domain.RoleDoctor, domain.RoleNurse}
	priceRoles         = []string{domain.RoleAdmin, domain.RoleDoctor, domain.RoleNurse, "finance"}
	chargeRoles        = []string{domain.RoleNurse, domain.RoleDoctor, "finance", domain.RoleAdmin}
	roomDayRoles       = []string{domain.RoleNurse, "finance", domain.RoleAdmin}
	billReadRoles      = []string{domain.RoleDoctor, domain.RoleNurse, "finance", domain.RoleAdmin}
)

// DischargeView is the discharge file with its checklist.
type DischargeView struct {
	File      domain.DischargeFile
	Checklist []domain.ChecklistItem
	Blockers  []string
	CanLeave  bool
}

func (s *Service) settled(ctx context.Context, facilityID, admissionID string) (bool, error) {
	if s.billing == nil {
		return true, nil
	}
	b, ok, err := s.billing.Bill(ctx, facilityID, admissionID)
	if err != nil {
		return false, fmt.Errorf("bill: %w", err)
	}
	return !ok || b.Settled(), nil
}

func (s *Service) dischargeView(ctx context.Context, facilityID string, adm domain.Admission, f domain.DischargeFile) (DischargeView, error) {
	if !f.Exists {
		f.Diagnosis = adm.Diagnosis
		if chart, err := s.adm.Chart(ctx, facilityID, adm.ID); err == nil {
			for i := len(chart.Rounds) - 1; i >= 0; i-- {
				if chart.Rounds[i].Status == "signed" {
					f.Done = chart.Rounds[i].A
					break
				}
			}
		}
	}
	if f.HomeMeds == nil {
		f.HomeMeds = []domain.HomeMed{}
	}
	settled, err := s.settled(ctx, facilityID, adm.ID)
	if err != nil {
		return DischargeView{}, err
	}
	items := domain.Checklist(f, settled, s.loc)
	b := domain.Blockers(items)
	return DischargeView{File: f, Checklist: items, Blockers: b, CanLeave: len(b) == 0 && adm.Status == domain.Admitted}, nil
}

// Discharge is GET /inpatient/admissions/{id}/discharge.
func (s *Service) Discharge(ctx context.Context, a authctx.Principal, id string) (DischargeView, error) {
	if err := s.admGate(ctx, a, dischargeReadRoles); err != nil {
		return DischargeView{}, err
	}
	adm, err := s.load(ctx, a, id)
	if err != nil {
		return DischargeView{}, err
	}
	f, err := s.adm.Discharge(ctx, a.FacilityID, id)
	if err != nil {
		return DischargeView{}, err
	}
	v, err := s.dischargeView(ctx, a.FacilityID, adm, f)
	if err != nil {
		return DischargeView{}, err
	}
	return v, s.recAdm(ctx, a, "inpatient.discharge_read", adm, nil)
}

func checkMeds(meds []domain.HomeMed) map[string]string {
	f := map[string]string{}
	if len(meds) > domain.MaxHomeMeds {
		f["home_meds"] = "terlalu banyak"
	}
	for _, m := range meds {
		if strings.TrimSpace(m.Name) == "" || len(m.Name) > 120 || len(m.Instruction) > 200 || len(m.Qty) > 60 {
			f["home_meds"] = "nama wajib diisi (maks 120), petunjuk maks 200, jumlah maks 60 karakter"
		}
	}
	return f
}

// SaveDischarge is PUT /inpatient/admissions/{id}/discharge. A doctor edits the summary; a nurse or pharmacist only the quantities.
func (s *Service) SaveDischarge(ctx context.Context, a authctx.Principal, id string, in domain.DischargeSave) (DischargeView, error) {
	if err := s.admGate(ctx, a, dischargeSaveRoles); err != nil {
		return DischargeView{}, err
	}
	in.QtyOnly = a.Role != domain.RoleDoctor
	if in.QtyOnly && (in.Diagnosis != nil || in.Condition != nil || in.Done != nil || in.Advice != nil) {
		return DischargeView{}, domain.ErrForbidden
	}
	adm, err := s.load(ctx, a, id)
	if err != nil {
		return DischargeView{}, err
	}
	f := map[string]string{}
	for k, v := range map[string]*string{"diagnosis": in.Diagnosis, "condition": in.Condition, "done": in.Done, "advice": in.Advice} {
		if v != nil {
			t := strings.TrimSpace(*v)
			*v = t
			if len(t) > domain.MaxSummaryText {
				f[k] = "terlalu panjang"
			}
		}
	}
	if in.HomeMeds != nil {
		for k, v := range checkMeds(*in.HomeMeds) {
			f[k] = v
		}
		meds := make([]domain.HomeMed, len(*in.HomeMeds))
		for i, m := range *in.HomeMeds {
			meds[i] = domain.HomeMed{Name: strings.TrimSpace(m.Name), Instruction: strings.TrimSpace(m.Instruction), Qty: strings.TrimSpace(m.Qty)}
		}
		in.HomeMeds = &meds
	}
	if len(f) > 0 {
		return DischargeView{}, &domain.ValidationError{Fields: f}
	}
	file, err := s.adm.SaveDischarge(ctx, a.FacilityID, id, in, s.now())
	if err != nil {
		return DischargeView{}, err
	}
	v, err := s.dischargeView(ctx, a.FacilityID, adm, file)
	if err != nil {
		return DischargeView{}, err
	}
	return v, s.recAdm(ctx, a, "inpatient.discharge_save", adm, nil)
}

// SignDischarge is POST /inpatient/admissions/{id}/discharge/sign.
func (s *Service) SignDischarge(ctx context.Context, a authctx.Principal, id string) (DischargeView, error) {
	adm, by, err := s.bedside(ctx, a, doctorOnly, id)
	if err != nil {
		return DischargeView{}, err
	}
	file, err := s.adm.SignDischarge(ctx, a.FacilityID, id, by, s.now())
	if err != nil {
		return DischargeView{}, err
	}
	v, err := s.dischargeView(ctx, a.FacilityID, adm, file)
	if err != nil {
		return DischargeView{}, err
	}
	return v, s.recAdm(ctx, a, "inpatient.discharge_sign", adm, nil)
}

// TickStep is PUT /inpatient/admissions/{id}/discharge/steps/{step}.
func (s *Service) TickStep(ctx context.Context, a authctx.Principal, id, step string, on bool) (DischargeView, error) {
	if !domain.ValidStep(step) {
		return DischargeView{}, &domain.ValidationError{Fields: map[string]string{"step": "harus meds_prepared, explained atau belongings"}}
	}
	roles := []string{domain.RoleNurse}
	if step == domain.StepMedsPrepared {
		roles = []string{"pharmacist", domain.RoleNurse}
	}
	adm, by, err := s.bedside(ctx, a, roles, id)
	if err != nil {
		return DischargeView{}, err
	}
	file, err := s.adm.TickStep(ctx, a.FacilityID, id, step, on, by, s.now())
	if err != nil {
		return DischargeView{}, err
	}
	v, err := s.dischargeView(ctx, a.FacilityID, adm, file)
	if err != nil {
		return DischargeView{}, err
	}
	return v, s.recAdm(ctx, a, "inpatient.discharge_step", adm, map[string]any{"step": step, "on": on})
}

// FollowUpInput is PUT .../discharge/follow-up.
type FollowUpInput struct {
	At       time.Time
	DoctorID string
	Note     string
}

// SetFollowUp books the control visit.
func (s *Service) SetFollowUp(ctx context.Context, a authctx.Principal, id string, in FollowUpInput) (DischargeView, error) {
	adm, by, err := s.bedside(ctx, a, followUpRoles, id)
	if err != nil {
		return DischargeView{}, err
	}
	if in.At.IsZero() {
		return DischargeView{}, &domain.ValidationError{Fields: map[string]string{"at": "wajib diisi"}}
	}
	doctor := ""
	if !validID(in.DoctorID) {
		return DischargeView{}, &domain.ValidationError{Fields: map[string]string{"doctor_user_id": "wajib diisi"}}
	}
	m, ok, err := s.staff.Member(ctx, a.FacilityID, in.DoctorID)
	if err != nil {
		return DischargeView{}, fmt.Errorf("doctor: %w", err)
	}
	if !ok || m.Role != domain.RoleDoctor {
		return DischargeView{}, &domain.ValidationError{Fields: map[string]string{"doctor_user_id": "harus dokter di fasilitas ini"}}
	}
	doctor = m.Name
	if len(in.Note) > 500 {
		return DischargeView{}, &domain.ValidationError{Fields: map[string]string{"note": "terlalu panjang"}}
	}
	// The control visit must be on a later day than today in the facility's time zone.
	n := s.now().In(s.loc)
	startTomorrow := time.Date(n.Year(), n.Month(), n.Day()+1, 0, 0, 0, 0, s.loc)
	if in.At.Before(startTomorrow) {
		return DischargeView{}, domain.ErrFollowUpNotFuture
	}
	file, err := s.adm.SetFollowUp(ctx, a.FacilityID, id, domain.FollowUp{At: in.At, DoctorID: in.DoctorID, Doctor: doctor, Note: strings.TrimSpace(in.Note)}, by, s.now())
	if err != nil {
		return DischargeView{}, err
	}
	v, err := s.dischargeView(ctx, a.FacilityID, adm, file)
	if err != nil {
		return DischargeView{}, err
	}
	return v, s.recAdm(ctx, a, "inpatient.discharge_followup", adm, nil)
}

// Leave is POST /inpatient/admissions/{id}/leave.
func (s *Service) Leave(ctx context.Context, a authctx.Principal, id string) (domain.Admission, error) {
	adm, by, err := s.bedside(ctx, a, leaveRoles, id)
	if err != nil {
		return domain.Admission{}, err
	}
	settled, err := s.settled(ctx, a.FacilityID, id)
	if err != nil {
		return domain.Admission{}, err
	}
	out, err := s.adm.Leave(ctx, a.FacilityID, id, by, settled, s.loc, s.now())
	if err != nil {
		return domain.Admission{}, err
	}
	if err := s.recAdm(ctx, a, "inpatient.discharge", adm, map[string]any{"bed_id": out.BedID}); err != nil {
		return domain.Admission{}, err
	}
	return out, nil
}

// Letter is the data of the printable discharge letter.
type Letter struct {
	Facility  domain.Profile
	Admission domain.Admission
	File      domain.DischargeFile
	MRN       string
	StayDays  int
	BedName   string
}

// DischargeLetter is GET /inpatient/admissions/{id}/discharge-letter.
func (s *Service) DischargeLetter(ctx context.Context, a authctx.Principal, id string) (Letter, error) {
	if err := s.admGate(ctx, a, letterRoles); err != nil {
		return Letter{}, err
	}
	adm, err := s.load(ctx, a, id)
	if err != nil {
		return Letter{}, err
	}
	f, err := s.adm.Discharge(ctx, a.FacilityID, id)
	if err != nil {
		return Letter{}, err
	}
	if f.Signed == nil {
		return Letter{}, domain.ErrDischargeNotSigned
	}
	prof, err := s.facilities.Profile(ctx, a.FacilityID)
	if err != nil {
		return Letter{}, fmt.Errorf("facility profile: %w", err)
	}
	l := Letter{Facility: prof, Admission: adm, File: f, BedName: adm.BedName}
	if adm.PatientID != "" && s.patients != nil {
		if snap, err := s.patients.Snapshot(ctx, a.FacilityID, a.UserID, a.Role, adm.PatientID); err == nil {
			l.MRN = snap.MRN
		}
	}
	end := s.now()
	if adm.DischargedAt != nil {
		end = *adm.DischargedAt
	}
	l.StayDays = domain.StayDay(adm.AdmittedAt, end, s.loc)
	return l, s.recAdm(ctx, a, "inpatient.discharge_letter", adm, nil)
}

// ServicePrices is GET /inpatient/service-prices.
func (s *Service) ServicePrices(ctx context.Context, a authctx.Principal) ([]domain.ServicePrice, error) {
	if err := s.gate(ctx, a, priceRoles); err != nil {
		return nil, err
	}
	return domain.ServicePrices, nil
}

func actorOf(a authctx.Principal) domain.Actor {
	return domain.Actor{UserID: a.UserID, FacilityID: a.FacilityID, Role: a.Role}
}

// ChargeInput is POST /inpatient/admissions/{id}/charges.
type ChargeInput struct {
	Label  string
	Amount int64
	Qty    int
	Kind   string
	Date   string
}

// Charged is the bill and the line a charge added.
type Charged struct {
	Bill domain.BillInfo
	Line domain.BillLine
	SEP  string
}

func (s *Service) billingGate() error {
	if s.billing == nil {
		return errors.New("billing is not configured")
	}
	return nil
}

// Charge is POST /inpatient/admissions/{id}/charges.
func (s *Service) Charge(ctx context.Context, a authctx.Principal, id string, in ChargeInput) (Charged, error) {
	if err := s.admGate(ctx, a, chargeRoles); err != nil {
		return Charged{}, err
	}
	if err := s.billingGate(); err != nil {
		return Charged{}, err
	}
	adm, err := s.load(ctx, a, id)
	if err != nil {
		return Charged{}, err
	}
	in.Label = strings.TrimSpace(in.Label)
	if in.Qty == 0 {
		in.Qty = 1
	}
	if in.Kind == "" {
		in.Kind = "other"
	}
	if in.Date == "" {
		in.Date = s.today()
	}
	f := map[string]string{}
	if n := len([]rune(in.Label)); n < 2 || n > 100 {
		f["label"] = "2-100 karakter"
	}
	if in.Amount <= 0 {
		f["amount"] = "harus bilangan bulat di atas 0"
	}
	if in.Qty < 1 || in.Qty > 99 {
		f["qty"] = "harus 1-99"
	}
	switch in.Kind {
	case "consultation", "medicine", "lab", "other":
	default:
		f["kind"] = "tidak dikenal"
	}
	if _, err := time.Parse("2006-01-02", in.Date); err != nil {
		f["date"] = "format YYYY-MM-DD"
	}
	if in.Amount > 0 && in.Qty >= 1 && in.Amount*int64(in.Qty) > 100_000_000 {
		f["amount"] = "total baris melebihi batas"
	}
	if len(f) > 0 {
		return Charged{}, &domain.ValidationError{Fields: f}
	}
	label := in.Label
	if in.Qty > 1 {
		label = fmt.Sprintf("%s × %d", in.Label, in.Qty)
	}
	bill, _, err := s.billing.Charge(ctx, actorOf(a), adm, []domain.ChargeLine{{Kind: in.Kind, Label: label, Amount: in.Amount * int64(in.Qty), Ref: adm.Number, Date: in.Date}})
	if err != nil {
		return Charged{}, err
	}
	if len(bill.Lines) == 0 {
		return Charged{}, errors.New("charge added no line")
	}
	return Charged{Bill: bill, Line: bill.Lines[len(bill.Lines)-1], SEP: adm.SEP}, nil
}

// RoomDays is the result of the catch-up.
type RoomDays struct {
	Added       int
	ChargedDays int
	Bill        domain.BillInfo
}

func (s *Service) stayEnd(adm domain.Admission) time.Time {
	if adm.DischargedAt != nil {
		return *adm.DischargedAt
	}
	return s.now()
}

func (s *Service) stayDate(adm domain.Admission, day int) string {
	a := adm.AdmittedAt.In(s.loc)
	return time.Date(a.Year(), a.Month(), a.Day()+day-1, 0, 0, 0, 0, s.loc).Format("2006-01-02")
}

func (s *Service) visiteLines(ctx context.Context, facilityID string, adm domain.Admission) ([]domain.ChargeLine, error) {
	chart, err := s.adm.Chart(ctx, facilityID, adm.ID)
	if err != nil {
		return nil, err
	}
	var out []domain.ChargeLine
	for _, r := range chart.Rounds {
		if r.Status == "signed" {
			out = append(out, domain.ChargeLine{Kind: "consultation", Label: "Doctor round (visite), " + r.Date, Amount: domain.PriceOf(domain.PriceDoctorRound), Ref: adm.Number, Date: r.Date, SourceID: "visite:" + adm.ID + ":" + r.Date})
		}
	}
	return out, nil
}

// ChargeRoomDays is POST /inpatient/admissions/{id}/charges/room-days. It is safe to repeat: each line is added once per source.
func (s *Service) ChargeRoomDays(ctx context.Context, a authctx.Principal, id string) (RoomDays, error) {
	if err := s.admGate(ctx, a, roomDayRoles); err != nil {
		return RoomDays{}, err
	}
	if err := s.billingGate(); err != nil {
		return RoomDays{}, err
	}
	adm, err := s.load(ctx, a, id)
	if err != nil {
		return RoomDays{}, err
	}
	stay := domain.StayDay(adm.AdmittedAt, s.stayEnd(adm), s.loc)
	var lines []domain.ChargeLine
	for n := adm.ChargedDays + 1; n <= stay; n++ {
		lines = append(lines, domain.ChargeLine{Kind: "other", Label: fmt.Sprintf("Room and nursing care, day %d", n), Amount: domain.PriceOf(domain.PriceRoomDay),
			Ref: adm.Number, Date: s.stayDate(adm, n), SourceID: fmt.Sprintf("room-day:%s:%d", adm.ID, n)})
	}
	out := RoomDays{ChargedDays: max(adm.ChargedDays, stay)}
	if len(lines) > 0 {
		bill, added, err := s.billing.Charge(ctx, actorOf(a), adm, lines)
		if err != nil {
			return RoomDays{}, err
		}
		out.Added, out.Bill = added, bill
	}
	visites, err := s.visiteLines(ctx, a.FacilityID, adm)
	if err != nil {
		return RoomDays{}, err
	}
	if len(visites) > 0 {
		bill, _, err := s.billing.Charge(ctx, actorOf(a), adm, visites)
		if err != nil {
			return RoomDays{}, err
		}
		out.Bill = bill
	}
	if out.Bill.ID == "" {
		if b, ok, err := s.billing.Bill(ctx, a.FacilityID, adm.ID); err == nil && ok {
			out.Bill = b
		}
	}
	if err := s.adm.SetChargedDays(ctx, a.FacilityID, id, out.ChargedDays); err != nil {
		return RoomDays{}, err
	}
	return out, nil
}

// chargeVisite adds the doctor's round of the day to the stay's bill after a signature. Billing trouble does not undo the
// signed round: the room-days catch-up adds any visite that is missing.
func (s *Service) chargeVisite(ctx context.Context, a authctx.Principal, adm domain.Admission, date string) {
	if s.billing == nil {
		return
	}
	line := domain.ChargeLine{Kind: "consultation", Label: "Doctor round (visite), " + date, Amount: domain.PriceOf(domain.PriceDoctorRound), Ref: adm.Number, Date: date, SourceID: "visite:" + adm.ID + ":" + date}
	if _, _, err := s.billing.Charge(ctx, actorOf(a), adm, []domain.ChargeLine{line}); err != nil && !errors.Is(err, domain.ErrBillClosed) {
		slog.Error("charge doctor round", "admission_id", adm.ID, "error", err)
	}
}

// DayRow is one line of the by-day view.
type DayRow struct {
	Date                                       string
	Room, Doctor, Medicines, Tests, Other, Sum int64
}

// BillView is GET /inpatient/admissions/{id}/bill.
type BillView struct {
	Admission domain.Admission
	Bill      *domain.BillInfo
	ByDay     []DayRow
	Total     int64
	Covered   int64
	ToPay     int64
	IsBPJS    bool
	Package   *int64
	LeftInPkg *int64
	Checks    []domain.ChecklistItem
}

// ByDay groups bill lines by date: labels starting with "Room" are room and care, then by kind. Lines without a date count on fallback.
func ByDay(lines []domain.BillLine, fallback string) []DayRow {
	rows := map[string]*DayRow{}
	for _, l := range lines {
		d := l.Date
		if d == "" {
			d = fallback
		}
		r := rows[d]
		if r == nil {
			r = &DayRow{Date: d}
			rows[d] = r
		}
		switch {
		case strings.HasPrefix(l.Label, "Room"):
			r.Room += l.Amount
		case l.Kind == "consultation":
			r.Doctor += l.Amount
		case l.Kind == "medicine":
			r.Medicines += l.Amount
		case l.Kind == "lab":
			r.Tests += l.Amount
		default:
			r.Other += l.Amount
		}
		r.Sum += l.Amount
	}
	out := make([]DayRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out
}

// Bill is GET /inpatient/admissions/{id}/bill.
func (s *Service) Bill(ctx context.Context, a authctx.Principal, id string) (BillView, error) {
	if err := s.admGate(ctx, a, billReadRoles); err != nil {
		return BillView{}, err
	}
	if err := s.billingGate(); err != nil {
		return BillView{}, err
	}
	adm, err := s.load(ctx, a, id)
	if err != nil {
		return BillView{}, err
	}
	v := BillView{Admission: adm, ByDay: []DayRow{}}
	b, ok, err := s.billing.Bill(ctx, a.FacilityID, id)
	if err != nil {
		return BillView{}, err
	}
	if ok {
		v.Bill = &b
		v.ByDay = ByDay(b.Lines, adm.AdmittedAt.In(s.loc).Format("2006-01-02"))
		v.Total, v.Covered, v.IsBPJS = b.Total, b.Covered, b.BPJS
		if b.Status != "paid" {
			v.ToPay = b.Payable
		}
	}
	if v.IsBPJS {
		v.Package = adm.BPJSPackage
		if adm.BPJSPackage != nil {
			left := *adm.BPJSPackage - v.Total
			v.LeftInPkg = &left
		}
		check := domain.ChecklistItem{Label: "SEP letter", Done: adm.SEP != "", Note: "Enter the SEP number below."}
		if check.Done {
			check.Note = "SEP number entered."
		}
		v.Checks = []domain.ChecklistItem{check}
	}
	return v, s.recAdm(ctx, a, "inpatient.bill_read", adm, nil)
}
