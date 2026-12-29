package service

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var monthRe = regexp.MustCompile(`^(\d{4})-(0[1-9]|1[0-2])$`)

// Check is one line of the month-end checklist.
type Check struct {
	ID, Title, State string
	Manual           bool
	Detail           string
	ActionLabel      string
	ActionTo         string
}

// Check states.
const (
	StateReady = "ready"
	StateOpen  = "open"
)

// MonthView is a month with its checks and status.
type MonthView struct {
	Close                            domain.MonthClose
	Checks                           []Check
	Ready, Ended, CanPrepare, Locked bool
	Blocker                          string
}

var manualChecks = map[string]bool{domain.CheckBank: true, domain.CheckPayouts: true, domain.CheckSuppliers: true, domain.CheckCosts: true, domain.CheckPPN: true}

func parseMonth(m string, loc *time.Location) (start, end time.Time, err error) {
	g := monthRe.FindStringSubmatch(m)
	if g == nil {
		return start, end, bad("month", "must be YYYY-MM")
	}
	y, _ := strconv.Atoi(g[1])
	mo, _ := strconv.Atoi(g[2])
	if y < 2000 {
		return start, end, bad("month", "must be 2000-01 or later")
	}
	start = time.Date(y, time.Month(mo), 1, 0, 0, 0, 0, loc)
	return start, start.AddDate(0, 1, 0), nil
}

// idr formats rupiah with dots: Rp 1.250.000.
func idr(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	d := strconv.FormatInt(n, 10)
	var parts []string
	for len(d) > 3 {
		parts = append([]string{d[len(d)-3:]}, parts...)
		d = d[:len(d)-3]
	}
	parts = append([]string{d}, parts...)
	out := "Rp " + strings.Join(parts, ".")
	if neg {
		out = "-" + out
	}
	return out
}

func tick(c domain.MonthClose, id string) string {
	if c.Confirmed[id] {
		return StateReady
	}
	return StateOpen
}

// month computes the checklist of a month.
func (s *Service) month(ctx context.Context, facilityID, monthS string) (MonthView, error) {
	loc := s.location(ctx, facilityID)
	start, end, err := parseMonth(monthS, loc)
	if err != nil {
		return MonthView{}, err
	}
	close, err := s.store.MonthClose(ctx, facilityID, monthS)
	if err != nil {
		return MonthView{}, err
	}
	all, err := s.entries(ctx, facilityID, beginning, end, loc)
	if err != nil {
		return MonthView{}, err
	}
	v := MonthView{Close: close, Locked: close.LockedAt != nil}

	// days: every day with takings has a close.
	bills, err := s.bills.PaidBetween(ctx, facilityID, start, end)
	if err != nil {
		return MonthView{}, fmt.Errorf("month bills: %w", err)
	}
	takings := map[string]bool{}
	for _, b := range bills {
		takings[b.PaidAt.In(loc).Format(domain.DateLayout)] = true
	}
	closes, err := s.store.DayClosesBetween(ctx, facilityID, start.Format(domain.DateLayout), end.AddDate(0, 0, -1).Format(domain.DateLayout), "", 1000)
	if err != nil {
		return MonthView{}, err
	}
	closed := map[string]bool{}
	for _, c := range closes {
		closed[c.Date] = true
	}
	missing := 0
	for d := range takings {
		if !closed[d] {
			missing++
		}
	}
	days := Check{ID: domain.CheckDays, Title: "Every day is closed", State: StateReady}
	switch {
	case len(takings) == 0:
		days.Detail = "No takings this month."
	case missing == 0:
		days.Detail = fmt.Sprintf("%d days with takings, all closed.", len(takings))
	default:
		days.State = StateOpen
		days.Detail = fmt.Sprintf("%d of %d days with takings are not closed.", missing, len(takings))
		days.ActionLabel, days.ActionTo = "Close the days", "/accounting/daily-close"
	}

	bank := Check{ID: domain.CheckBank, Title: "Cash and bank agree", State: tick(close, domain.CheckBank), Manual: true,
		Detail: "Match the bank statement with the Bank account in the journal, then tick."}
	if bank.State == StateReady {
		bank.Detail = "Checked against the bank statement."
	}
	clearing := Balances(all)[domain.Clearing]
	payouts := Check{ID: domain.CheckPayouts, Title: "QRIS and card payouts match", State: tick(close, domain.CheckPayouts), Manual: true,
		Detail: "Payment clearing holds " + idr(clearing) + ". Tick when the provider statement agrees."}
	if payouts.State == StateReady {
		payouts.Detail = "Payment clearing holds " + idr(clearing) + ", agreed with the provider statement."
	}
	suppliers := Check{ID: domain.CheckSuppliers, Title: "Supplier statements match", State: tick(close, domain.CheckSuppliers), Manual: true,
		Detail: "Match each supplier statement with the supplier invoices, then tick."}
	if suppliers.State == StateReady {
		suppliers.Detail = "Supplier statements checked."
	}

	stock := Check{ID: domain.CheckStock, Title: "Stock count is posted", State: StateReady, Detail: "No pharmacy stock in this facility."}
	controlled := Check{ID: domain.CheckControlled, Title: "Controlled drugs book is signed", State: StateReady, Detail: "No pharmacy stock in this facility."}
	if s.inv != nil {
		moves, err := s.inv.CountDifferences(ctx, facilityID, start, end)
		if err != nil {
			return MonthView{}, fmt.Errorf("count differences: %w", err)
		}
		ids := make([]string, len(moves))
		for i, m := range moves {
			ids[i] = m.ID
		}
		posted, err := s.store.PostedStock(ctx, facilityID, ids)
		if err != nil {
			return MonthView{}, err
		}
		open := 0
		for _, m := range moves {
			if !posted[m.ID] {
				open++
			}
		}
		if open == 0 {
			stock.Detail = "Every count difference is posted."
		} else {
			stock.State = StateOpen
			stock.Detail = fmt.Sprintf("%d count differences not posted.", open)
			stock.ActionLabel, stock.ActionTo = "Post count differences", "/accounting/inventory-value"
		}
		ok, detail, err := s.inv.ControlledSigned(ctx, facilityID, monthS)
		if err != nil {
			return MonthView{}, fmt.Errorf("controlled drugs book: %w", err)
		}
		controlled.Detail = detail
		if !ok {
			controlled.State = StateOpen
			controlled.ActionLabel, controlled.ActionTo = "Open the controlled drugs book", "/pharmacy/controlled"
		}
	}

	costEntries := 0
	for _, e := range all {
		if e.At.Before(start) {
			continue
		}
		for _, l := range e.Lines {
			if l.Debit > 0 && (l.Account == domain.OtherCosts || l.Account == domain.DoctorFees) {
				costEntries++
				break
			}
		}
	}
	costs := Check{ID: domain.CheckCosts, Title: "Costs are accrued", State: StateReady, Detail: fmt.Sprintf("%d cost entries this month.", costEntries)}
	if costEntries == 0 {
		costs.Manual, costs.State = true, tick(close, domain.CheckCosts)
		costs.Detail = "No cost entry this month. Tick if there is nothing to accrue."
	}
	ppn := Check{ID: domain.CheckPPN, Title: "PPN return is prepared", State: tick(close, domain.CheckPPN), Manual: true,
		Detail: "Prepare the PPN return if the facility is a taxable business, then tick."}
	if ppn.State == StateReady {
		ppn.Detail = "PPN return handled."
	}

	v.Checks = []Check{days, bank, payouts, suppliers, stock, controlled, costs, ppn}
	v.Ready = true
	for _, c := range v.Checks {
		v.Ready = v.Ready && c.State == StateReady
	}
	v.Ended = !s.now().Before(end)
	v.CanPrepare = v.Ready && v.Ended && !v.Locked
	switch {
	case v.Locked:
		v.Blocker = "This month is locked."
	case !v.Ended:
		v.Blocker = fmt.Sprintf("The month ends %s. It can be prepared from %s.", end.AddDate(0, 0, -1).Format(domain.DateLayout), end.Format(domain.DateLayout))
	case !v.Ready:
		v.Blocker = "Finish the checks above first."
	}
	return v, nil
}

// Month returns the checklist and state of a month.
func (s *Service) Month(ctx context.Context, a authctx.Principal, month string) (MonthView, error) {
	if !canRead(a) {
		return MonthView{}, domain.ErrForbidden
	}
	return s.month(ctx, a.FacilityID, month)
}

func openChecks(v MonthView) *domain.ValidationError {
	f := map[string]string{}
	for _, c := range v.Checks {
		if c.State != StateReady {
			f[c.ID] = "open"
		}
	}
	return &domain.ValidationError{Code: "checks_not_ready", Fields: f}
}

// Confirm ticks or unticks a manual check. Any change clears the prepared state.
func (s *Service) Confirm(ctx context.Context, a authctx.Principal, month, check string, on bool) (MonthView, error) {
	if !canWrite(a) {
		return MonthView{}, domain.ErrForbidden
	}
	loc := s.location(ctx, a.FacilityID)
	if _, _, err := parseMonth(month, loc); err != nil {
		return MonthView{}, err
	}
	if !manualChecks[check] {
		return MonthView{}, &domain.ValidationError{Code: "not_manual_check", Fields: map[string]string{"check": "this check is computed, not ticked"}}
	}
	if _, err := s.store.SetConfirmation(ctx, a.FacilityID, month, check, on); err != nil {
		return MonthView{}, err
	}
	if err := s.record(ctx, a, "accounting.month.confirm", "month_close", month, map[string]any{"check": check, "confirmed": on}); err != nil {
		return MonthView{}, err
	}
	return s.month(ctx, a.FacilityID, month)
}

// Prepare records that the checks are done and the month has ended. The locker must be someone else.
func (s *Service) Prepare(ctx context.Context, a authctx.Principal, month string) (MonthView, error) {
	if !canRead(a) {
		return MonthView{}, domain.ErrForbidden
	}
	v, err := s.month(ctx, a.FacilityID, month)
	if err != nil {
		return MonthView{}, err
	}
	if v.Locked {
		return MonthView{}, domain.ErrMonthLocked
	}
	if !v.Ended {
		loc := s.location(ctx, a.FacilityID)
		_, end, _ := parseMonth(month, loc)
		return MonthView{}, &domain.ValidationError{Code: "month_not_ended", Fields: map[string]string{"ends": end.AddDate(0, 0, -1).Format(domain.DateLayout), "from": end.Format(domain.DateLayout)}}
	}
	if !v.Ready {
		return MonthView{}, openChecks(v)
	}
	if _, err := s.store.Prepare(ctx, a.FacilityID, month, a.UserID, s.now().UTC()); err != nil {
		return MonthView{}, err
	}
	if err := s.record(ctx, a, "accounting.month.prepare", "month_close", month, nil); err != nil {
		return MonthView{}, err
	}
	return s.month(ctx, a.FacilityID, month)
}

// Lock locks a prepared month. Four eyes: the preparer cannot lock.
func (s *Service) Lock(ctx context.Context, a authctx.Principal, month string) (MonthView, error) {
	if !canWrite(a) {
		return MonthView{}, domain.ErrForbidden
	}
	v, err := s.month(ctx, a.FacilityID, month)
	if err != nil {
		return MonthView{}, err
	}
	if v.Locked {
		return MonthView{}, domain.ErrMonthLocked
	}
	if v.Close.PreparedAt == nil {
		return MonthView{}, domain.ErrNotPrepared
	}
	if v.Close.PreparedByID == a.UserID {
		return MonthView{}, domain.ErrSamePerson
	}
	if !v.Ready {
		return MonthView{}, openChecks(v)
	}
	if _, err := s.store.Lock(ctx, a.FacilityID, month, a.UserID, s.now().UTC(), func(c domain.MonthClose) error {
		if c.PreparedAt == nil {
			return domain.ErrNotPrepared
		}
		if c.PreparedByID == a.UserID {
			return domain.ErrSamePerson
		}
		return nil
	}); err != nil {
		return MonthView{}, err
	}
	if err := s.record(ctx, a, "accounting.month.lock", "month_close", month, nil); err != nil {
		return MonthView{}, err
	}
	return s.month(ctx, a.FacilityID, month)
}

// Value is the stock valuation page.
type Value struct {
	AsOf                                  string
	Total                                 int64
	Products, Batches, WithoutCost        int
	ByGroup                               []GroupShare
	ExpiringAmount                        int64
	ExpiringProducts, ExpiringWithin30    int
	CostPerDay                            int64
	DaysOfStock                           *int64
	Shelf, Books, Difference, Unexplained int64
	Explained                             []Explained
}

// GroupShare is a product group's value and share of the total.
type GroupShare struct {
	Group  string
	Amount int64
	Share  float64
}

// Explained is a known reason for a shelf versus books difference.
type Explained struct {
	Label  string
	Amount int64
}

// InventoryValue values the stock at cost and reconciles it with account 1300.
func (s *Service) InventoryValue(ctx context.Context, a authctx.Principal) (Value, error) {
	if !canRead(a) {
		return Value{}, domain.ErrForbidden
	}
	if s.inv == nil {
		return Value{}, domain.ErrNoPharmacy
	}
	loc := s.location(ctx, a.FacilityID)
	now := s.now()
	sv, err := s.inv.Value(ctx, a.FacilityID, now)
	if err != nil {
		return Value{}, fmt.Errorf("stock value: %w", err)
	}
	all, err := s.entries(ctx, a.FacilityID, beginning, now.AddDate(0, 0, 1), loc)
	if err != nil {
		return Value{}, err
	}
	v := Value{AsOf: now.In(loc).Format(domain.DateLayout), Total: sv.Total, Products: sv.Products, Batches: sv.Batches, WithoutCost: sv.WithoutCost,
		ExpiringAmount: sv.ExpiringAmount, ExpiringProducts: sv.ExpiringProducts, ExpiringWithin30: sv.Within30, Shelf: sv.Total}
	groups := append([]domain.GroupValue{}, sv.ByGroup...)
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].Amount > groups[j].Amount })
	for _, g := range groups {
		sh := 0.0
		if sv.Total > 0 {
			sh = float64(g.Amount*1000/sv.Total) / 1000
		}
		v.ByGroup = append(v.ByGroup, GroupShare{g.Group, g.Amount, sh})
	}
	var cost30 int64
	since := now.AddDate(0, 0, -30)
	for _, e := range all {
		if e.At.Before(since) {
			continue
		}
		for _, l := range e.Lines {
			if l.Account == domain.CostMedicines {
				cost30 += l.Debit - l.Credit
			}
		}
	}
	v.CostPerDay = cost30 / 30
	if v.CostPerDay > 0 {
		d := sv.Total / v.CostPerDay
		v.DaysOfStock = &d
	}
	v.Books = Balances(all)[domain.InventoryMeds]
	v.Difference = v.Shelf - v.Books
	pending, _, err := s.unposted(ctx, a.FacilityID, beginning, now.AddDate(1, 0, 0))
	if err != nil {
		return Value{}, err
	}
	var unposted int64
	for _, m := range pending {
		unposted += m.Value()
	}
	if unposted != 0 {
		v.Explained = append(v.Explained, Explained{"Count differences not yet posted", unposted})
	}
	v.Unexplained = v.Difference - unposted
	return v, nil
}

// unposted splits the count differences of [from, to) into valued and unvalued, leaving out what is already posted.
func (s *Service) unposted(ctx context.Context, facilityID string, from, to time.Time) (pending, unvalued []domain.Movement, err error) {
	moves, err := s.inv.CountDifferences(ctx, facilityID, from, to)
	if err != nil {
		return nil, nil, fmt.Errorf("count differences: %w", err)
	}
	ids := make([]string, len(moves))
	for i, m := range moves {
		ids[i] = m.ID
	}
	posted, err := s.store.PostedStock(ctx, facilityID, ids)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range moves {
		switch {
		case posted[m.ID]:
		case m.UnitCost == nil:
			unvalued = append(unvalued, m)
		default:
			pending = append(pending, m)
		}
	}
	return pending, unvalued, nil
}

// UnpostedStock lists the count differences that are not in the books yet.
func (s *Service) UnpostedStock(ctx context.Context, a authctx.Principal, fromS, toS string) (pending, unvalued []domain.Movement, err error) {
	if !canRead(a) {
		return nil, nil, domain.ErrForbidden
	}
	if s.inv == nil {
		return nil, nil, domain.ErrNoPharmacy
	}
	loc := s.location(ctx, a.FacilityID)
	from, to := beginning, s.now().AddDate(1, 0, 0)
	if fromS != "" {
		d, ok := parseDate(fromS, loc)
		if !ok {
			return nil, nil, bad("from", "must be a date, YYYY-MM-DD")
		}
		from = d
	}
	if toS != "" {
		d, ok := parseDate(toS, loc)
		if !ok {
			return nil, nil, bad("to", "must be a date, YYYY-MM-DD")
		}
		to = d.AddDate(0, 0, 1)
	}
	return s.unposted(ctx, a.FacilityID, from, to)
}

// PostStock posts count differences as one entry: losses Dr 5100 Cr 1300, gains Dr 1300 Cr 5100.
func (s *Service) PostStock(ctx context.Context, a authctx.Principal, ids []string) (domain.Entry, error) {
	if !canWrite(a) {
		return domain.Entry{}, domain.ErrForbidden
	}
	if s.inv == nil {
		return domain.Entry{}, domain.ErrNoPharmacy
	}
	if len(ids) == 0 || len(ids) > MaxClaimItems {
		return domain.Entry{}, bad("movement_ids", "give 1 to 200 movements")
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			return domain.Entry{}, bad("movement_ids", "each movement once, with an id")
		}
		seen[id] = true
	}
	loc := s.location(ctx, a.FacilityID)
	now := s.now().UTC()
	moves, err := s.inv.CountDifferences(ctx, a.FacilityID, beginning, now.AddDate(1, 0, 0))
	if err != nil {
		return domain.Entry{}, fmt.Errorf("count differences: %w", err)
	}
	byID := map[string]domain.Movement{}
	for _, m := range moves {
		byID[m.ID] = m
	}
	posted, err := s.store.PostedStock(ctx, a.FacilityID, ids)
	if err != nil {
		return domain.Entry{}, err
	}
	var loss, gain int64
	for _, id := range ids {
		m, ok := byID[id]
		if !ok {
			return domain.Entry{}, bad("movement_ids", "unknown movement "+id)
		}
		if posted[id] {
			return domain.Entry{}, domain.ErrAlreadyPosted
		}
		if m.UnitCost == nil {
			return domain.Entry{}, &domain.ValidationError{Code: "unvalued_movement", Fields: map[string]string{id: "the batch has no unit cost"}}
		}
		if d, ok := parseDate(m.Date, loc); ok {
			if err := s.locked(ctx, a.FacilityID, d.Add(12*time.Hour)); err != nil {
				return domain.Entry{}, err
			}
		}
		if v := m.Value(); v < 0 {
			loss += -v
		} else {
			gain += v
		}
	}
	if err := s.locked(ctx, a.FacilityID, now); err != nil {
		return domain.Entry{}, err
	}
	var lines []domain.Line
	if loss > 0 {
		lines = append(lines, domain.Line{Account: domain.CostMedicines, Debit: loss}, domain.Line{Account: domain.InventoryMeds, Credit: loss})
	}
	if gain > 0 {
		lines = append(lines, domain.Line{Account: domain.InventoryMeds, Debit: gain}, domain.Line{Account: domain.CostMedicines, Credit: gain})
	}
	if len(lines) == 0 {
		return domain.Entry{}, bad("movement_ids", "the movements have no value to post")
	}
	out, err := s.store.PostStock(ctx, a.FacilityID, a.UserID, ids, domain.Entry{At: now, Source: domain.SourceStockCount, Memo: fmt.Sprintf("Stock count differences, %d movements", len(ids)), Lines: lines})
	if err != nil {
		return domain.Entry{}, err
	}
	if err := s.record(ctx, a, "accounting.stock.post", "journal_entry", out.ID, map[string]any{"movements": len(ids), "loss": loss, "gain": gain}); err != nil {
		return domain.Entry{}, err
	}
	return out, nil
}
