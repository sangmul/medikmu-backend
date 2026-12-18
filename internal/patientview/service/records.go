package service

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/patientview/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Allergy and Condition come from the facility's patient record, which keeps plain strings today: the detail, severity
// and date are empty until the clinic side structures them.
type Allergy struct {
	ID, Name, FacilityName string
}

// LatestVitals is the newest weight with its change since the one before, and the newest height.
type LatestVitals struct {
	MeasuredOn      string
	WeightKg        float64
	WeightDeltaKg   *float64
	WeightDeltaFrom string
	HeightCm        *float64
}

// HistoryItem is a completed visit: title, date, doctor and facility, never a diagnosis or a note.
type HistoryItem struct {
	ID           string
	Title        string
	Date         string
	DoctorName   string
	FacilityName string
	at           time.Time
}

// Document is something the patient can open.
type Document struct {
	ID          string
	Kind        string
	Title       string
	Subtitle    string
	LabResultID string
	Date        string
	at          time.Time
}

// RecordsView is GET /me/records.
type RecordsView struct {
	MemberID     string
	Allergies    []Allergy
	Conditions   []Allergy
	LatestVitals *LatestVitals
	History      []HistoryItem
	Documents    []Document
	Links        []domain.Link
}

// Records returns the records tab of a family member from every active link. A member without links gets empty lists.
func (s *Service) Records(ctx context.Context, who authctx.Principal, memberID string) (RecordsView, error) {
	m, err := s.member(ctx, who, memberID)
	if err != nil {
		return RecordsView{}, err
	}
	v := RecordsView{MemberID: m.ID, Allergies: []Allergy{}, Conditions: []Allergy{}, History: []HistoryItem{}, Documents: []Document{}, Links: m.Links}
	if v.Links == nil {
		v.Links = []domain.Link{}
	}
	seenA, seenC := map[string]bool{}, map[string]bool{}
	type weighed struct {
		at     time.Time
		weight float64
		height *float64
		link   domain.Link
	}
	var weights []weighed
	for _, l := range m.Links {
		prof, err := s.chart.Profile(ctx, l.FacilityID, l.PatientID)
		if err != nil {
			return RecordsView{}, err
		}
		for i, a := range prof.Allergies {
			if k := strings.ToLower(strings.TrimSpace(a)); k != "" && !seenA[k] {
				seenA[k] = true
				v.Allergies = append(v.Allergies, Allergy{ID: l.PatientID + "-a" + itoa(i), Name: a, FacilityName: l.FacilityName})
			}
		}
		for i, c := range prof.Conditions {
			if k := strings.ToLower(strings.TrimSpace(c)); k != "" && !seenC[k] {
				seenC[k] = true
				v.Conditions = append(v.Conditions, Allergy{ID: l.PatientID + "-c" + itoa(i), Name: c, FacilityName: l.FacilityName})
			}
		}
		sets, err := s.chart.Vitals(ctx, l.FacilityID, l.PatientID, "", "", 2)
		if err != nil {
			return RecordsView{}, err
		}
		for _, set := range sets {
			weights = append(weights, weighed{set.MeasuredAt, set.WeightKg, set.HeightCm, l})
		}
		visits, err := s.chart.Visits(ctx, l.FacilityID, l.PatientID, time.Time{}, time.Time{}, domain.HistoryOnRecordPage)
		if err != nil {
			return RecordsView{}, err
		}
		for _, vis := range visits {
			v.History = append(v.History, historyOf(vis, l))
		}
		results, err := s.labs.Results(ctx, l.FacilityID, l.PatientID, "", "", domain.DocumentsOnRecord)
		if err != nil {
			return RecordsView{}, err
		}
		for _, r := range results {
			if r.Cancelled {
				continue
			}
			at := resultAt(r)
			d := day(at, l)
			v.Documents = append(v.Documents, Document{ID: r.ID, Kind: "lab_result", Title: r.Title, Subtitle: "Hasil lab - " + dmy(d), LabResultID: r.ID, Date: d, at: at})
		}
		if err := s.read(ctx, who, l, "record.view", "record", l.PatientID); err != nil {
			return RecordsView{}, err
		}
	}
	sortedBy(weights, func(a, b weighed) bool { return a.at.After(b.at) })
	if len(weights) > 0 {
		cur := weights[0]
		lv := &LatestVitals{MeasuredOn: day(cur.at, cur.link), WeightKg: cur.weight, HeightCm: cur.height}
		if len(weights) > 1 {
			prev := weights[1]
			delta := round1(cur.weight - prev.weight)
			lv.WeightDeltaKg, lv.WeightDeltaFrom = &delta, day(prev.at, prev.link)
		}
		for _, w := range weights {
			if w.height != nil {
				lv.HeightCm = w.height
				break
			}
		}
		v.LatestVitals = lv
	}
	sortedBy(v.History, func(a, b HistoryItem) bool { return a.at.After(b.at) })
	if len(v.History) > domain.HistoryOnRecordPage {
		v.History = v.History[:domain.HistoryOnRecordPage]
	}
	sortedBy(v.Documents, func(a, b Document) bool { return a.at.After(b.at) })
	if len(v.Documents) > domain.DocumentsOnRecord {
		v.Documents = v.Documents[:domain.DocumentsOnRecord]
	}
	return v, nil
}

func historyOf(vis domain.Visit, l domain.Link) HistoryItem {
	title := vis.Reason
	if strings.TrimSpace(title) == "" {
		title = "Kunjungan"
	}
	return HistoryItem{ID: vis.ID, Title: title, Date: day(vis.StartsAt, l), DoctorName: vis.DoctorName, FacilityName: l.FacilityName, at: vis.StartsAt}
}

func resultAt(r domain.LabResult) time.Time {
	switch {
	case r.ReportedAt != nil:
		return *r.ReportedAt
	case r.CollectedAt != nil:
		return *r.CollectedAt
	}
	return time.Time{}
}

func dmy(d string) string {
	if t, err := time.Parse(time.DateOnly, d); err == nil {
		return t.Format("02/01/2006")
	}
	return d
}

func itoa(i int) string { return strconv.Itoa(i) }

func round1(v float64) float64 {
	if v < 0 {
		return -float64(int(-v*10+0.5)) / 10
	}
	return float64(int(v*10+0.5)) / 10
}

// HistoryQuery is GET /me/records/history.
type HistoryQuery struct {
	FamilyMemberID string
	From, To       string
	Limit          int
	Cursor         string
}

// HistoryPage is a page of visit history.
type HistoryPage struct {
	Items []HistoryItem
	Next  string
}

// History pages the completed visits of a family member across their facilities, newest first.
func (s *Service) History(ctx context.Context, who authctx.Principal, q HistoryQuery) (HistoryPage, error) {
	m, err := s.member(ctx, who, q.FamilyMemberID)
	if err != nil {
		return HistoryPage{}, err
	}
	fields := map[string]string{}
	limit, offset := paging(fields, q.Limit, domain.DefaultListLimit, q.Cursor)
	dateField(fields, "from", q.From)
	dateField(fields, "to", q.To)
	if err := invalid(fields); err != nil {
		return HistoryPage{}, err
	}
	var all []HistoryItem
	for _, l := range m.Links {
		from, to := bounds(q.From, q.To, location(l))
		visits, err := s.chart.Visits(ctx, l.FacilityID, l.PatientID, from, to, offset+limit+1)
		if err != nil {
			return HistoryPage{}, err
		}
		for _, vis := range visits {
			all = append(all, historyOf(vis, l))
		}
		if err := s.read(ctx, who, l, "record.view", "record", l.PatientID); err != nil {
			return HistoryPage{}, err
		}
	}
	sortedBy(all, func(a, b HistoryItem) bool { return a.at.After(b.at) })
	items, next := window(all, offset, limit)
	return HistoryPage{Items: items, Next: next}, nil
}

// bounds turns inclusive local days into instants [from, to+1 day).
func bounds(from, to string, loc *time.Location) (time.Time, time.Time) {
	var f, t time.Time
	if d, err := time.ParseInLocation(time.DateOnly, from, loc); err == nil && from != "" {
		f = d
	}
	if d, err := time.ParseInLocation(time.DateOnly, to, loc); err == nil && to != "" {
		t = d.AddDate(0, 0, 1)
	}
	return f, t
}

// --- vitals ---

// VitalPoint is one measurement. BP carries Systolic and Diastolic instead of Value.
type VitalPoint struct {
	ID           string
	Type         string
	Value        *float64
	Systolic     *int
	Diastolic    *int
	Unit         string
	MeasuredAt   time.Time
	FacilityName string
}

// VitalsQuery is GET /me/vitals.
type VitalsQuery struct {
	FamilyMemberID string
	Types          []string
	From, To       string
	Limit          int
	Cursor         string
}

// VitalsPage is a page of measurements.
type VitalsPage struct {
	Points []VitalPoint
	Next   string
}

var vitalTypes = map[string]bool{"weight": true, "height": true, "bp": true, "temperature": true, "heart_rate": true, "spo2": true}

// Vitals pages a family member's measurements across their facilities, newest first.
func (s *Service) Vitals(ctx context.Context, who authctx.Principal, q VitalsQuery) (VitalsPage, error) {
	m, err := s.member(ctx, who, q.FamilyMemberID)
	if err != nil {
		return VitalsPage{}, err
	}
	fields := map[string]string{}
	limit, offset := paging(fields, q.Limit, domain.DefaultVitalsLimit, q.Cursor)
	dateField(fields, "from", q.From)
	dateField(fields, "to", q.To)
	want := map[string]bool{}
	for _, t := range q.Types {
		if !vitalTypes[t] {
			fields["type"] = "must be weight, height, bp, temperature, heart_rate or spo2"
		}
		want[t] = true
	}
	if err := invalid(fields); err != nil {
		return VitalsPage{}, err
	}
	var all []VitalPoint
	for _, l := range m.Links {
		// A visit yields up to six points; the page needs offset+limit+1 of them at most.
		sets, err := s.chart.Vitals(ctx, l.FacilityID, l.PatientID, q.From, q.To, offset+limit+1)
		if err != nil {
			return VitalsPage{}, err
		}
		for _, set := range sets {
			for _, p := range pointsOf(set, l) {
				if len(want) == 0 || want[p.Type] {
					all = append(all, p)
				}
			}
		}
		if err := s.read(ctx, who, l, "vitals.view", "vitals", l.PatientID); err != nil {
			return VitalsPage{}, err
		}
	}
	sortedBy(all, func(a, b VitalPoint) bool { return a.MeasuredAt.After(b.MeasuredAt) })
	pts, next := window(all, offset, limit)
	return VitalsPage{Points: pts, Next: next}, nil
}

func pointsOf(set domain.VitalSet, l domain.Link) []VitalPoint {
	mk := func(typ, unit string, v *float64) VitalPoint {
		return VitalPoint{ID: set.ID + ":" + typ, Type: typ, Value: v, Unit: unit, MeasuredAt: set.MeasuredAt, FacilityName: l.FacilityName}
	}
	f := func(v float64) *float64 { return &v }
	out := []VitalPoint{mk("weight", "kg", f(set.WeightKg))}
	if set.HeightCm != nil {
		out = append(out, mk("height", "cm", set.HeightCm))
	}
	if set.BPSys != nil && set.BPDia != nil {
		p := mk("bp", "mmHg", nil)
		p.Systolic, p.Diastolic = set.BPSys, set.BPDia
		out = append(out, p)
	}
	if set.TempC != nil {
		out = append(out, mk("temperature", "°C", set.TempC))
	}
	if set.HRBpm != nil {
		out = append(out, mk("heart_rate", "bpm", f(float64(*set.HRBpm))))
	}
	if set.SpO2Pct != nil {
		out = append(out, mk("spo2", "%", f(float64(*set.SpO2Pct))))
	}
	return out
}
