package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/patientview/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

// MaxRefillNoteRunes bounds the note of a refill request.
const MaxRefillNoteRunes = 300

// RxView is a prescription with what the app shows around it.
type RxView struct {
	domain.Rx
	FamilyMemberID string
	FacilityID     string
	FacilityName   string
	Status         string
	IssuedOn       string
	ValidUntil     string
}

func (s *Service) rxView(m domain.Member, l domain.Link, rx domain.Rx) RxView {
	issued := day(rx.SignedAt, l)
	return RxView{Rx: rx, FamilyMemberID: m.ID, FacilityID: l.FacilityID, FacilityName: l.FacilityName,
		Status: PatientStatus(rx, issued, day(s.now(), l)), IssuedOn: issued, ValidUntil: validUntil(issued)}
}

// RxQuery is GET /me/prescriptions.
type RxQuery struct {
	FamilyMemberID string
	Status         string // active | all
	Limit          int
	Cursor         string
}

// RxPage is a page of prescriptions.
type RxPage struct {
	Rows []RxView
	Next string
}

// loadRx reads the member's prescriptions of every link, newest first. A facility read is audited before its data is used.
func (s *Service) loadRx(ctx context.Context, who authctx.Principal, m domain.Member, action string) ([]RxView, error) {
	var out []RxView
	if s.rx == nil {
		return out, nil
	}
	for _, l := range m.Links {
		rows, err := s.rx.Prescriptions(ctx, l.FacilityID, l.PatientID, domain.FeedCap)
		if err != nil {
			return nil, err
		}
		if action != "" { // the dose toggle is the patient's own data and is not audited per call
			if err := s.read(ctx, who, l, action, "prescription", l.PatientID); err != nil {
				return nil, err
			}
		}
		for _, rx := range rows {
			out = append(out, s.rxView(m, l, rx))
		}
	}
	sortedBy(out, func(a, b RxView) bool { return a.SignedAt.After(b.SignedAt) })
	return out, nil
}

// Prescriptions lists the prescriptions of a family member across their facilities, newest first. Drafts are never shown.
func (s *Service) Prescriptions(ctx context.Context, who authctx.Principal, q RxQuery) (RxPage, error) {
	m, err := s.member(ctx, who, q.FamilyMemberID)
	if err != nil {
		return RxPage{}, err
	}
	fields := map[string]string{}
	limit, offset := paging(fields, q.Limit, domain.DefaultListLimit, q.Cursor)
	if q.Status != "" && q.Status != "active" && q.Status != "all" {
		fields["status"] = "must be active or all"
	}
	if err := invalid(fields); err != nil {
		return RxPage{}, err
	}
	all, err := s.loadRx(ctx, who, m, "prescription.list")
	if err != nil {
		return RxPage{}, err
	}
	var rows []RxView
	for _, v := range all {
		if q.Status == "active" && v.Status != "issued" && v.Status != "ready_to_collect" {
			continue
		}
		rows = append(rows, v)
	}
	page, next := window(rows, offset, limit)
	return RxPage{Rows: page, Next: next}, nil
}

// findRx locates a prescription among the caller's members' links.
func (s *Service) findRx(ctx context.Context, who authctx.Principal, id string) (RxView, domain.Member, domain.Link, error) {
	if !patientCaller(who) {
		return RxView{}, domain.Member{}, domain.Link{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) || s.rx == nil {
		return RxView{}, domain.Member{}, domain.Link{}, domain.ErrPrescriptionNotFound
	}
	members, err := s.members.All(ctx, who.UserID)
	if err != nil {
		return RxView{}, domain.Member{}, domain.Link{}, err
	}
	for _, m := range members {
		for _, l := range m.Links {
			rows, err := s.rx.Prescriptions(ctx, l.FacilityID, l.PatientID, domain.FeedCap)
			if err != nil {
				return RxView{}, domain.Member{}, domain.Link{}, err
			}
			for _, rx := range rows {
				if rx.ID == id {
					return s.rxView(m, l, rx), m, l, nil
				}
			}
		}
	}
	return RxView{}, domain.Member{}, domain.Link{}, domain.ErrPrescriptionNotFound
}

// Prescription returns one prescription of the caller's family members (audited).
func (s *Service) Prescription(ctx context.Context, who authctx.Principal, id string) (RxView, error) {
	v, _, l, err := s.findRx(ctx, who, id)
	if err != nil {
		return RxView{}, err
	}
	if err := s.read(ctx, who, l, "prescription.view", "prescription", v.ID); err != nil {
		return RxView{}, err
	}
	return v, nil
}

// QRPayload is what the pharmacy scans: the code and the first block of the id, nothing about the patient.
func QRPayload(v RxView) string {
	short := v.ID
	if i := strings.Index(short, "-"); i > 0 {
		short = short[:i]
	}
	return "medikmu:rx:" + v.Number + ":" + short
}

// PrescriptionPDF renders the prescription for the patient. A cancelled one has no PDF (ErrPDFNotReady). Audited as an export.
func (s *Service) PrescriptionPDF(ctx context.Context, who authctx.Principal, id string) (pdf.File, error) {
	v, m, l, err := s.findRx(ctx, who, id)
	if err != nil {
		return pdf.File{}, err
	}
	if v.Status == "cancelled" {
		return pdf.File{}, domain.ErrPDFNotReady
	}
	if err := s.read(ctx, who, l, "prescription.export", "prescription", v.ID); err != nil {
		return pdf.File{}, err
	}
	doc := pdf.New("Resep "+v.Number, "patient-rx-1")
	doc.Footer = l.FacilityName
	w := doc.NewWriter()
	pdf.Header(w, pdf.Letterhead{Name: l.FacilityName}, "Resep")
	w.Pair("Nomor:", v.Number, pdf.Style{Bold: true})
	w.Pair("Nama:", m.Name, pdf.Style{})
	w.Pair("Tanggal:", dmy(v.IssuedOn), pdf.Style{})
	w.Pair("Berlaku sampai:", dmy(v.ValidUntil), pdf.Style{})
	w.Pair("Dokter:", v.DoctorName, pdf.Style{})
	if v.Pharmacy != nil {
		w.Pair("Apotek:", v.Pharmacy.Name, pdf.Style{})
	}
	w.Rule()
	rows := make([][]string, len(v.Items))
	for i, it := range v.Items {
		name := it.Name
		if it.Strength != "" {
			name += " " + it.Strength
		}
		rows[i] = []string{name, it.Dose, it.Frequency, it.Quantity, it.Instruction}
	}
	w.Table([]pdf.Col{{Title: "Obat", Width: 140}, {Title: "Dosis", Width: 70}, {Title: "Aturan pakai", Width: 100}, {Title: "Jumlah", Width: 60}, {Title: "Petunjuk", Width: 57}}, rows)
	return pdf.File{Name: pdf.FileName("resep", v.Number), Data: doc.Bytes()}, nil
}

// RefillInput is POST /me/prescriptions/{id}/refill-requests.
type RefillInput struct {
	Note           string
	PharmacyPickup bool
}

// RequestRefill asks the prescribing clinic for a refill. Not allowed for a cancelled or expired prescription, or one
// with a controlled medicine; one open request per prescription.
func (s *Service) RequestRefill(ctx context.Context, who authctx.Principal, id string, in RefillInput) (domain.Refill, error) {
	v, m, l, err := s.findRx(ctx, who, id)
	if err != nil {
		return domain.Refill{}, err
	}
	in.Note = strings.TrimSpace(in.Note)
	if utf8.RuneCountInString(in.Note) > MaxRefillNoteRunes {
		return domain.Refill{}, &domain.ValidationError{Fields: map[string]string{"note": fmt.Sprintf("must be at most %d characters", MaxRefillNoteRunes)}}
	}
	// A prescription older than its validity (collected or not) cannot be refilled: the patient needs a new visit.
	if v.Status == "cancelled" || v.Status == "expired" || day(s.now(), l) > v.ValidUntil {
		return domain.Refill{}, domain.ErrRefillNotAllowed
	}
	for _, it := range v.Items {
		if it.Controlled {
			return domain.Refill{}, domain.ErrRefillNotAllowed
		}
	}
	if s.meds == nil {
		return domain.Refill{}, domain.ErrRefillNotAllowed
	}
	// Audit first: a request that cannot be recorded is not made.
	if err := s.read(ctx, who, l, "refill.request", "prescription", v.ID); err != nil {
		return domain.Refill{}, err
	}
	return s.meds.CreateRefill(ctx, domain.Refill{PrescriptionID: v.ID, FacilityID: l.FacilityID, PatientID: l.PatientID, MemberID: m.ID, UserID: who.UserID,
		Note: in.Note, PharmacyPickup: in.PharmacyPickup})
}

// --- medicines of the day ---

// Dose is one scheduled occurrence.
type Dose struct {
	ID, ScheduleID, ItemID, Name, Instruction, Time string
	AsNeeded, Taken                                 bool
	TakenAt                                         *time.Time
	CourseDay, CourseDays                           int
}

// ActiveRx is the prescription shown above the doses.
type ActiveRx struct {
	ID, Code, Status, IssuedOn, DoctorName, PharmacyName string
}

// MedicationsView is GET /me/medications.
type MedicationsView struct {
	MemberID       string
	Date           string
	Doses          []Dose
	Taken, Total   int
	ActivePrescrip *ActiveRx
	Reminder       domain.Reminder
}

type dosePlan struct {
	rx   RxView
	item domain.RxItem
	day  int
	days int
	time string
}

// plan lists the doses of date over the member's prescriptions that are not cancelled.
func plan(rows []RxView, date time.Time) []dosePlan {
	var out []dosePlan
	for _, v := range rows {
		if v.Status == "cancelled" {
			continue
		}
		for _, it := range v.Items {
			c, ok := CourseOf(v.IssuedOn, it)
			if !ok {
				continue
			}
			d := c.Day(date)
			if d == 0 {
				continue
			}
			times := DoseTimes(PerDay(it), it.Frequency)
			if it.AsNeeded {
				times = times[:1]
			}
			for _, t := range times {
				out = append(out, dosePlan{rx: v, item: it, day: d, days: c.Days, time: t})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].time < out[j].time })
	return out
}

func instruction(it domain.RxItem, day, days int) string {
	parts := []string{strings.TrimSpace(it.Dose)}
	if it.Instruction != "" {
		parts = append(parts, it.Instruction)
	}
	text := strings.Join(nonBlank(parts), " - ")
	if !it.AsNeeded && it.DurationDays > 0 {
		text += fmt.Sprintf(" - hari ke-%d dari %d", day, days)
	}
	return text
}

func nonBlank(in []string) []string {
	var out []string
	for _, p := range in {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

// MedicationsQuery is GET /me/medications. Date is the local day (YYYY-MM-DD); empty means today in TZ (an IANA name,
// default Asia/Jakarta).
type MedicationsQuery struct {
	FamilyMemberID string
	Date           string
	TZ             string
}

// Medications returns the doses of one day of a family member's prescriptions, with the taken flags.
func (s *Service) Medications(ctx context.Context, who authctx.Principal, q MedicationsQuery) (MedicationsView, error) {
	m, err := s.member(ctx, who, q.FamilyMemberID)
	if err != nil {
		return MedicationsView{}, err
	}
	loc := time.FixedZone("WIB", 7*3600)
	if q.TZ != "" {
		if l, err := time.LoadLocation(q.TZ); err == nil {
			loc = l
		}
	}
	date := q.Date
	if date == "" {
		date = s.now().In(loc).Format(time.DateOnly)
	}
	fields := map[string]string{}
	dateField(fields, "date", date)
	if err := invalid(fields); err != nil {
		return MedicationsView{}, err
	}
	when, _ := time.Parse(time.DateOnly, date)
	view := MedicationsView{MemberID: m.ID, Date: date, Doses: []Dose{}}
	rows, err := s.loadRx(ctx, who, m, "medication.view")
	if err != nil {
		return MedicationsView{}, err
	}
	taken := map[string]domain.DoseLog{}
	if s.meds != nil {
		logs, err := s.meds.Doses(ctx, m.ID, date)
		if err != nil {
			return MedicationsView{}, err
		}
		for _, lg := range logs {
			taken[lg.ItemID+"|"+lg.Time] = lg
		}
		if view.Reminder, err = s.meds.Reminder(ctx, m.ID); err != nil {
			return MedicationsView{}, err
		}
	}
	for _, p := range plan(rows, when) {
		d := doseOf(p, date)
		if lg, ok := taken[p.item.ID+"|"+p.time]; ok {
			d.Taken, d.TakenAt = true, &lg.TakenAt
			view.Taken++
		}
		view.Doses = append(view.Doses, d)
	}
	view.Total = len(view.Doses)
	for _, v := range rows {
		if v.Status == "issued" || v.Status == "ready_to_collect" || v.Status == "collected" {
			a := ActiveRx{ID: v.ID, Code: v.Number, Status: v.Status, IssuedOn: v.IssuedOn, DoctorName: v.DoctorName}
			if v.Pharmacy != nil {
				a.PharmacyName = v.Pharmacy.Name
			}
			view.ActivePrescrip = &a
			break
		}
	}
	return view, nil
}

func doseOf(p dosePlan, date string) Dose {
	return Dose{ID: DoseID(p.item.ID, date, p.time), ScheduleID: p.item.ID, ItemID: p.item.ID, Name: p.item.Name, Instruction: instruction(p.item, p.day, p.days),
		Time: p.time, AsNeeded: p.item.AsNeeded, CourseDay: p.day, CourseDays: p.days}
}

// DoseInput is PUT /me/medications/doses/{doseId}/taken.
type DoseInput struct {
	FamilyMemberID string
	Taken          bool
	TakenAt        *time.Time
}

// SetDoseTaken sets whether a dose was taken. Idempotent. A dose of another member, or one that does not exist, is
// ErrDoseNotFound; a date outside the line's course is ErrDoseOutOfCourse. The toggle is the patient's own data and is
// not audited per call.
func (s *Service) SetDoseTaken(ctx context.Context, who authctx.Principal, doseID string, in DoseInput) (Dose, error) {
	m, err := s.member(ctx, who, in.FamilyMemberID)
	if err != nil {
		return Dose{}, err
	}
	itemID, date, clock, ok := ParseDoseID(doseID)
	if !ok || s.meds == nil {
		return Dose{}, domain.ErrDoseNotFound
	}
	now := s.now()
	at := now
	if in.TakenAt != nil {
		if in.TakenAt.After(now.Add(5 * time.Minute)) {
			return Dose{}, &domain.ValidationError{Fields: map[string]string{"taken_at": "must not be in the future"}}
		}
		at = *in.TakenAt
	}
	rows, err := s.loadRx(ctx, who, m, "")
	if err != nil {
		return Dose{}, err
	}
	var found *RxView
	var item domain.RxItem
	for i := range rows {
		if rows[i].Status == "cancelled" {
			continue
		}
		for _, it := range rows[i].Items {
			if it.ID == itemID {
				found, item = &rows[i], it
			}
		}
	}
	if found == nil {
		return Dose{}, domain.ErrDoseNotFound
	}
	when, _ := time.Parse(time.DateOnly, date)
	for _, p := range plan([]RxView{*found}, when) {
		if p.item.ID != itemID || p.time != clock {
			continue
		}
		if in.Taken {
			err = s.meds.SetTaken(ctx, who.UserID, m.ID, found.ID, domain.DoseLog{ItemID: itemID, Date: date, Time: clock, TakenAt: at})
		} else {
			err = s.meds.ClearTaken(ctx, m.ID, itemID, date, clock)
		}
		if err != nil {
			return Dose{}, err
		}
		d := doseOf(p, date)
		if in.Taken {
			d.Taken, d.TakenAt = true, &at
		}
		return d, nil
	}
	// The line exists but not on that day: out of its course, or not one of its times.
	if c, ok := CourseOf(found.IssuedOn, item); ok && c.Day(when) == 0 {
		return Dose{}, domain.ErrDoseOutOfCourse
	}
	return Dose{}, domain.ErrDoseNotFound
}

// SetReminders stores the reminder setting of a family member.
func (s *Service) SetReminders(ctx context.Context, who authctx.Principal, memberID string, enabled bool, lead int) (domain.Reminder, error) {
	m, err := s.member(ctx, who, memberID)
	if err != nil {
		return domain.Reminder{}, err
	}
	if lead < 0 || lead > 120 {
		return domain.Reminder{}, &domain.ValidationError{Fields: map[string]string{"lead_minutes": "must be between 0 and 120"}}
	}
	r := domain.Reminder{Enabled: enabled, LeadMinutes: lead}
	if s.meds == nil {
		return r, nil
	}
	if err := s.meds.SetReminder(ctx, who.UserID, m.ID, r); err != nil {
		return domain.Reminder{}, err
	}
	return r, nil
}
