package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// Trends: doctors read every metric, nurses only the vitals ones. Computed on every request from stored vitals, lab
// results (labs port) and the newest eye_exam entries; nothing is stored or cached. Audited as record.trend_read with
// the metric name only (ids, no values).

const (
	defaultTrendPoints = 24
	maxTrendPoints     = 200
	iopLimit           = 21.0
)

// WithLabSeries supplies the labs module's port (lab:<code> metrics). Without it those metrics answer an empty series.
func WithLabSeries(l domain.LabSeries) Option { return func(s *Service) { s.labs = l } }

// WithLabChart supplies the labs module's chart-summary port (recent and pending lab results). Without it the summary
// shows none and 0.
func WithLabChart(l domain.LabChart) Option { return func(s *Service) { s.labChart = l } }

// WithMedicines supplies the prescriptions module's port: the current medicines of the chart summary. Without it the
// summary shows none.
func WithMedicines(m domain.Medicines) Option { return func(s *Service) { s.medicines = m } }

// TrendQuery selects a series. From and To are facility-local days (inclusive); the default is the last 12 months.
type TrendQuery struct {
	Metric   string
	From, To string
	Limit    int
}

// Trend returns the series of one metric for the charts, oldest point first.
func (s *Service) Trend(ctx context.Context, who authctx.Principal, patientID string, q TrendQuery) (domain.Trend, error) {
	if !who.HasFacility() || !domain.CanReadTrends(who.Role) {
		return domain.Trend{}, domain.ErrForbidden
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return domain.Trend{}, err
	}
	labCode, isLab := domain.LabCode(q.Metric)
	if !domain.IsVitalsMetric(q.Metric) && q.Metric != domain.MetricIOP && !isLab {
		return domain.Trend{}, domain.ErrUnknownMetric
	}
	if !domain.CanReadTrendMetric(who.Role, q.Metric) {
		return domain.Trend{}, domain.ErrForbidden
	}
	fields := map[string]string{}
	if q.From != "" && !validDate(q.From) {
		fields["from"] = "format YYYY-MM-DD"
	}
	if q.To != "" && !validDate(q.To) {
		fields["to"] = "format YYYY-MM-DD"
	}
	limit, lerr := pageLimit(q.Limit, defaultTrendPoints, maxTrendPoints)
	if lerr != nil {
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", maxTrendPoints)
	}
	if len(fields) == 0 && q.From != "" && q.To != "" && q.From > q.To {
		fields["from"] = "must not be after to"
	}
	if len(fields) > 0 {
		return domain.Trend{}, invalid(fields)
	}
	from, to, err := s.trendRange(ctx, who, q)
	if err != nil {
		return domain.Trend{}, err
	}

	var t domain.Trend
	switch {
	case domain.IsVitalsMetric(q.Metric):
		t, err = s.vitalsTrend(ctx, who, patientID, q.Metric, from, to, limit)
	case q.Metric == domain.MetricIOP:
		t, err = s.iopTrend(ctx, who, patientID, from, to, limit)
	default:
		t, err = s.labTrend(ctx, who, patientID, labCode, from, to, limit)
	}
	if err != nil {
		return domain.Trend{}, err
	}
	t.Metric = q.Metric
	if err := s.record(ctx, who, "record.trend_read", "trend", "", patientID, map[string]any{"metric": q.Metric}); err != nil {
		return domain.Trend{}, err
	}
	return t, nil
}

// trendRange applies the default window: the 12 months up to today (facility local).
func (s *Service) trendRange(ctx context.Context, who authctx.Principal, q TrendQuery) (from, to string, err error) {
	from, to = q.From, q.To
	if to == "" {
		if to, err = s.visits.LocalDate(ctx, who.FacilityID, s.now()); err != nil {
			return "", "", fmt.Errorf("local date: %w", err)
		}
	}
	if from == "" {
		end, perr := time.Parse(dateLayout, to)
		if perr != nil {
			return "", "", fmt.Errorf("local date %q: %w", to, perr)
		}
		from = end.AddDate(-1, 0, 0).Format(dateLayout)
	}
	return from, to, nil
}

type vitalsLine struct {
	name  string
	unit  string
	value func(v domain.Vitals) *float64
}

func intF(p *int) *float64 {
	if p == nil {
		return nil
	}
	f := float64(*p)
	return &f
}

func vitalsLines(metric string) (unit string, refs []domain.Reference, lines []vitalsLine) {
	switch metric {
	case domain.MetricBP:
		return "mmHg", []domain.Reference{{Label: "140 limit", Value: 140, Series: "systolic"}, {Label: "90 limit", Value: 90, Series: "diastolic"}},
			[]vitalsLine{{"systolic", "mmHg", func(v domain.Vitals) *float64 { return intF(v.BPSys) }},
				{"diastolic", "mmHg", func(v domain.Vitals) *float64 { return intF(v.BPDia) }}}
	case domain.MetricWeight:
		return "kg", nil, []vitalsLine{{"weight", "kg", func(v domain.Vitals) *float64 { w := v.WeightKg; return &w }}}
	case domain.MetricHeight:
		return "cm", nil, []vitalsLine{{"height", "cm", func(v domain.Vitals) *float64 { return v.HeightCm }}}
	case domain.MetricTemp:
		return "°C", nil, []vitalsLine{{"temp", "°C", func(v domain.Vitals) *float64 { return v.TempC }}}
	case domain.MetricHR:
		return "bpm", nil, []vitalsLine{{"hr", "bpm", func(v domain.Vitals) *float64 { return intF(v.HRBpm) }}}
	default: // spo2
		return "%", nil, []vitalsLine{{"spo2", "%", func(v domain.Vitals) *float64 { return intF(v.SpO2Pct) }}}
	}
}

// vitalsTrend builds each line on its own: a visit without that reading adds no point to that line only (a blood
// pressure with a missing systolic still draws the diastolic).
func (s *Service) vitalsTrend(ctx context.Context, who authctx.Principal, patientID, metric, from, to string, limit int) (domain.Trend, error) {
	rows, err := s.store.PatientVitals(ctx, who.FacilityID, patientID, domain.VitalsFilter{From: from, To: to, Limit: limit})
	if err != nil {
		return domain.Trend{}, err
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	unit, refs, lines := vitalsLines(metric)
	t := domain.Trend{Unit: unit, Reference: refs}
	for _, l := range lines {
		pts := []domain.Point{}
		for i := len(rows) - 1; i >= 0; i-- { // rows are newest first
			if v := l.value(rows[i]); v != nil {
				pts = append(pts, domain.Point{Date: rows[i].Date, Value: *v})
			}
		}
		t.Series = append(t.Series, domain.Series{Name: l.name, Points: pts})
	}
	return t, nil
}

// iopTrend reads eye pressure from the eye_exam entries. The window is read with a day of slack on both sides and then
// cut by facility-local day, so the time zone cannot hide an exam of the first or last day.
func (s *Service) iopTrend(ctx context.Context, who authctx.Principal, patientID, from, to string, limit int) (domain.Trend, error) {
	start, serr := time.Parse(dateLayout, from)
	end, eerr := time.Parse(dateLayout, to)
	if serr != nil || eerr != nil {
		return domain.Trend{}, invalid(map[string]string{"from": "format YYYY-MM-DD"})
	}
	lo, hi := start.AddDate(0, 0, -1), end.AddDate(0, 0, 2)
	entries, err := s.store.ListSpecialty(ctx, who.FacilityID, patientID, domain.SpecialtyFilter{Kind: domain.KindEyeExam, From: &lo, To: &hi, Limit: domain.MaxSpecialtyList})
	if err != nil {
		return domain.Trend{}, err
	}
	type eye struct {
		IOP *float64 `json:"iop_mmhg"`
	}
	type exam struct {
		OD *eye `json:"od"`
		OS *eye `json:"os"`
	}
	od, os := []domain.Point{}, []domain.Point{}
	kept := 0
	for _, e := range entries { // newest first
		day, err := s.visits.LocalDate(ctx, who.FacilityID, e.CreatedAt)
		if err != nil {
			return domain.Trend{}, fmt.Errorf("local date: %w", err)
		}
		if day < from || day > to || kept >= limit {
			continue
		}
		var x exam
		if err := json.Unmarshal(e.Data, &x); err != nil {
			return domain.Trend{}, fmt.Errorf("decode eye exam: %w", err)
		}
		kept++
		if x.OD != nil && x.OD.IOP != nil {
			od = append(od, domain.Point{Date: day, Value: *x.OD.IOP})
		}
		if x.OS != nil && x.OS.IOP != nil {
			os = append(os, domain.Point{Date: day, Value: *x.OS.IOP})
		}
	}
	reverse(od)
	reverse(os)
	return domain.Trend{Unit: "mmHg", Reference: []domain.Reference{{Label: "Upper normal 21", Value: iopLimit}},
		Series: []domain.Series{{Name: "od", Points: od}, {Name: "os", Points: os}}}, nil
}

func reverse(p []domain.Point) {
	for i, j := 0, len(p)-1; i < j; i, j = i+1, j-1 {
		p[i], p[j] = p[j], p[i]
	}
}

// labTrend asks the labs port. Results in more than one unit cannot share an axis: that is ErrUnitMismatch, not a guess.
func (s *Service) labTrend(ctx context.Context, who authctx.Principal, patientID, code, from, to string, limit int) (domain.Trend, error) {
	known, isKnown := domain.KnownLabs[code]
	name := strings.ToUpper(code)
	t := domain.Trend{Unit: known.Unit}
	if isKnown {
		name = known.Name
		t.Reference = []domain.Reference{{Label: known.Label, Value: known.Target}}
	}
	pts := []domain.Point{}
	if s.labs != nil {
		rows, err := s.labs.LabResults(ctx, who.FacilityID, patientID, code, from, to, limit)
		if err != nil {
			return domain.Trend{}, fmt.Errorf("lab results: %w", err)
		}
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].Date < rows[j].Date })
		if len(rows) > limit {
			rows = rows[len(rows)-limit:]
		}
		for i, r := range rows {
			if i == 0 && !isKnown {
				t.Unit = r.Unit
			}
			if r.Unit != t.Unit {
				return domain.Trend{}, domain.ErrUnitMismatch
			}
			pts = append(pts, domain.Point{Date: r.Date, Value: r.Value})
		}
	}
	t.Series = []domain.Series{{Name: name, Points: pts}}
	return t, nil
}
