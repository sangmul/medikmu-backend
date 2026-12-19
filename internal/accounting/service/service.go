// Package service holds the accounting use cases. Authorization is checked here: the clinic manager (admin) writes, finance reads.
package service

import (
	"context"
	"encoding/base64"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Service is the accounting service.
type Service struct {
	store  domain.Store
	bills  domain.Bills
	audit  audit.Recorder
	feeds  []domain.Feed
	locks  domain.Locks
	inv    domain.Inventory
	taxKey []byte
	now    func() time.Time
}

// Option configures a Service.
type Option func(*Service)

// WithFeeds adds the derived entries of other modules (pharmacy, doctor payouts, tax).
func WithFeeds(f ...domain.Feed) Option { return func(s *Service) { s.feeds = append(s.feeds, f...) } }

// WithInventory plugs in the pharmacy inventory (stock value, count differences, controlled-drugs book). Without it the facility has none.
func WithInventory(i domain.Inventory) Option { return func(s *Service) { s.inv = i } }

// WithTaxIDKey sets the 32-byte key that seals doctors' tax IDs. Without it tax IDs cannot be stored or read.
func WithTaxIDKey(key []byte) Option { return func(s *Service) { s.taxKey = key } }

// WithLocks replaces the month lock (by default the stored month closes decide).
func WithLocks(l domain.Locks) Option { return func(s *Service) { s.locks = l } }

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New returns a Service.
func New(store domain.Store, bills domain.Bills, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, bills: bills, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

// beginning is "the start of the books" for cumulative reports.
var beginning = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

func canRead(a authctx.Principal) bool {
	return a.HasFacility() && (a.Role == domain.RoleAdmin || a.Role == domain.RoleFinance)
}
func canWrite(a authctx.Principal) bool { return a.HasFacility() && a.Role == domain.RoleAdmin }

func (s *Service) location(ctx context.Context, facilityID string) *time.Location {
	name, err := s.store.Timezone(ctx, facilityID)
	if err == nil {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc
		}
	}
	return time.FixedZone("WIB", 7*3600)
}

func (s *Service) record(ctx context.Context, a authctx.Principal, action, resource, id string, meta map[string]any) error {
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, Action: action, Resource: resource, ResourceID: id, Metadata: meta}); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func parseDate(v string, loc *time.Location) (time.Time, bool) {
	t, err := time.ParseInLocation(domain.DateLayout, v, loc)
	return t, err == nil && t.Format(domain.DateLayout) == v
}

func bad(field, msg string) *domain.ValidationError {
	return &domain.ValidationError{Fields: map[string]string{field: msg}}
}

// rng parses an inclusive date range into [from, to) instants in the facility zone.
func rng(fromS, toS string, loc *time.Location) (time.Time, time.Time, error) {
	from, ok := parseDate(fromS, loc)
	if !ok {
		return time.Time{}, time.Time{}, bad("from", "must be a date, YYYY-MM-DD")
	}
	toDay, ok := parseDate(toS, loc)
	if !ok {
		return time.Time{}, time.Time{}, bad("to", "must be a date, YYYY-MM-DD")
	}
	if toDay.Before(from) {
		return time.Time{}, time.Time{}, bad("to", "must not be before from")
	}
	if toDay.Sub(from) > (domain.MaxRangeDays-1)*24*time.Hour+2*time.Hour {
		return time.Time{}, time.Time{}, bad("to", "the range is at most 366 days")
	}
	return from, toDay.AddDate(0, 0, 1), nil
}

func (s *Service) locked(ctx context.Context, facilityID string, at time.Time) error {
	var l bool
	var err error
	if s.locks != nil {
		l, err = s.locks.Locked(ctx, facilityID, at)
	} else {
		l, err = s.store.Locked(ctx, facilityID, at)
	}
	if err != nil {
		return fmt.Errorf("month lock: %w", err)
	}
	if l {
		return domain.ErrMonthLocked
	}
	return nil
}

// Accounts returns the chart of accounts.
func (s *Service) Accounts(a authctx.Principal) ([]domain.Account, error) {
	if !canRead(a) {
		return nil, domain.ErrForbidden
	}
	return domain.Accounts, nil
}

// entries returns every journal entry with at in [from, to): derived from paid bills, closed days and paid claims, the feeds of
// other modules, and the stored manual entries. Nothing is written.
func (s *Service) entries(ctx context.Context, facilityID string, from, to time.Time, loc *time.Location) ([]domain.Entry, error) {
	var out []domain.Entry
	bills, err := s.bills.PaidBetween(ctx, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("paid bills: %w", err)
	}
	for _, b := range bills {
		if e, ok := BillEntry(b); ok {
			out = append(out, e)
		}
	}
	closes, err := s.store.DayClosesBetween(ctx, facilityID, from.In(loc).AddDate(0, 0, -1).Format(domain.DateLayout), to.In(loc).Format(domain.DateLayout), "", 100000)
	if err != nil {
		return nil, fmt.Errorf("day closes: %w", err)
	}
	for _, c := range closes {
		if e, ok := DayCloseEntry(c, closeAt(c.Date, loc)); ok {
			out = append(out, e)
		}
	}
	claims, err := s.store.ClaimsPaidBetween(ctx, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("paid claims: %w", err)
	}
	for _, c := range claims {
		if e, ok := ClaimPaidEntry(c); ok {
			out = append(out, e)
		}
	}
	payouts, err := s.store.PayoutsTouching(ctx, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("payouts: %w", err)
	}
	for _, p := range payouts {
		out = append(out, PayoutEntries(p)...)
	}
	taxPays, err := s.store.TaxPaymentsBetween(ctx, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("tax payments: %w", err)
	}
	for _, p := range taxPays {
		out = append(out, TaxPaymentEntry(p))
	}
	manual, err := s.store.ManualBetween(ctx, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("manual entries: %w", err)
	}
	out = append(out, manual...)
	for _, f := range s.feeds {
		fe, err := f.Entries(ctx, facilityID, from, to)
		if err != nil {
			return nil, fmt.Errorf("journal feed: %w", err)
		}
		out = append(out, fe...)
	}
	kept := out[:0]
	for _, e := range out {
		if !e.At.Before(from) && e.At.Before(to) {
			kept = append(kept, e)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if !kept[i].At.Equal(kept[j].At) {
			return kept[i].At.After(kept[j].At)
		}
		return kept[i].ID > kept[j].ID
	})
	return kept, nil
}

// closeAt is the instant a closed day posts: the last second of that day in the facility zone.
func closeAt(date string, loc *time.Location) time.Time {
	d, _ := time.ParseInLocation(domain.DateLayout, date, loc)
	return d.AddDate(0, 0, 1).Add(-time.Second)
}

// JournalQuery selects journal entries.
type JournalQuery struct {
	From, To, Source, Account, Q, Cursor string
	Limit                                int
}

// JournalPage is a page of entries with the totals of every matching entry.
type JournalPage struct {
	Entries       []domain.Entry
	NextCursor    string
	Debit, Credit int64
}

// Journal lists the entries of a date range.
func (s *Service) Journal(ctx context.Context, a authctx.Principal, q JournalQuery) (JournalPage, error) {
	if !canRead(a) {
		return JournalPage{}, domain.ErrForbidden
	}
	loc := s.location(ctx, a.FacilityID)
	from, to, err := rng(q.From, q.To, loc)
	if err != nil {
		return JournalPage{}, err
	}
	if q.Source != "" {
		ok := false
		for _, v := range domain.Sources {
			ok = ok || v == q.Source
		}
		if !ok {
			return JournalPage{}, bad("source", "unknown source")
		}
	}
	if q.Account != "" {
		if _, ok := domain.AccountByCode(q.Account); !ok {
			return JournalPage{}, bad("account", "unknown account")
		}
	}
	limit := q.Limit
	if limit == 0 {
		limit = domain.DefaultLimit
	}
	if limit < 1 || limit > domain.MaxLimit {
		return JournalPage{}, bad("limit", "must be 1 to 200")
	}
	var curAt int64
	var curID string
	if q.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(q.Cursor)
		parts := strings.SplitN(string(raw), "|", 2)
		if err != nil || len(parts) != 2 {
			return JournalPage{}, domain.ErrInvalidCursor
		}
		curAt, err = strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return JournalPage{}, domain.ErrInvalidCursor
		}
		curID = parts[1]
	}
	all, err := s.entries(ctx, a.FacilityID, from, to, loc)
	if err != nil {
		return JournalPage{}, err
	}
	needle := strings.ToLower(strings.TrimSpace(q.Q))
	var page JournalPage
	page.Entries = []domain.Entry{}
	for _, e := range all {
		if q.Source != "" && e.Source != q.Source {
			continue
		}
		if q.Account != "" {
			has := false
			for _, l := range e.Lines {
				has = has || l.Account == q.Account
			}
			if !has {
				continue
			}
		}
		if needle != "" && !strings.Contains(strings.ToLower(e.Memo), needle) && !strings.Contains(strings.ToLower(e.Ref), needle) {
			continue
		}
		d, c := e.Sums()
		page.Debit += d
		page.Credit += c
		if q.Cursor != "" {
			n := e.At.UnixNano()
			if n > curAt || (n == curAt && e.ID >= curID) {
				continue
			}
		}
		if len(page.Entries) < limit {
			page.Entries = append(page.Entries, e)
		} else if page.NextCursor == "" {
			last := page.Entries[len(page.Entries)-1]
			page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(last.At.UnixNano(), 10) + "|" + last.ID))
		}
	}
	return page, nil
}

// EntryInput is a manual entry.
type EntryInput struct {
	At   *time.Time
	Memo string
	Ref  string
	Line []domain.Line
}

// CreateEntry posts a manual entry.
func (s *Service) CreateEntry(ctx context.Context, a authctx.Principal, in EntryInput) (domain.Entry, error) {
	if !canWrite(a) {
		return domain.Entry{}, domain.ErrForbidden
	}
	at := s.now().UTC()
	if in.At != nil {
		at = in.At.UTC()
	}
	e := domain.Entry{At: at, Source: domain.SourceManual, Memo: strings.TrimSpace(in.Memo), Ref: strings.TrimSpace(in.Ref), Lines: in.Line}
	if ve := CheckManual(e); ve != nil {
		return domain.Entry{}, ve
	}
	if err := s.locked(ctx, a.FacilityID, at); err != nil {
		return domain.Entry{}, err
	}
	out, err := s.store.CreateEntry(ctx, a.FacilityID, a.UserID, e)
	if err != nil {
		return domain.Entry{}, err
	}
	d, _ := out.Sums()
	if err := s.record(ctx, a, "accounting.entry.create", "journal_entry", out.ID, map[string]any{"amount": d}); err != nil {
		return domain.Entry{}, err
	}
	return out, nil
}

// find returns the entry with the given id.
func (s *Service) find(ctx context.Context, facilityID, id string) (domain.Entry, error) {
	kind, rest, ok := strings.Cut(id, ":")
	if !ok || rest == "" {
		return domain.Entry{}, domain.ErrEntryNotFound
	}
	switch kind {
	case "manual":
		return s.store.ManualEntry(ctx, facilityID, rest)
	case "bill":
		bs, err := s.bills.PaidByIDs(ctx, facilityID, []string{rest})
		if err != nil {
			return domain.Entry{}, err
		}
		if len(bs) == 1 {
			if e, ok := BillEntry(bs[0]); ok {
				return e, nil
			}
		}
		return domain.Entry{}, domain.ErrEntryNotFound
	}
	loc := s.location(ctx, facilityID)
	all, err := s.entries(ctx, facilityID, beginning, s.now().AddDate(1, 0, 0), loc)
	if err != nil {
		return domain.Entry{}, err
	}
	for _, e := range all {
		if e.ID == id {
			return e, nil
		}
	}
	return domain.Entry{}, domain.ErrEntryNotFound
}

// Reverse posts the swapped copy of an entry, dated now. An entry is reversed once.
func (s *Service) Reverse(ctx context.Context, a authctx.Principal, id string) (domain.Entry, error) {
	if !canWrite(a) {
		return domain.Entry{}, domain.ErrForbidden
	}
	target, err := s.find(ctx, a.FacilityID, id)
	if err != nil {
		return domain.Entry{}, err
	}
	done, err := s.store.IsReversed(ctx, a.FacilityID, target.ID)
	if err != nil {
		return domain.Entry{}, err
	}
	if done {
		return domain.Entry{}, domain.ErrAlreadyReversed
	}
	now := s.now().UTC()
	if err := s.locked(ctx, a.FacilityID, now); err != nil {
		return domain.Entry{}, err
	}
	out, err := s.store.CreateEntry(ctx, a.FacilityID, a.UserID, Reversal(target, now))
	if err != nil {
		return domain.Entry{}, err
	}
	d, _ := out.Sums()
	if err := s.record(ctx, a, "accounting.entry.reverse", "journal_entry", out.ID, map[string]any{"reverses": target.ID, "amount": d}); err != nil {
		return domain.Entry{}, err
	}
	return out, nil
}

// ProfitAndLoss computes the report of a date range.
func (s *Service) ProfitAndLoss(ctx context.Context, a authctx.Principal, fromS, toS string) (PnL, string, string, error) {
	if !canRead(a) {
		return PnL{}, "", "", domain.ErrForbidden
	}
	loc := s.location(ctx, a.FacilityID)
	from, to, err := rng(fromS, toS, loc)
	if err != nil {
		return PnL{}, "", "", err
	}
	es, err := s.entries(ctx, a.FacilityID, from, to, loc)
	if err != nil {
		return PnL{}, "", "", err
	}
	return ProfitAndLoss(es), fromS, toS, nil
}

// BalanceSheet computes the sheet as of a date (default today).
func (s *Service) BalanceSheet(ctx context.Context, a authctx.Principal, asOf string) (Sheet, string, error) {
	if !canRead(a) {
		return Sheet{}, "", domain.ErrForbidden
	}
	loc := s.location(ctx, a.FacilityID)
	if asOf == "" {
		asOf = s.now().In(loc).Format(domain.DateLayout)
	}
	day, ok := parseDate(asOf, loc)
	if !ok {
		return Sheet{}, "", bad("as_of", "must be a date, YYYY-MM-DD")
	}
	es, err := s.entries(ctx, a.FacilityID, beginning, day.AddDate(0, 0, 1), loc)
	if err != nil {
		return Sheet{}, "", err
	}
	return BalanceSheet(es), asOf, nil
}

// Overview is the card data of the accounting overview.
type Overview struct {
	From, To                         string
	SalesPerDay                      []DaySales
	Cash, QRIS, Card, Insurers       int64
	ReceivableBPJS, CashOnHand, Bank int64
	OpenBills                        int
}

// DaySales is the sales of one day.
type DaySales struct {
	Date  string
	Total int64
}

// Overview computes the cards for the last days (7, 30 or 90) up to today.
func (s *Service) Overview(ctx context.Context, a authctx.Principal, days int) (Overview, error) {
	if !canRead(a) {
		return Overview{}, domain.ErrForbidden
	}
	if days == 0 {
		days = 30
	}
	if days != 7 && days != 30 && days != 90 {
		return Overview{}, bad("days", "must be 7, 30 or 90")
	}
	loc := s.location(ctx, a.FacilityID)
	now := s.now().In(loc)
	today, _ := parseDate(now.Format(domain.DateLayout), loc)
	start := today.AddDate(0, 0, -(days - 1))
	end := today.AddDate(0, 0, 1)
	all, err := s.entries(ctx, a.FacilityID, beginning, end, loc)
	if err != nil {
		return Overview{}, err
	}
	o := Overview{From: start.Format(domain.DateLayout), To: today.Format(domain.DateLayout)}
	bal := Balances(all)
	o.ReceivableBPJS, o.CashOnHand, o.Bank = bal[domain.ReceivableBPJS], bal[domain.Cash], bal[domain.Bank]
	perDay := map[string]int64{}
	for _, e := range all {
		if e.At.Before(start) {
			continue
		}
		var rev int64
		for _, l := range e.Lines {
			if a, ok := domain.AccountByCode(l.Account); ok && a.Type == domain.TypeRevenue {
				rev += l.Credit - l.Debit
			}
		}
		perDay[e.At.In(loc).Format(domain.DateLayout)] += rev
	}
	for d := start; d.Before(end); d = d.AddDate(0, 0, 1) {
		k := d.Format(domain.DateLayout)
		o.SalesPerDay = append(o.SalesPerDay, DaySales{Date: k, Total: perDay[k]})
	}
	bills, err := s.bills.PaidBetween(ctx, a.FacilityID, start, end)
	if err != nil {
		return Overview{}, err
	}
	for _, b := range bills {
		_, covered, payable := b.Totals()
		o.Insurers += covered
		switch b.Method {
		case "cash":
			o.Cash += payable
		case "qris":
			o.QRIS += payable
		case "debit_card":
			o.Card += payable
		}
	}
	if o.OpenBills, err = s.bills.OpenCount(ctx, a.FacilityID); err != nil {
		return Overview{}, err
	}
	return o, nil
}
