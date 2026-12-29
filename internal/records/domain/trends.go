package domain

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

// Trends (Phase 2 #19): chart series built from stored vitals, lab results and eye pressure. Nothing is stored or cached.

// CanReadTrends reports whether a role may read trends at all; CanReadTrendMetric narrows it per metric.
func CanReadTrends(role string) bool { return role == roleDoctor || role == roleNurse }

// Trend errors.
var (
	ErrUnknownMetric = errors.New("unknown metric")
	ErrUnitMismatch  = errors.New("lab results use different units")
)

// Metric names of the vitals series and of eye pressure; lab metrics are "lab:<analyte_code>".
const (
	MetricBP     = "bp"
	MetricWeight = "weight"
	MetricHeight = "height"
	MetricTemp   = "temp"
	MetricHR     = "hr"
	MetricSpO2   = "spo2"
	MetricIOP    = "iop"
	LabPrefix    = "lab:"
)

var labCodeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,39}$`)

// IsVitalsMetric reports whether m is one of the visit_vitals metrics.
func IsVitalsMetric(m string) bool {
	switch m {
	case MetricBP, MetricWeight, MetricHeight, MetricTemp, MetricHR, MetricSpO2:
		return true
	}
	return false
}

// LabCode returns the analyte code of a "lab:<code>" metric.
func LabCode(m string) (string, bool) {
	code, ok := strings.CutPrefix(m, LabPrefix)
	return code, ok && labCodeRe.MatchString(code)
}

// CanReadTrendMetric reports whether the role may read the metric: doctors everything, nurses vitals only.
func CanReadTrendMetric(role, metric string) bool {
	switch role {
	case roleDoctor:
		return true
	case roleNurse:
		return IsVitalsMetric(metric)
	}
	return false
}

// Point is one value of a series on a facility-local day.
type Point struct {
	Date  string
	Value float64
}

// Series is a named line of a chart, oldest point first.
type Series struct {
	Name   string
	Points []Point
}

// Reference is a threshold line of a chart ("140 limit"); Series names the line it belongs to ("" for all).
type Reference struct {
	Label  string
	Value  float64
	Series string
}

// Trend is what the line charts draw.
type Trend struct {
	Metric    string
	Unit      string
	Reference []Reference
	Series    []Series
}

// KnownLab is an analyte with a fixed unit and target; any other analyte takes the unit its results carry.
type KnownLab struct {
	Name   string
	Unit   string
	Target float64
	Label  string
}

// KnownLabs maps analyte codes to their fixed unit and target.
var KnownLabs = map[string]KnownLab{
	"hba1c": {Name: "HbA1c", Unit: "%", Target: 7.0, Label: "Target 7.0"},
}

// LabPoint is one stored lab value.
type LabPoint struct {
	Date  string // facility-local day, YYYY-MM-DD
	Value float64
	Unit  string
}

// LabSeries is the consumer-side port to the labs module (#20; adapter in cmd/api once it exists). Without one, lab
// metrics answer an empty series. Results come in any order; from and to are inclusive days, "" for open.
type LabSeries interface {
	LabResults(ctx context.Context, facilityID, patientID, analyteCode, from, to string, limit int) ([]LabPoint, error)
}

// LabBrief is a resulted lab test on the chart summary.
type LabBrief struct {
	ResultID, TestCode, TestName string
	Date                         string // facility-local day of the result
	Flag                         string // normal | abnormal | "" (none)
	Reviewed                     bool
}

// LabChart is the optional consumer-side port to the labs module for the chart summary: the newest resulted tests and
// the number of tests still waiting. Without one the summary shows none and 0.
type LabChart interface {
	RecentLabs(ctx context.Context, facilityID, patientID string, limit int) ([]LabBrief, error)
	PendingLabs(ctx context.Context, facilityID, patientID string) (int, error)
}

// ChartRecentLabs is how many resulted tests the chart summary shows.
const ChartRecentLabs = 5

// Medicine is one current medicine on the chart summary (a line of a signed, not void prescription of the last 90 days).
type Medicine struct {
	Name           string
	Strength       string
	Detail         string
	Since          string
	EndsOn         string
	Badge          string
	PrescriptionID string
}

// Medicines is the optional consumer-side port to the prescriptions module for the chart summary. Without one the
// summary shows no current medicines.
type Medicines interface {
	CurrentMedicines(ctx context.Context, facilityID, patientID string) ([]Medicine, error)
}

// ChartMedicines is how many current medicines the chart summary shows.
const ChartMedicines = 30
