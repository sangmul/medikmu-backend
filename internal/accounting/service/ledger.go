package service

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
)

// revenueAccount maps a bill line kind to its revenue account.
func revenueAccount(kind string) string {
	switch kind {
	case "consultation":
		return domain.RevConsult
	case "lab":
		return domain.RevLab
	case "medicine":
		return domain.RevMedicine
	default: // document, other
		return domain.RevOther
	}
}

// moneyAccount is where the patient's payment lands: cash in the till, QRIS and card in clearing.
func moneyAccount(method string) string {
	if method == "cash" {
		return domain.Cash
	}
	return domain.Clearing
}

// BillEntry derives the journal entry of a paid bill on the cash basis, dated at the payment: Dr money for what the patient paid,
// Dr 1200 for the BPJS-covered part, Cr revenue by line kind. The money amount is total minus covered, so the entry always balances.
func BillEntry(b domain.PaidBill) (domain.Entry, bool) {
	total, covered, payable := b.Totals()
	if total == 0 {
		return domain.Entry{}, false
	}
	var lines []domain.Line
	if payable > 0 {
		lines = append(lines, domain.Line{Account: moneyAccount(b.Method), Debit: payable})
	}
	if covered > 0 {
		lines = append(lines, domain.Line{Account: domain.ReceivableBPJS, Debit: covered})
	}
	rev := map[string]int64{}
	for _, l := range b.Lines {
		rev[revenueAccount(l.Kind)] += l.Amount
	}
	codes := make([]string, 0, len(rev))
	for c := range rev {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	for _, c := range codes {
		if rev[c] > 0 {
			lines = append(lines, domain.Line{Account: c, Credit: rev[c]})
		}
	}
	memo := "Payment, bill " + b.Number
	switch b.Method {
	case "cash":
		memo += ", cash"
	case "qris":
		memo += ", QRIS"
	case "debit_card":
		memo += ", card"
	case "bpjs":
		memo += ", BPJS"
	}
	return domain.Entry{ID: "bill:" + b.ID, At: b.PaidAt, Source: domain.SourceVisitBills, Ref: b.Number, Memo: memo, Auto: true, Lines: lines}, true
}

// Fees is the payment fee of a day: QRIS 0.7 % and card 1.5 %, rounded to the rupiah (half up, integer arithmetic).
func Fees(qris, card int64) int64 {
	return (qris*domain.QRISRatePermille + card*domain.CardRatePermille + 500) / 1000
}

// DayCloseEntry posts a closed day: payment fees (Dr 5200, Cr 1110) and the cash difference (short: Dr 5900 Cr 1100; over: Dr 1100 Cr 5900).
func DayCloseEntry(c domain.DayClose, at time.Time) (domain.Entry, bool) {
	var lines []domain.Line
	if c.Fees > 0 {
		lines = append(lines, domain.Line{Account: domain.PaymentFees, Debit: c.Fees}, domain.Line{Account: domain.Clearing, Credit: c.Fees})
	}
	switch {
	case c.Difference < 0:
		lines = append(lines, domain.Line{Account: domain.CashShortOver, Debit: -c.Difference}, domain.Line{Account: domain.Cash, Credit: -c.Difference})
	case c.Difference > 0:
		lines = append(lines, domain.Line{Account: domain.Cash, Debit: c.Difference}, domain.Line{Account: domain.CashShortOver, Credit: c.Difference})
	}
	if len(lines) == 0 {
		return domain.Entry{}, false
	}
	return domain.Entry{ID: "close:" + c.ID, At: at, Source: domain.SourceDayClose, Ref: c.Date, Memo: "Day close " + c.Date, Auto: true, Lines: lines}, true
}

// ClaimPaidEntry posts a paid claim: Dr 1120 bank, Cr 1200 receivable.
func ClaimPaidEntry(c domain.Claim) (domain.Entry, bool) {
	if c.PaidAt == nil || c.Total == 0 {
		return domain.Entry{}, false
	}
	return domain.Entry{ID: "claim:" + c.ID, At: *c.PaidAt, Source: domain.SourceBPJSClaims, Ref: c.Number, Memo: "BPJS claim " + c.Number + " paid", Auto: true,
		Lines: []domain.Line{{Account: domain.Bank, Debit: c.Total}, {Account: domain.ReceivableBPJS, Credit: c.Total}}}, true
}

// Reversal swaps the debits and credits of e into a new entry dated at.
func Reversal(e domain.Entry, at time.Time) domain.Entry {
	lines := make([]domain.Line, len(e.Lines))
	for i, l := range e.Lines {
		lines[i] = domain.Line{Account: l.Account, Debit: l.Credit, Credit: l.Debit}
	}
	return domain.Entry{At: at, Source: domain.SourceManual, Ref: e.Ref, Memo: "Reversal of " + e.Memo, Reverses: e.ID, Lines: lines}
}

// CheckManual validates a manual entry: memo, reference, at least two lines on known accounts, one side per line, whole rupiah,
// debits equal credits. The error is nil for a valid entry.
func CheckManual(e domain.Entry) *domain.ValidationError {
	fields := map[string]string{}
	memo := strings.TrimSpace(e.Memo)
	if n := len([]rune(memo)); n < domain.MinMemo || n > domain.MaxMemo {
		fields["memo"] = "must be 3 to 200 characters"
	}
	if len([]rune(e.Ref)) > domain.MaxRef {
		fields["ref"] = "must be at most 60 characters"
	}
	if len(e.Lines) < 2 {
		fields["lines"] = "at least two lines"
	}
	var d, c int64
	for _, l := range e.Lines {
		if _, ok := domain.AccountByCode(l.Account); !ok {
			fields["lines"] = "unknown account " + l.Account
			break
		}
		if l.Debit < 0 || l.Credit < 0 || l.Debit > domain.MaxEntryAmount || l.Credit > domain.MaxEntryAmount {
			fields["lines"] = "amounts must be whole rupiah, not negative"
			break
		}
		if l.Debit > 0 && l.Credit > 0 {
			fields["lines"] = "a line is a debit or a credit, not both"
			break
		}
		if l.Debit == 0 && l.Credit == 0 {
			fields["lines"] = "a line needs an amount"
			break
		}
		d += l.Debit
		c += l.Credit
	}
	if len(fields) == 0 && d != c {
		return &domain.ValidationError{Code: "entry_unbalanced", Fields: map[string]string{"debit": itoa(d), "credit": itoa(c)}}
	}
	if len(fields) > 0 {
		return &domain.ValidationError{Fields: fields}
	}
	return nil
}

func itoa(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
		if n == 0 {
			break
		}
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// Balances is the net amount per account over a set of entries: debit minus credit.
func Balances(entries []domain.Entry) map[string]int64 {
	out := map[string]int64{}
	for _, e := range entries {
		for _, l := range e.Lines {
			out[l.Account] += l.Debit - l.Credit
		}
	}
	return out
}

// ReportLine is one account of a report.
type ReportLine struct {
	Code, Name string
	Amount     int64
}

// PnL is the profit and loss of a set of entries.
type PnL struct {
	Revenue                         []ReportLine
	TotalRevenue, Cost, GrossProfit int64
	Margin                          *float64
	Expenses                        []ReportLine
	TotalExpenses, NetProfit        int64
}

// ProfitAndLoss computes the report from the entries of the range. Only non-zero accounts are listed; cost is account 5100.
func ProfitAndLoss(entries []domain.Entry) PnL {
	bal := Balances(entries)
	var p PnL
	for _, a := range domain.Accounts {
		n := bal[a.Code]
		switch a.Type {
		case domain.TypeRevenue:
			if n != 0 {
				p.Revenue = append(p.Revenue, ReportLine{a.Code, a.Name, -n})
				p.TotalRevenue += -n
			}
		case domain.TypeExpense:
			if a.Code == domain.CostMedicines {
				p.Cost = n
			} else if n != 0 {
				p.Expenses = append(p.Expenses, ReportLine{a.Code, a.Name, n})
				p.TotalExpenses += n
			}
		}
	}
	p.GrossProfit = p.TotalRevenue - p.Cost
	if p.TotalRevenue != 0 {
		m := math.Round(float64(p.GrossProfit)/float64(p.TotalRevenue)*1000) / 1000
		p.Margin = &m
	}
	p.NetProfit = p.GrossProfit - p.TotalExpenses
	return p
}

// Sheet is the balance sheet of a set of entries.
type Sheet struct {
	Assets, Liabilities, Equity                []ReportLine
	TotalAssets, TotalLiabilities, TotalEquity int64
	Balanced                                   bool
}

// BalanceSheet computes the sheet from every entry up to the date. Equity carries the profit to date as "P&L".
func BalanceSheet(entries []domain.Entry) Sheet {
	bal := Balances(entries)
	var s Sheet
	var profit int64
	for _, a := range domain.Accounts {
		n := bal[a.Code]
		switch a.Type {
		case domain.TypeAsset:
			if n != 0 {
				s.Assets = append(s.Assets, ReportLine{a.Code, a.Name, n})
				s.TotalAssets += n
			}
		case domain.TypeLiability:
			if n != 0 {
				s.Liabilities = append(s.Liabilities, ReportLine{a.Code, a.Name, -n})
				s.TotalLiabilities += -n
			}
		case domain.TypeEquity:
			if n != 0 {
				s.Equity = append(s.Equity, ReportLine{a.Code, a.Name, -n})
				s.TotalEquity += -n
			}
		default: // revenue and expense roll into the profit to date
			profit += -n
		}
	}
	if profit != 0 {
		s.Equity = append(s.Equity, ReportLine{"P&L", "Profit to date", profit})
		s.TotalEquity += profit
	}
	s.Balanced = s.TotalAssets == s.TotalLiabilities+s.TotalEquity
	return s
}
