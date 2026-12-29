package service

import (
	"regexp"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
)

// procedurePattern marks the "other" bill lines that are procedures. It is a stop-gap until a bill line carries an explicit flag.
var procedurePattern = regexp.MustCompile(`(?i)injection|inject|vaccin|immuni|procedure|suture|dressing|nebuli|infus`)

// pct returns amount x basis points / 10000, rounded half up, in integer arithmetic.
func pct(amount int64, bp int) int64 { return (amount*int64(bp) + 5000) / 10000 }

// EarnVisit is one paid bill's part of a doctor's earnings.
type EarnVisit struct {
	BillID, Number, Patient, Date, What string
	Consult, Procedure, Share           int64
}

// Earned is a doctor's earnings for a month computed from paid bills.
type Earned struct {
	Visits                        []EarnVisit
	ConsultCount, ProcedureCount  int
	ConsultPaid, ConsultShare     int64
	ProcedurePaid, ProcedureShare int64
	Earned, Tax, Net              int64
}

// EarningsFor computes what the doctor earned from the bills paid in [start, end): only the doctor's own bills, BPJS-covered lines skipped,
// consultation lines at the consultation share, procedure-looking "other" lines at the procedure share, each rounded half up; the tax is an
// estimate of the earned amount.
func EarningsFor(bills []domain.PaidBill, doctorID string, loc *time.Location, start, end time.Time, r domain.PayRules) Earned {
	var out Earned
	for _, b := range bills {
		if b.DoctorID != doctorID || b.PaidAt.Before(start) || !b.PaidAt.Before(end) {
			continue
		}
		var v EarnVisit
		var what []string
		for _, l := range b.Lines {
			if l.Covered {
				continue
			}
			switch {
			case l.Kind == "consultation":
				v.Consult += pct(l.Amount, r.ConsultBP)
				out.ConsultCount++
				out.ConsultPaid += l.Amount
				what = append(what, l.Label)
			case l.Kind == "other" && procedurePattern.MatchString(l.Label):
				v.Procedure += pct(l.Amount, r.ProcedureBP)
				out.ProcedureCount++
				out.ProcedurePaid += l.Amount
				what = append(what, l.Label)
			}
		}
		if v.Consult == 0 && v.Procedure == 0 && len(what) == 0 {
			continue
		}
		v.BillID, v.Number, v.Patient, v.Date = b.ID, b.Number, b.PatientName, b.PaidAt.In(loc).Format(domain.DateLayout)
		v.What, v.Share = strings.Join(what, " + "), v.Consult+v.Procedure
		out.ConsultShare += v.Consult
		out.ProcedureShare += v.Procedure
		out.Visits = append(out.Visits, v)
	}
	out.Earned = out.ConsultShare + out.ProcedureShare
	out.Tax = pct(out.Earned, r.TaxBP)
	out.Net = out.Earned - out.Tax
	return out
}

// PayoutEntries are the journal entries of a payout: set aside (Dr 5400, Cr 2200) and, once paid, the payment
// (Dr 2200 for the earned amount, Cr 2300 for the tax held back, Cr 1120 for the net).
func PayoutEntries(p domain.Payout) []domain.Entry {
	ref := p.Month + " " + p.DoctorName
	out := []domain.Entry{{ID: "payout:" + p.ID + ":accrued", At: p.AccruedAt, Source: domain.SourceDoctorPay, Ref: p.Month, Memo: "Doctor fees set aside, " + ref, Auto: true,
		Lines: []domain.Line{{Account: domain.DoctorFees, Debit: p.Earned}, {Account: domain.DoctorPayable, Credit: p.Earned}}}}
	if p.PaidAt != nil {
		lines := []domain.Line{{Account: domain.DoctorPayable, Debit: p.Earned}}
		if p.Tax > 0 {
			lines = append(lines, domain.Line{Account: domain.TaxPayable, Credit: p.Tax})
		}
		if p.Net > 0 {
			lines = append(lines, domain.Line{Account: domain.Bank, Credit: p.Net})
		}
		out = append(out, domain.Entry{ID: "payout:" + p.ID + ":paid", At: *p.PaidAt, Source: domain.SourceDoctorPay, Ref: p.Month, Memo: "Doctor fees paid, " + ref, Auto: true, Lines: lines})
	}
	return out
}
