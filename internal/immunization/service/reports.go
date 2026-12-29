package service

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"math"
	"strconv"

	"github.com/sangmul/medikmu-backend/internal/immunization/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/csvsafe"
)

// CoverageRow is the coverage of one scheduled dose in a period.
type CoverageRow struct {
	Code, Vaccine, Dose string
	Eligible, Given     int
	Percent             *float64 // nil when nobody was eligible
}

// Coverage is GET /reports/immunization-coverage.
type Coverage struct {
	From, To string
	Rows     []CoverageRow
}

var coverageHeader = []string{"Code", "Vaccine", "Dose", "Eligible", "Given", "Coverage %"}

func percent(given, eligible int) *float64 {
	if eligible == 0 {
		return nil
	}
	p := math.Round(float64(given)*1000/float64(eligible)) / 10
	return &p
}

// Coverage counts, for every dose of the schedule, the facility's active children for whom the dose fell due from the first date
// to the second (birth date plus the dose's age in months), and how many of them had received it by the second date. Voided doses
// do not count. Counts only, no patient data (doctor, admin; at most 366 days). Audited.
func (s *Service) Coverage(ctx context.Context, actor authctx.Principal, from, to string) (Coverage, error) {
	if err := exportRange(actor, from, to); err != nil {
		return Coverage{}, err
	}
	sched := domain.Schedule()
	rows := make([]CoverageRow, len(sched))
	for i, d := range sched {
		rows[i] = CoverageRow{Code: d.Code, Vaccine: d.Vaccine, Dose: d.Dose}
	}
	maxDue := 0
	for _, d := range sched {
		maxDue = max(maxDue, d.DueMonths)
	}
	// A child can be eligible only if born no earlier than the first date minus the longest due age.
	minBirth := domain.AddMonths(from, -maxDue)
	var afterKey, afterID string
	for {
		batch, err := s.store.Children(ctx, actor.FacilityID, minBirth, afterKey, afterID, dueBatch)
		if err != nil {
			return Coverage{}, err
		}
		for _, c := range batch {
			if afterID != "" && c.PatientID == afterID {
				continue // the batch starts at the last child of the previous one
			}
			first := map[string]string{} // earliest given date by code
			for _, r := range c.Records {
				if r.Void != nil || r.Date > to {
					continue
				}
				if cur, ok := first[r.Code]; !ok || r.Date < cur {
					first[r.Code] = r.Date
				}
			}
			for i, d := range sched {
				due := domain.AddMonths(c.BirthDate, d.DueMonths)
				if due < from || due > to {
					continue
				}
				rows[i].Eligible++
				if _, ok := first[d.Code]; ok {
					rows[i].Given++
				}
			}
		}
		if len(batch) < dueBatch {
			break
		}
		last := batch[len(batch)-1]
		afterKey, afterID = last.SortKey, last.PatientID
	}
	total := 0
	for i := range rows {
		rows[i].Percent = percent(rows[i].Given, rows[i].Eligible)
		total += rows[i].Eligible
	}
	if err := s.record(ctx, actor.FacilityID, actor.UserID, actor.Role, "immunization.report.coverage", "", "", map[string]any{"from": from, "to": to, "eligible": total}); err != nil {
		return Coverage{}, err
	}
	return Coverage{From: from, To: to, Rows: rows}, nil
}

// CoverageCSV is GET /reports/immunization-coverage.csv: the same rows as CSV.
func (s *Service) CoverageCSV(ctx context.Context, actor authctx.Principal, from, to string) ([]byte, error) {
	c, err := s.Coverage(ctx, actor, from, to)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write(coverageHeader)
	for _, r := range c.Rows {
		pct := ""
		if r.Percent != nil {
			pct = strconv.FormatFloat(*r.Percent, 'f', 1, 64)
		}
		_ = w.Write([]string{r.Code, csvsafe.Cell(r.Vaccine), csvsafe.Cell(r.Dose), strconv.Itoa(r.Eligible), strconv.Itoa(r.Given), pct})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, fmt.Errorf("csv: %w", err)
	}
	return buf.Bytes(), nil
}

var kipiHeader = []string{"Date given", "MRN", "Patient", "Birth date", "Sex", "Vaccine", "Dose", "Batch no", "Expiry", "Site", "Severity"}

// ExportKIPI is GET /reports/kipi.csv: the recorded reactions (KIPI, AEFI) after doses given from the first date to the second,
// both included, at most 366 days (doctor, admin). Only the severity is exported, never the free-text reaction note; voided doses
// are left out. Audited.
func (s *Service) ExportKIPI(ctx context.Context, actor authctx.Principal, from, to string) ([]byte, error) {
	if err := exportRange(actor, from, to); err != nil {
		return nil, err
	}
	rows, err := s.store.Register(ctx, actor.FacilityID, from, to)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write(kipiHeader)
	n := 0
	for _, r := range rows {
		if r.Reaction == nil {
			continue
		}
		n++
		vaccine, dose := doseCells(r.Code, r.Custom)
		_ = w.Write([]string{r.Date, csvsafe.Cell(r.MRN), csvsafe.Cell(r.PatientName), r.BirthDate, sexLabel(r.Sex), csvsafe.Cell(vaccine), dose, csvsafe.Cell(r.BatchNo), r.Expiry, r.Site, r.Reaction.Severity})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, fmt.Errorf("csv: %w", err)
	}
	if err := s.record(ctx, actor.FacilityID, actor.UserID, actor.Role, "immunization.export.kipi", "", "", map[string]any{"from": from, "to": to, "rows": n}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
