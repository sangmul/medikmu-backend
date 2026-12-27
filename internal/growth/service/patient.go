package service

import (
	"context"
	"fmt"
	"time"

	"github.com/sangmul/medikmu-backend/internal/growth/domain"
	"github.com/sangmul/medikmu-backend/internal/growth/who"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

func patientCaller(w authctx.Principal) bool { return w.UserID != "" && !w.HasFacility() }

// member resolves the caller's family member and checks that the birth date is known.
func (s *Service) member(ctx context.Context, w authctx.Principal, memberID string) (domain.Member, error) {
	if !patientCaller(w) || s.members == nil {
		return domain.Member{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(memberID) {
		return domain.Member{}, domain.ErrFamilyMemberNotFound
	}
	return s.members.Member(ctx, w.UserID, memberID)
}

// memberRows reads the non-voided measurements of every active link (audited per facility before use), ascending by date,
// scored with the member's own sex.
func (s *Service) memberRows(ctx context.Context, w authctx.Principal, m domain.Member, from, to string) ([]Row, error) {
	var rows []Row
	for _, l := range m.Links {
		ms, err := s.store.List(ctx, l.FacilityID, l.PatientID, from, to, false)
		if err != nil {
			return nil, err
		}
		if err := s.record(ctx, l.FacilityID, w.UserID, "patient", "growth.view", "growth_measurement", "", l.PatientID); err != nil {
			return nil, err
		}
		for _, x := range ms {
			r := s.row(x, m.Sex)
			r.FacilityName = l.FacilityName
			rows = append(rows, r)
		}
	}
	sortRows(rows)
	return rows, nil
}

func sortRows(rows []Row) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rows[j].Date < rows[j-1].Date; j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}
}

// Indicator is one line of the Buku KIA growth screen.
type Indicator struct {
	domain.Result
	Suffix     string
	MeasuredOn string // the date of the measurement this value comes from, which can be older than Growth.MeasuredOn
}

// NextWeighing is the reminder under the indicators.
type NextWeighing struct {
	Title, Detail, Date, BadgeTone string
}

// Growth is GET /kia/growth.
type Growth struct {
	MemberID, Sex, BirthDate string
	AgeDays                  int
	AgeLabel                 string
	MeasuredOn               *string
	OutOfRange               bool
	Indicators               []Indicator
	Next                     *NextWeighing
}

// Growth returns the latest value of each indicator across the member's linked records.
func (s *Service) Growth(ctx context.Context, w authctx.Principal, memberID string) (Growth, error) {
	m, err := s.member(ctx, w, memberID)
	if err != nil {
		return Growth{}, err
	}
	birth, ok := parseDate(m.BirthDate)
	if !ok {
		return Growth{}, domain.ErrBirthDateMissing
	}
	today := s.now().In(wib)
	age := domain.AgeDays(birth, today)
	g := Growth{MemberID: m.ID, Sex: m.Sex, BirthDate: m.BirthDate, AgeDays: age, AgeLabel: domain.AgeLabel(age), Indicators: []Indicator{}}
	if age > who.MaxDay {
		g.OutOfRange = true
		return g, nil
	}
	rows, err := s.memberRows(ctx, w, m, "", "")
	if err != nil {
		return Growth{}, err
	}
	if len(rows) == 0 {
		return g, nil
	}
	latest := rows[len(rows)-1].Date
	g.MeasuredOn = &latest
	seen := map[string]domain.Result{}
	seenOn := map[string]string{}
	for i := len(rows) - 1; i >= 0; i-- { // newest first
		for _, r := range rows[i].Results {
			if _, ok := seen[r.Indicator]; !ok {
				seen[r.Indicator], seenOn[r.Indicator] = r, rows[i].Date
			}
		}
	}
	for _, ind := range []string{who.WFA, who.LFA, who.WFL, who.WFH, who.HCFA} {
		r, ok := seen[ind]
		if !ok {
			continue
		}
		it := Indicator{Result: r, MeasuredOn: seenOn[r.Indicator]}
		if r.X > 0 {
			it.Suffix = suffixOf(r.X)
		}
		g.Indicators = append(g.Indicators, it)
	}
	last, _ := parseDate(latest)
	next := last.AddDate(0, 1, 0)
	tone := "green"
	if next.Before(time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)) {
		tone = "amber"
	}
	g.Next = &NextWeighing{Title: "Penimbangan berikutnya di Posyandu", Detail: "Bawa anak setiap bulan untuk cek tumbuh kembang.", Date: next.Format(time.DateOnly), BadgeTone: tone}
	return g, nil
}

// Measurements returns every non-voided measurement of the member, ascending, with its facility.
func (s *Service) Measurements(ctx context.Context, w authctx.Principal, memberID, from, to string) ([]Row, error) {
	m, err := s.member(ctx, w, memberID)
	if err != nil {
		return nil, err
	}
	f := map[string]string{}
	dateFilter(f, "from", from)
	dateFilter(f, "to", to)
	if len(f) > 0 {
		return nil, &domain.ValidationError{Fields: f}
	}
	if _, ok := parseDate(m.BirthDate); !ok {
		return nil, domain.ErrBirthDateMissing
	}
	return s.memberRows(ctx, w, m, from, to)
}

// MemberChart returns the curves and the member's points.
func (s *Service) MemberChart(ctx context.Context, w authctx.Principal, memberID, indicator string) (Chart, error) {
	if indicator == "" {
		indicator = who.WFA
	}
	if !validIndicator(indicator) {
		return Chart{}, &domain.ValidationError{Fields: map[string]string{"indicator": fmt.Sprintf("must be one of %v", who.Indicators)}}
	}
	m, err := s.member(ctx, w, memberID)
	if err != nil {
		return Chart{}, err
	}
	if _, ok := parseDate(m.BirthDate); !ok {
		return Chart{}, domain.ErrBirthDateMissing
	}
	rows, err := s.memberRows(ctx, w, m, "", "")
	if err != nil {
		return Chart{}, err
	}
	return s.chart(indicator, m.Sex, rows), nil
}
