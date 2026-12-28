package service

import (
	"context"
	"encoding/csv"
	"io"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/csvsafe"
)

// ReportRange is the period of a report: a named period or explicit dates, all in the facility's timezone.
type ReportRange struct {
	Period   string // today | week | month
	From, To string
}

// ResolveRange turns the query into inclusive dates. week is Monday to Sunday around today, month the calendar month.
func (s *Service) ResolveRange(in ReportRange, required bool) (string, string, error) {
	f := map[string]string{}
	today := s.now().In(s.zone)
	if in.From != "" || in.To != "" || required {
		from, ok1 := parseDate(in.From)
		to, ok2 := parseDate(in.To)
		if !ok1 {
			f["from"] = "wajib, format YYYY-MM-DD"
		}
		if !ok2 {
			f["to"] = "wajib, format YYYY-MM-DD"
		}
		if len(f) > 0 {
			return "", "", &domain.ValidationError{Fields: f}
		}
		if to.Before(from) {
			return "", "", &domain.ValidationError{Fields: map[string]string{"to": "tidak boleh sebelum from"}}
		}
		if int(to.Sub(from).Hours()/24)+1 > domain.MaxReportDays {
			return "", "", domain.ErrRangeTooLarge
		}
		return in.From, in.To, nil
	}
	day := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	switch in.Period {
	case "", "today":
		return day.Format("2006-01-02"), day.Format("2006-01-02"), nil
	case "week":
		back := (int(day.Weekday()) + 6) % 7 // Monday is 0
		start := day.AddDate(0, 0, -back)
		return start.Format("2006-01-02"), start.AddDate(0, 0, 6).Format("2006-01-02"), nil
	case "month":
		start := time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)
		return start.Format("2006-01-02"), start.AddDate(0, 1, -1).Format("2006-01-02"), nil
	}
	return "", "", &domain.ValidationError{Fields: map[string]string{"period": "harus today, week, atau month"}}
}

// Report is GET /pharmacy/reports/summary.
func (s *Service) Report(ctx context.Context, who authctx.Principal, in ReportRange) (domain.Report, error) {
	if err := s.access(ctx, who, AD, PH, FI); err != nil {
		return domain.Report{}, err
	}
	from, to, err := s.ResolveRange(in, false)
	if err != nil {
		return domain.Report{}, err
	}
	return s.store.Summary(ctx, who.FacilityID, from, to)
}

// ExpiryPage is a page of the expiry risk.
type ExpiryPage struct {
	Rows       []domain.ExpiryRow
	NextCursor string
	Totals     domain.ExpiryTotals
}

// ExpiryRisk lists batches that are expired or expire within `within` days (default 90).
func (s *Service) ExpiryRisk(ctx context.Context, who authctx.Principal, within, limit int, cursor string) (ExpiryPage, error) {
	if err := s.access(ctx, who, AD, PH); err != nil {
		return ExpiryPage{}, err
	}
	f := map[string]string{}
	if within == 0 {
		within = domain.DefaultWithinDays
	}
	if within < 1 || within > 3650 {
		f["within_days"] = "1 sampai 3650"
	}
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		f["limit"] = "1 sampai 200"
	}
	var afterExp, afterID string
	if cursor != "" {
		parts, ok := decodeCursor(cursor, 2)
		if _, d := parseDate(firstOr(parts, "")); !ok || !d || !uuidRe.MatchString(parts[1]) {
			f["cursor"] = "tidak valid"
		} else {
			afterExp, afterID = parts[0], parts[1]
		}
	}
	if len(f) > 0 {
		return ExpiryPage{}, &domain.ValidationError{Fields: f}
	}
	rows, tot, err := s.store.ExpiryRisk(ctx, who.FacilityID, s.today(), within, limit, afterExp, afterID)
	if err != nil {
		return ExpiryPage{}, err
	}
	p := ExpiryPage{Rows: rows, Totals: tot}
	if len(rows) > limit {
		p.Rows = rows[:limit]
		last := p.Rows[limit-1]
		p.NextCursor = encodeCursor(last.Expiry, last.BatchID)
	}
	return p, nil
}

// StockValuation is GET /pharmacy/reports/stock-valuation.
func (s *Service) StockValuation(ctx context.Context, who authctx.Principal) (domain.Valuation, error) {
	if err := s.access(ctx, who, AD, PH, FI); err != nil {
		return domain.Valuation{}, err
	}
	return s.store.Valuation(ctx, who.FacilityID, s.today())
}

// ExportSalesCSV checks the caller and the range, audits the export (customer names of prescription sales make it a medical-data export)
// and streams the rows. The rows are RFC 4180 CSV; text cells that start like a formula get an apostrophe.
func (s *Service) ExportSalesCSV(ctx context.Context, who authctx.Principal, from, to string, begin func() io.Writer) error {
	if err := s.access(ctx, who, AD, PH, FI); err != nil {
		return err
	}
	from, to, err := s.ResolveRange(ReportRange{From: from, To: to}, true)
	if err != nil {
		return err
	}
	if err := s.rec(ctx, who, "pharmacy.export.sales", "sales", "", map[string]any{"from": from, "to": to}); err != nil {
		return err
	}
	w := csv.NewWriter(begin())
	_ = w.Write([]string{"Number", "Date and time", "Source", "Prescription", "Customer", "Payment", "Medicine", "Strength", "Quantity", "Unit price", "Line total", "Returned", "BPJS covered", "Billing exception", "Served by"})
	err = s.store.SalesLines(ctx, who.FacilityID, from, to, domain.MaxCSVRows, func(x domain.SaleLineRow) error {
		source := "Counter"
		if x.Source == domain.SourcePrescription {
			source = "Prescription"
		}
		yes := "No"
		if x.BPJS {
			yes = "Yes"
		}
		return w.Write([]string{x.Number, x.At.In(s.zone).Format("2006-01-02 15:04"), source, csvsafe.Cell(x.RxNumber), csvsafe.Cell(x.Customer), x.Method, csvsafe.Cell(x.Medicine), csvsafe.Cell(x.Strength),
			strconv.Itoa(x.Qty), strconv.FormatInt(x.UnitPrice, 10), strconv.FormatInt(x.LineTotal, 10), strconv.Itoa(x.Returned), yes, csvsafe.Cell(x.BillingNote), csvsafe.Cell(x.ServedBy)})
	})
	w.Flush()
	if err != nil {
		return err
	}
	return w.Error()
}
