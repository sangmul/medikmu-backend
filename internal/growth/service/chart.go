package service

import (
	"context"
	"math"
	"strconv"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/growth/domain"
	"github.com/sangmul/medikmu-backend/internal/growth/who"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Point is a measurement on a chart.
type Point struct {
	Date  string
	X     float64
	Value float64
	Z     float64
}

// Chart is the curves of one indicator with a child's points.
type Chart struct {
	Indicator string
	Sex       string
	Unit      string
	XAxis     string
	Curves    map[string][][2]float64 // "-3", "-2", "0", "2", "3"
	Points    []Point
	From, To  float64
}

var sdKeys = []string{"-3", "-2", "0", "2", "3"}

func validIndicator(ind string) bool {
	for _, i := range who.Indicators {
		if i == ind {
			return true
		}
	}
	return false
}

func round(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(v*p) / p
}

// chart builds the curves (every 30 days, or every 1 cm for weight for length/height) and the points of the rows.
func (s *Service) chart(ind, sex string, rows []Row) Chart {
	from, to, _ := s.tables.Range(ind, who.Sex(sex))
	c := Chart{Indicator: ind, Sex: sex, Unit: domain.IndicatorUnit[ind], XAxis: "age_days", Curves: map[string][][2]float64{}, From: from, To: to, Points: []Point{}}
	step := 30.0
	switch ind {
	case who.WFL:
		c.XAxis, step = "length_cm", 1
	case who.WFH:
		c.XAxis, step = "height_cm", 1
	}
	for _, k := range sdKeys {
		c.Curves[k] = [][2]float64{}
	}
	add := func(x float64) {
		p, ok := s.tables.At(ind, who.Sex(sex), x)
		if !ok {
			return
		}
		for _, k := range sdKeys {
			var n float64
			switch k {
			case "-3":
				n = -3
			case "-2":
				n = -2
			case "2":
				n = 2
			case "3":
				n = 3
			}
			c.Curves[k] = append(c.Curves[k], [2]float64{x, round(who.SDValue(p, n), 3)})
		}
	}
	for x := from; x <= to+1e-9; x += step {
		add(x)
	}
	if last := math.Floor((to-from)/step)*step + from; step == 30 && last < to {
		add(to)
	}
	for _, r := range rows {
		for _, res := range r.Results {
			if res.Indicator != ind {
				continue
			}
			x := float64(r.AgeDays)
			if res.X > 0 {
				x = res.X
			}
			c.Points = append(c.Points, Point{Date: r.Date, X: x, Value: round(res.Value, 2), Z: round(res.Z, 2)})
		}
	}
	return c
}

// Chart returns the curves and the child's points for a staff reader.
func (s *Service) Chart(ctx context.Context, actor authctx.Principal, patientID, indicator string) (Chart, error) {
	if indicator == "" {
		indicator = "wfa"
	}
	if !validIndicator(indicator) {
		return Chart{}, &domain.ValidationError{Fields: map[string]string{"indicator": "must be wfa, lfa, wfl, wfh, bfa or hcfa"}}
	}
	sub, err := s.subject(ctx, actor, patientID)
	if err != nil {
		return Chart{}, err
	}
	ms, err := s.store.List(ctx, actor.FacilityID, sub.ID, "", "", false)
	if err != nil {
		return Chart{}, err
	}
	if err := s.record(ctx, actor.FacilityID, actor.UserID, actor.Role, "growth.read", "growth_measurement", "", sub.ID); err != nil {
		return Chart{}, err
	}
	rows := make([]Row, len(ms))
	for i, m := range ms {
		rows[i] = s.row(m, sub.Sex)
	}
	return s.chart(indicator, sub.Sex, rows), nil
}

// suffixOf is the " at 86 cm" of a weight-for-length/height value.
func suffixOf(x float64) string {
	return " at " + strings.TrimRight(strings.TrimRight(strconv.FormatFloat(x, 'f', 1, 64), "0"), ".") + " cm"
}
