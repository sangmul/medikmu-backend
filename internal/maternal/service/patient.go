package service

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/maternal/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

func patientCaller(a authctx.Principal) bool { return a.UserID != "" && !a.HasFacility() }

func (s *Service) member(ctx context.Context, a authctx.Principal, memberID string) (domain.Member, error) {
	if !patientCaller(a) || s.members == nil {
		return domain.Member{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(memberID) {
		return domain.Member{}, domain.ErrFamilyMemberNotFound
	}
	m, err := s.members.Member(ctx, a.UserID, memberID)
	if err != nil {
		return domain.Member{}, err
	}
	if m.Sex != "F" {
		return domain.Member{}, domain.ErrMemberSexNotFemale
	}
	return m, nil
}

// pregnancies reads the member's pregnancies of every active link, audited per facility (fail-closed).
func (s *Service) pregnancies(ctx context.Context, a authctx.Principal, m domain.Member) ([]domain.Pregnancy, error) {
	var out []domain.Pregnancy
	for _, l := range m.Links {
		list, err := s.store.ListPregnancies(ctx, l.FacilityID, l.PatientID)
		if err != nil {
			return nil, err
		}
		if err := s.record(ctx, l.FacilityID, a.UserID, "patient", "kia.view", "", l.PatientID, nil); err != nil {
			return nil, err
		}
		out = append(out, list...)
	}
	return out, nil
}

// pick chooses the pregnancy to show: the one asked for (it must be among the member's), else by choose.
func pick(list []domain.Pregnancy, id string, ok func(domain.Pregnancy) bool, better func(x, y domain.Pregnancy) bool) *domain.Pregnancy {
	var best *domain.Pregnancy
	for i := range list {
		p := &list[i]
		if id != "" {
			if p.ID == id {
				return p
			}
			continue
		}
		if ok(*p) && (best == nil || better(*p, *best)) {
			best = p
		}
	}
	return best
}

func newerUpdate(x, y domain.Pregnancy) bool { return x.UpdatedAt.After(y.UpdatedAt) }
func newerBirth(x, y domain.Pregnancy) bool  { return x.Outcome.Date > y.Outcome.Date }

// Tone of a badge in the patient app.
const (
	toneGreen   = "green"
	toneAmber   = "amber"
	toneRed     = "red"
	toneNeutral = "neutral"
)

func tone(level string) string {
	switch level {
	case domain.LevelStop:
		return toneRed
	case domain.LevelWarn:
		return toneAmber
	}
	return toneGreen
}

// Finding is one reading of a visit in plain language.
type Finding struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Value string `json:"value"`
	Badge string `json:"badge"`
	Tone  string `json:"tone"`
}

// CheckView is a structured check with where it stands.
type CheckView struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Badge  string `json:"badge"`
	Tone   string `json:"tone"`
}

// PatientAlert is a plain-language line for the mother. It never says "refer": it tells her whom to contact.
type PatientAlert struct {
	Level string `json:"level"`
	Text  string `json:"text"`
}

// StepView is one of the six antenatal visits.
type StepView struct {
	Number int    `json:"number"`
	State  string `json:"state"`
}

// ProgressView counts visits in a trimester.
type ProgressView struct {
	Trimester int `json:"trimester"`
	Done      int `json:"done"`
	Required  int `json:"required"`
}

// LastVisitView is the newest antenatal visit.
type LastVisitView struct {
	ID           string    `json:"id"`
	Number       int       `json:"number"`
	Date         string    `json:"date"`
	Weeks        int       `json:"weeks"`
	FacilityName string    `json:"facility_name"`
	Findings     []Finding `json:"findings"`
}

// WeightPoint is the weight at a week.
type WeightPoint struct {
	Week int     `json:"week"`
	Kg   float64 `json:"kg"`
}

// GainRange is the recommended total gain.
type GainRange struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

// BodyView is the "body and baby" screen.
type BodyView struct {
	BeforeKg      *float64      `json:"before_kg"`
	BMI           *float64      `json:"bmi"`
	BMILabel      *string       `json:"bmi_label"`
	RecommendedKg *GainRange    `json:"recommended_gain_kg"`
	LatestKg      *float64      `json:"latest_kg"`
	GainedKg      *float64      `json:"gained_kg"`
	Weights       []WeightPoint `json:"weights"`
	Tiles         []Finding     `json:"tiles"`
}

// NextVisit is the suggested next antenatal visit.
type NextVisit struct {
	Number int    `json:"number"`
	Date   string `json:"date"`
	Label  string `json:"label"`
}

// PregnancyView is GET /kia/antenatal.
type PregnancyView struct {
	ID            string         `json:"id"`
	MemberID      string         `json:"family_member_id"`
	Status        string         `json:"status"`
	LMP           string         `json:"lmp"`
	DueDate       string         `json:"due_date"`
	Week          int            `json:"week"`
	DaysToDue     int            `json:"days_to_due"`
	Trimester     int            `json:"trimester"`
	TrimesterFill []float64      `json:"trimester_fill"`
	Gravida       int            `json:"gravida"`
	Para          int            `json:"para"`
	Risks         []string       `json:"risks"`
	FacilityName  string         `json:"facility_name"`
	VisitsTotal   int            `json:"visits_total"`
	VisitsDone    int            `json:"visits_done"`
	Steps         []StepView     `json:"steps"`
	Progress      []ProgressView `json:"progress"`
	LastVisit     *LastVisitView `json:"last_visit"`
	Checks        []CheckView    `json:"checks"`
	Body          BodyView       `json:"body"`
	NextVisit     *NextVisit     `json:"next_visit"`
	Alerts        []PatientAlert `json:"alerts"`
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }
func ptr[T any](v T) *T        { return &v }

type checkDef struct {
	key, title, detail string
	from, to           int // weeks; to < 0: no window
}

var checkDefs = []checkDef{
	{"blood_tests", "Blood tests", "Hemoglobin, blood group, urine protein", 0, 13},
	{"triple_elimination", "Triple elimination", "HIV, syphilis, hepatitis B", 0, 13},
	{"usg_t1", "Ultrasound, trimester 1", "By the doctor, up to week 13", 0, 13},
	{"td", "Tetanus (TD)", "Protects you and the baby", 0, -1},
	{"glucose", "Sugar test (diabetes)", "Weeks 24 to 28", 24, 28},
	{"usg_t3", "Ultrasound, trimester 3", "By the doctor, weeks 32 to 36", 32, 36},
}

// targetWeeks are the weeks the six antenatal visits are planned for.
var targetWeeks = [...]int{8, 12, 20, 28, 32, 36}

func checksView(visits []domain.Visit, week int) []CheckView {
	got := map[string]domain.Check{}
	for _, v := range visits {
		for _, c := range v.Checks {
			got[c.Key] = c
		}
		if v.Td {
			if _, ok := got["td"]; !ok {
				got["td"] = domain.Check{Key: "td", Status: "done"}
			}
		}
	}
	out := make([]CheckView, 0, len(checkDefs))
	for _, d := range checkDefs {
		cv := CheckView{Key: d.key, Title: d.title, Detail: d.detail}
		switch c, ok := got[d.key]; {
		case ok && c.Status == "abnormal":
			cv.Badge, cv.Tone = orDefault(c.Value, "Needs follow-up"), toneAmber
		case ok:
			cv.Badge, cv.Tone = orDefault(c.Value, "Done"), toneGreen
		case d.to < 0:
			cv.Badge, cv.Tone = "Not recorded", toneNeutral
		case week < d.from:
			cv.Badge, cv.Tone = "Later", toneNeutral
		case week <= d.to:
			cv.Badge, cv.Tone = "Due now", toneAmber
		default:
			cv.Badge, cv.Tone = "Not recorded", toneAmber
		}
		out = append(out, cv)
	}
	return out
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func bpFinding(sys, dia int) Finding {
	lv := domain.BPLevel(sys, dia)
	badge := map[string]string{"": "Normal", domain.LevelWarn: "Higher than usual", domain.LevelStop: "Much higher than usual"}[lv]
	return Finding{Key: "bp", Label: "Blood pressure", Value: fmt.Sprintf("%d/%d mmHg", sys, dia), Badge: badge, Tone: tone(lv)}
}

func lilaFinding(cm float64) Finding {
	f := Finding{Key: "lila", Label: "Arm size (LiLA)", Value: fmt.Sprintf("%g cm", cm), Badge: "Above 23.5", Tone: toneGreen}
	if cm < 23.5 {
		f.Badge, f.Tone = "Below 23.5", toneAmber
	}
	return f
}

func findings(v domain.Visit, beforeKg *float64) []Finding {
	out := []Finding{}
	if v.BPSys != nil && v.BPDia != nil {
		out = append(out, bpFinding(*v.BPSys, *v.BPDia))
	}
	if v.WeightKg != nil {
		f := Finding{Key: "weight", Label: "Weight", Value: fmt.Sprintf("%g kg", *v.WeightKg), Badge: "Recorded", Tone: toneNeutral}
		if beforeKg != nil {
			g := round1(*v.WeightKg - *beforeKg)
			f.Badge, f.Tone = fmt.Sprintf("%+.1f kg", g), toneGreen
		}
		out = append(out, f)
	}
	if v.LilaCm != nil {
		out = append(out, lilaFinding(*v.LilaCm))
	}
	if v.FundalCm != nil {
		f := Finding{Key: "fundal", Label: "Womb height", Value: fmt.Sprintf("%g cm", *v.FundalCm), Badge: "As expected", Tone: toneGreen}
		if v.Weeks >= 20 && math.Abs(*v.FundalCm-float64(v.Weeks)) > 2 {
			f.Badge, f.Tone = "Different from expected", toneAmber
		}
		out = append(out, f)
	}
	if v.FHR != nil {
		f := Finding{Key: "fhr", Label: "Baby heartbeat", Value: fmt.Sprintf("%d /min", *v.FHR), Badge: "Heard", Tone: toneGreen}
		if domain.FHRLevel(*v.FHR, v.Weeks) != "" {
			f.Badge, f.Tone = "Outside the usual range", toneRed
		}
		out = append(out, f)
	}
	if v.Hb != nil {
		lv := domain.HbLevel(*v.Hb)
		badge := map[string]string{"": "Normal", domain.LevelWarn: "Low", domain.LevelStop: "Very low"}[lv]
		out = append(out, Finding{Key: "hb", Label: "Blood count (Hb)", Value: fmt.Sprintf("%g g/dL", *v.Hb), Badge: badge, Tone: tone(lv)})
	}
	return out
}

// patientAlerts are plain-language lines about the latest visit. They tell the mother whom to contact, never "refer".
func patientAlerts(v domain.Visit) []PatientAlert {
	out := []PatientAlert{}
	if v.BPSys != nil && v.BPDia != nil {
		switch domain.BPLevel(*v.BPSys, *v.BPDia) {
		case domain.LevelStop:
			out = append(out, PatientAlert{domain.LevelStop, "Your blood pressure was much higher than usual at your last visit. Please contact your midwife or clinic today."})
		case domain.LevelWarn:
			out = append(out, PatientAlert{domain.LevelWarn, "Your blood pressure was higher than usual at your last visit. Your midwife will check it again."})
		}
	}
	if v.Hb != nil {
		switch domain.HbLevel(*v.Hb) {
		case domain.LevelStop:
			out = append(out, PatientAlert{domain.LevelStop, "Your blood count was very low at your last visit. Please contact your midwife or clinic today."})
		case domain.LevelWarn:
			out = append(out, PatientAlert{domain.LevelWarn, "Your blood count was a little low. Take your iron tablets and ask your midwife at the next visit."})
		}
	}
	if v.FHR != nil && domain.FHRLevel(*v.FHR, v.Weeks) != "" {
		out = append(out, PatientAlert{domain.LevelStop, "Your baby's heartbeat was outside the usual range at your last visit. Please contact your midwife or clinic today."})
	}
	return out
}

func trimesterFill(week int) []float64 {
	out := make([]float64, 3)
	for i, start := range []int{0, 14, 28} {
		out[i] = math.Round(math.Min(1, math.Max(0, float64(week-start+1)/14))*100) / 100
	}
	return out
}

func buildPregnancyView(p domain.Pregnancy, memberID string, visits []domain.Visit, today string) PregnancyView {
	week := domain.WeeksOn(p.LMP, today)
	due := domain.DueDate(p.LMP)
	done := len(visits)
	v := PregnancyView{ID: p.ID, MemberID: memberID, Status: p.Status, LMP: p.LMP, DueDate: due, Week: week, DaysToDue: domain.DaysBetween(today, due), Trimester: domain.Trimester(week),
		TrimesterFill: trimesterFill(week), Gravida: p.Gravida, Para: p.Para, Risks: p.Risks, FacilityName: p.FacilityName, VisitsTotal: domain.VisitsTotal, VisitsDone: done,
		Steps: make([]StepView, domain.VisitsTotal), Progress: []ProgressView{}, Checks: checksView(visits, week), Alerts: []PatientAlert{}}
	for i := range v.Steps {
		st := "upcoming"
		switch {
		case i < done:
			st = "done"
		case i == done:
			st = "current"
		}
		v.Steps[i] = StepView{Number: i + 1, State: st}
	}
	for _, pr := range domain.ProgressOf(visits) {
		v.Progress = append(v.Progress, ProgressView{pr.Trimester, pr.Done, pr.Required})
	}
	if done > 0 {
		last := visits[done-1]
		v.LastVisit = &LastVisitView{ID: last.ID, Number: done, Date: last.Date, Weeks: last.Weeks, FacilityName: last.FacilityName, Findings: findings(last, p.PreWeightKg)}
		v.Alerts = patientAlerts(last)
	}
	if done < domain.VisitsTotal {
		d := domain.AddDays(p.LMP, 7*targetWeeks[done])
		if d < today {
			d = today
		}
		v.NextVisit = &NextVisit{Number: done + 1, Date: d, Label: fmt.Sprintf("Visit %d", done+1)}
	}
	b := BodyView{Weights: []WeightPoint{}, Tiles: []Finding{}, BeforeKg: p.PreWeightKg}
	if p.PreWeightKg != nil && p.HeightCm != nil {
		bmi := domain.BMI(*p.PreWeightKg, *p.HeightCm)
		lo, hi := domain.RecommendedGain(bmi)
		b.BMI, b.BMILabel, b.RecommendedKg = &bmi, ptr(domain.BMILabel(bmi)), &GainRange{lo, hi}
	}
	for _, vis := range visits {
		if vis.WeightKg != nil {
			b.Weights = append(b.Weights, WeightPoint{vis.Weeks, *vis.WeightKg})
			b.LatestKg = vis.WeightKg
		}
		if vis.BPSys != nil && vis.BPDia != nil {
			lv := domain.BPLevel(*vis.BPSys, *vis.BPDia)
			badge := map[string]string{"": "Below 140/90", domain.LevelWarn: "140/90 or more", domain.LevelStop: "160/110 or more"}[lv]
			b.Tiles = replaceTile(b.Tiles, Finding{Key: "bp", Label: "Blood pressure", Value: fmt.Sprintf("%d/%d", *vis.BPSys, *vis.BPDia), Badge: badge, Tone: tone(lv)})
		}
		if vis.LilaCm != nil {
			t := lilaFinding(*vis.LilaCm)
			t.Badge = map[string]string{toneGreen: "Not at risk", toneAmber: "Below 23.5 cm"}[t.Tone]
			b.Tiles = replaceTile(b.Tiles, t)
		}
	}
	if b.LatestKg != nil && p.PreWeightKg != nil {
		b.GainedKg = ptr(round1(*b.LatestKg - *p.PreWeightKg))
	}
	v.Body = b
	return v
}

func replaceTile(tiles []Finding, t Finding) []Finding {
	for i := range tiles {
		if tiles[i].Key == t.Key {
			tiles[i] = t
			return tiles
		}
	}
	return append(tiles, t)
}

// Antenatal is GET /kia/antenatal: the member's active pregnancy, or nil.
func (s *Service) Antenatal(ctx context.Context, a authctx.Principal, memberID string) (*PregnancyView, error) {
	m, err := s.member(ctx, a, memberID)
	if err != nil {
		return nil, err
	}
	list, err := s.pregnancies(ctx, a, m)
	if err != nil {
		return nil, err
	}
	p := pick(list, "", func(p domain.Pregnancy) bool { return p.Status == domain.StatusActive }, newerUpdate)
	if p == nil {
		return nil, nil
	}
	visits, err := s.store.ListVisits(ctx, p.FacilityID, p.ID)
	if err != nil {
		return nil, err
	}
	v := buildPregnancyView(*p, m.ID, visits, s.Today())
	return &v, nil
}

// PatientVisit is one antenatal visit as the mother sees it: the staff-only note is never part of it.
type PatientVisit struct {
	ID             string   `json:"id"`
	Number         int      `json:"number"`
	Date           string   `json:"date"`
	Weeks          int      `json:"weeks"`
	WeightKg       *float64 `json:"weight_kg"`
	BPSys          *int     `json:"bp_sys"`
	BPDia          *int     `json:"bp_dia"`
	LilaCm         *float64 `json:"lila_cm"`
	FundalCm       *float64 `json:"fundal_cm"`
	FHR            *int     `json:"fhr"`
	Hb             *float64 `json:"hb"`
	Td             bool     `json:"td"`
	NoteForPatient *string  `json:"note_for_patient"`
	FacilityName   string   `json:"facility_name"`
	By             string   `json:"by"`
}

// AntenatalVisits is GET /kia/antenatal/visits for the active pregnancy, or the one asked for.
func (s *Service) AntenatalVisits(ctx context.Context, a authctx.Principal, memberID, pregnancyID string) ([]PatientVisit, error) {
	m, err := s.member(ctx, a, memberID)
	if err != nil {
		return nil, err
	}
	if pregnancyID != "" && !uuidRe.MatchString(pregnancyID) {
		return []PatientVisit{}, nil
	}
	list, err := s.pregnancies(ctx, a, m)
	if err != nil {
		return nil, err
	}
	p := pick(list, pregnancyID, func(p domain.Pregnancy) bool { return p.Status == domain.StatusActive }, newerUpdate)
	if p == nil {
		return []PatientVisit{}, nil
	}
	visits, err := s.store.ListVisits(ctx, p.FacilityID, p.ID)
	if err != nil {
		return nil, err
	}
	out := make([]PatientVisit, len(visits))
	for i, v := range visits {
		pv := PatientVisit{ID: v.ID, Number: i + 1, Date: v.Date, Weeks: v.Weeks, WeightKg: v.WeightKg, BPSys: v.BPSys, BPDia: v.BPDia, LilaCm: v.LilaCm, FundalCm: v.FundalCm,
			FHR: v.FHR, Hb: v.Hb, Td: v.Td, FacilityName: v.FacilityName, By: v.By}
		if v.SharedNote != "" {
			pv.NoteForPatient = ptr(v.SharedNote)
		}
		out[i] = pv
	}
	return out, nil
}

// WindowView is one KF or KN visit window.
type WindowView struct {
	Code    string   `json:"code"`
	Label   string   `json:"label"`
	FromDay int      `json:"from_day"`
	ToDay   int      `json:"to_day"`
	State   string   `json:"state"`
	Badge   string   `json:"badge"`
	VisitID *string  `json:"visit_id,omitempty"`
	Items   []string `json:"items,omitempty"`
	Detail  string   `json:"detail,omitempty"`
}

// VitaminAView counts the two vitamin A capsules.
type VitaminAView struct {
	Given int    `json:"given"`
	Total int    `json:"total"`
	Badge string `json:"badge"`
	Tone  string `json:"tone"`
}

// FamilyPlanningView is the method chosen after birth.
type FamilyPlanningView struct {
	Method string `json:"method"`
	Badge  string `json:"badge"`
	Tone   string `json:"tone"`
}

// PostnatalView is GET /kia/postnatal.
type PostnatalView struct {
	PregnancyID    *string             `json:"pregnancy_id"`
	BirthDate      *string             `json:"birth_date"`
	Day            *int                `json:"day"`
	KF             []WindowView        `json:"kf"`
	VitaminA       *VitaminAView       `json:"vitamin_a"`
	FamilyPlanning *FamilyPlanningView `json:"family_planning"`
}

var kfItems = map[string][]string{
	"KF1": {"Blood pressure, temperature, pulse, breathing", "Bleeding and lochia", "Womb contraction and height", "Breastfeeding"},
	"KF2": {"Blood pressure, temperature, pulse, breathing", "Bleeding and lochia", "Birth canal, signs of infection", "Womb contraction and height", "Breasts and exclusive breastfeeding"},
	"KF3": {"Blood pressure, temperature, pulse, breathing", "Bleeding and lochia", "Womb contraction and height", "Breasts and exclusive breastfeeding", "Family planning"},
	"KF4": {"Blood pressure, temperature, pulse, breathing", "Bleeding and lochia", "Family planning", "How you are feeling"},
}

func windowBadge(state string, day int, visitDay int) string {
	switch state {
	case domain.StateDone:
		return fmt.Sprintf("Done - day %d", visitDay)
	case domain.StateDue:
		return "Due now"
	case domain.StateMissed:
		return "Missed"
	}
	return "Later"
}

// Postnatal is GET /kia/postnatal: the KF visits of the member's latest delivered pregnancy.
func (s *Service) Postnatal(ctx context.Context, a authctx.Principal, memberID string) (PostnatalView, error) {
	empty := PostnatalView{KF: []WindowView{}}
	m, err := s.member(ctx, a, memberID)
	if err != nil {
		return empty, err
	}
	list, err := s.pregnancies(ctx, a, m)
	if err != nil {
		return empty, err
	}
	p := pick(list, "", func(p domain.Pregnancy) bool { return p.Status == domain.StatusDelivered && p.Outcome != nil }, newerBirth)
	if p == nil {
		return empty, nil
	}
	visits, err := s.store.ListPostnatal(ctx, p.FacilityID, p.ID)
	if err != nil {
		return empty, err
	}
	day := domain.DaysBetween(p.Outcome.Date, s.Today())
	out := PostnatalView{PregnancyID: ptr(p.ID), BirthDate: ptr(p.Outcome.Date), Day: ptr(day), KF: make([]WindowView, 0, len(domain.KFWindows))}
	for _, w := range domain.KFWindows {
		var found *domain.Postnatal
		for i := range visits {
			if visits[i].Window == w.Code {
				found = &visits[i]
				break
			}
		}
		state := domain.WindowState(w, found != nil, day)
		wv := WindowView{Code: w.Code, Label: w.Label, FromDay: w.From, ToDay: w.To, State: state}
		visitDay := 0
		if found != nil {
			visitDay = domain.DaysBetween(p.Outcome.Date, found.Date)
			wv.VisitID = ptr(found.ID)
		}
		wv.Badge = windowBadge(state, day, visitDay)
		if state == domain.StateDue {
			wv.Items = kfItems[w.Code]
		}
		out.KF = append(out.KF, wv)
	}
	given := 0
	for _, v := range visits {
		if v.VitaminA {
			given++
		}
		if v.FamilyPlanning != "" {
			out.FamilyPlanning = &FamilyPlanningView{Method: v.FamilyPlanning, Badge: "After birth", Tone: toneGreen}
		}
	}
	given = min(given, 2)
	va := &VitaminAView{Given: given, Total: 2, Badge: fmt.Sprintf("%d of 2 given", given), Tone: toneAmber}
	if given == 2 {
		va.Tone = toneGreen
	}
	out.VitaminA = va
	return out, nil
}

// BabyView is the newborn under the mother's delivery record.
type BabyView struct {
	FamilyMemberID *string  `json:"family_member_id"`
	BirthDate      string   `json:"birth_date"`
	WeightG        *int     `json:"weight_g"`
	LengthCm       *float64 `json:"length_cm"`
	HeadCm         *float64 `json:"head_cm"`
}

// BirthCareView is one care given at birth.
type BirthCareView struct {
	Key     string  `json:"key"`
	Label   string  `json:"label"`
	Done    bool    `json:"done"`
	BatchNo *string `json:"batch_no,omitempty"`
}

// ScreeningView is a newborn screening.
type ScreeningView struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Badge  string `json:"badge"`
	Tone   string `json:"tone"`
}

// NeonatalView is GET /kia/neonatal.
type NeonatalView struct {
	PregnancyID *string         `json:"pregnancy_id"`
	Baby        *BabyView       `json:"baby"`
	Day         *int            `json:"day"`
	BirthCare   []BirthCareView `json:"birth_care"`
	KN          []WindowView    `json:"kn"`
	Screenings  []ScreeningView `json:"screenings"`
}

var (
	birthCareShort = map[string]string{"cord": "Cord care", "imd": "Early breastfeeding (IMD), 1 hour", "vitK1": "Vitamin K1 injection", "eye": "Antibiotic eye ointment", "hepB0": "Hepatitis B0"}
	knDetail       = map[string]string{"KN1": "Weight, feeding, cord, breathing", "KN2": "Weight, feeding, cord, jaundice check", "KN3": "Same checks, then the monthly weighing at Posyandu"}
	screeningDefs  = []struct{ key, title, detail string }{{"thyroid", "Thyroid screening", "After 24 hours"}, {"heart", "Heart screening", "24 to 48 hours"}}
)

func thousands(n int) string {
	s := fmt.Sprint(n)
	if len(s) <= 3 {
		return s
	}
	return s[:len(s)-3] + "," + s[len(s)-3:]
}

// Neonatal is GET /kia/neonatal: the first 28 days of the baby of the mother's latest live birth.
func (s *Service) Neonatal(ctx context.Context, a authctx.Principal, memberID string) (NeonatalView, error) {
	empty := NeonatalView{BirthCare: []BirthCareView{}, KN: []WindowView{}, Screenings: []ScreeningView{}}
	m, err := s.member(ctx, a, memberID)
	if err != nil {
		return empty, err
	}
	list, err := s.pregnancies(ctx, a, m)
	if err != nil {
		return empty, err
	}
	p := pick(list, "", func(p domain.Pregnancy) bool { return p.IsLiveBirth() }, newerBirth)
	if p == nil {
		return empty, nil
	}
	visits, err := s.store.ListNeonatal(ctx, p.FacilityID, p.ID)
	if err != nil {
		return empty, err
	}
	bc, err := s.store.GetBirthCare(ctx, p.FacilityID, p.ID)
	if err != nil {
		return empty, err
	}
	day := domain.DaysBetween(p.Outcome.Date, s.Today())
	out := NeonatalView{PregnancyID: ptr(p.ID), Day: ptr(day), Baby: &BabyView{BirthDate: p.Outcome.Date}, BirthCare: []BirthCareView{}, KN: []WindowView{}, Screenings: []ScreeningView{}}
	if bc != nil {
		out.Baby.WeightG, out.Baby.LengthCm, out.Baby.HeadCm = bc.BirthWeightG, bc.BirthLengthCm, bc.BirthHeadCm
	}
	for _, k := range domain.BirthCareKeys {
		item := BirthCareView{Key: k, Label: birthCareShort[k], Done: bc != nil && bc.Done[k]}
		if k == "hepB0" && item.Done && bc.Hepb0BatchNo != "" {
			item.BatchNo = ptr(bc.Hepb0BatchNo)
		}
		out.BirthCare = append(out.BirthCare, item)
	}
	for _, w := range domain.KNWindows {
		var found *domain.Neonatal
		for i := range visits {
			if visits[i].Window == w.Code {
				found = &visits[i]
				break
			}
		}
		state := domain.WindowState(w, found != nil, day)
		wv := WindowView{Code: w.Code, Label: w.Label, FromDay: w.From, ToDay: w.To, State: state, Detail: knDetail[w.Code]}
		switch state {
		case domain.StateDone:
			wv.Badge, wv.Detail = "Done", neonatalSummary(*found)
			wv.VisitID = ptr(found.ID)
		case domain.StateDue:
			wv.Badge = fmt.Sprintf("Day %d", day)
		case domain.StateMissed:
			wv.Badge = "Missed"
		default:
			wv.Badge = "Later"
		}
		out.KN = append(out.KN, wv)
	}
	for _, d := range screeningDefs {
		sv := ScreeningView{Key: d.key, Title: d.title, Detail: d.detail, Badge: "Later", Tone: toneNeutral}
		switch {
		case bc != nil && bc.Screenings[d.key] == "done":
			sv.Badge, sv.Tone = "Done", toneGreen
		case bc != nil && bc.Screenings[d.key] == "pending":
			sv.Badge, sv.Tone = "Pending", toneAmber
		}
		out.Screenings = append(out.Screenings, sv)
	}
	return out, nil
}

// neonatalSummary is what a KN visit found, in plain words: measurements and feeding, never the danger signs.
func neonatalSummary(v domain.Neonatal) string {
	parts := []string{}
	if v.WeightG != nil {
		parts = append(parts, thousands(*v.WeightG)+" g")
	}
	if v.LengthCm != nil {
		parts = append(parts, fmt.Sprintf("%g cm", *v.LengthCm))
	}
	if v.HeadCm != nil {
		parts = append(parts, fmt.Sprintf("head %g cm", *v.HeadCm))
	}
	parts = append(parts, strings.ToLower(v.Feeding), "cord "+strings.ToLower(strings.Fields(v.Cord)[0]))
	return strings.Join(parts, ", ")
}
