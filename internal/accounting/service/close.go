package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// DayFigures are the numbers of one day.
type DayFigures struct {
	Cash, QRIS, Card, Insurers, Fees, ExpectedCash int64
	Prescriptions, OtherSales, TotalSales          int64
	OpenBills                                      int
}

// DayView is the figures of a day with its close, if any.
type DayView struct {
	Date    string
	Figures DayFigures
	Close   *domain.DayClose
}

func (s *Service) figures(ctx context.Context, facilityID, date string) (DayFigures, error) {
	loc := s.location(ctx, facilityID)
	day, ok := parseDate(date, loc)
	if !ok {
		return DayFigures{}, bad("date", "must be a date, YYYY-MM-DD")
	}
	bills, err := s.bills.PaidBetween(ctx, facilityID, day, day.AddDate(0, 0, 1))
	if err != nil {
		return DayFigures{}, fmt.Errorf("day bills: %w", err)
	}
	var f DayFigures
	for _, b := range bills {
		total, covered, payable := b.Totals()
		f.Insurers += covered
		f.TotalSales += total
		switch b.Method {
		case "cash":
			f.Cash += payable
		case "qris":
			f.QRIS += payable
		case "debit_card":
			f.Card += payable
		}
		for _, l := range b.Lines {
			if l.Kind == "medicine" {
				f.Prescriptions += l.Amount
			}
		}
	}
	f.Fees = Fees(f.QRIS, f.Card)
	f.ExpectedCash = f.Cash
	if f.OpenBills, err = s.bills.OpenCount(ctx, facilityID); err != nil {
		return DayFigures{}, err
	}
	return f, nil
}

// DayClose returns the figures of a day and its close.
func (s *Service) DayClose(ctx context.Context, a authctx.Principal, date string) (DayView, error) {
	if !canRead(a) {
		return DayView{}, domain.ErrForbidden
	}
	f, err := s.figures(ctx, a.FacilityID, date)
	if err != nil {
		return DayView{}, err
	}
	c, err := s.store.DayClose(ctx, a.FacilityID, date)
	if err != nil {
		return DayView{}, err
	}
	return DayView{Date: date, Figures: f, Close: c}, nil
}

// CloseInput is the cash count of a day.
type CloseInput struct {
	CountedCash int64
	Reason      string
}

// CloseDay counts the cash of a day, stores the close and posts its entry.
func (s *Service) CloseDay(ctx context.Context, a authctx.Principal, date string, in CloseInput) (domain.DayClose, error) {
	if !canWrite(a) {
		return domain.DayClose{}, domain.ErrForbidden
	}
	loc := s.location(ctx, a.FacilityID)
	day, ok := parseDate(date, loc)
	if !ok {
		return domain.DayClose{}, bad("date", "must be a date, YYYY-MM-DD")
	}
	if day.After(s.now()) {
		return domain.DayClose{}, bad("date", "a day cannot be closed before it starts")
	}
	if in.CountedCash < 0 || in.CountedCash > domain.MaxEntryAmount {
		return domain.DayClose{}, bad("counted_cash", "must be whole rupiah, not negative")
	}
	f, err := s.figures(ctx, a.FacilityID, date)
	if err != nil {
		return domain.DayClose{}, err
	}
	diff := in.CountedCash - f.ExpectedCash
	reason := strings.TrimSpace(in.Reason)
	if diff != 0 && len([]rune(reason)) < 3 {
		return domain.DayClose{}, &domain.ValidationError{Code: "reason_required", Fields: map[string]string{"reason": "a cash difference needs a reason of at least 3 characters"}}
	}
	if len([]rune(reason)) > domain.MaxMemo {
		return domain.DayClose{}, bad("reason", "must be at most 200 characters")
	}
	abs := diff
	if abs < 0 {
		abs = -abs
	}
	if err := s.locked(ctx, a.FacilityID, closeAt(date, loc)); err != nil {
		return domain.DayClose{}, err
	}
	out, err := s.store.CreateDayClose(ctx, a.FacilityID, a.UserID, domain.DayClose{
		Date: date, ExpectedCash: f.ExpectedCash, CountedCash: in.CountedCash, Difference: diff, Reason: reason, Fees: f.Fees,
		NeedsReview: abs >= domain.CashDifferenceLimit,
	})
	if err != nil {
		return domain.DayClose{}, err
	}
	if err := s.record(ctx, a, "accounting.day.close", "day_close", out.ID, map[string]any{"date": date, "difference": diff, "fees": f.Fees}); err != nil {
		return domain.DayClose{}, err
	}
	return out, nil
}

// DayClosesPage is a page of closes.
type DayClosesPage struct {
	Data       []domain.DayClose
	NextCursor string
}

// ListDayCloses lists closed days, newest first. The cursor is the date of the last row.
func (s *Service) ListDayCloses(ctx context.Context, a authctx.Principal, from, to, cursor string, limit int) (DayClosesPage, error) {
	if !canRead(a) {
		return DayClosesPage{}, domain.ErrForbidden
	}
	loc := s.location(ctx, a.FacilityID)
	for k, v := range map[string]string{"from": from, "to": to, "cursor": cursor} {
		if v == "" {
			continue
		}
		if _, ok := parseDate(v, loc); !ok {
			if k == "cursor" {
				return DayClosesPage{}, domain.ErrInvalidCursor
			}
			return DayClosesPage{}, bad(k, "must be a date, YYYY-MM-DD")
		}
	}
	if from == "" {
		from = "2000-01-01"
	}
	if to == "" {
		to = "2999-12-31"
	}
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > 100 {
		return DayClosesPage{}, bad("limit", "must be 1 to 100")
	}
	rows, err := s.store.DayClosesBetween(ctx, a.FacilityID, from, to, cursor, limit+1)
	if err != nil {
		return DayClosesPage{}, err
	}
	p := DayClosesPage{Data: rows}
	if len(rows) > limit {
		p.Data = rows[:limit]
		p.NextCursor = rows[limit-1].Date
	}
	if p.Data == nil {
		p.Data = []domain.DayClose{}
	}
	return p, nil
}
