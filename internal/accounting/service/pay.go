package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var (
	digitRun = regexp.MustCompile(`\d{9,}`)
	uuidRe   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func isDoctor(a authctx.Principal) bool { return a.HasFacility() && a.Role == domain.RoleDoctor }

// PayRules returns the saved rules, or the defaults when none were saved.
func (s *Service) PayRules(ctx context.Context, a authctx.Principal) (domain.PayRules, error) {
	if !canRead(a) {
		return domain.PayRules{}, domain.ErrForbidden
	}
	return s.rules(ctx, a.FacilityID)
}

func (s *Service) rules(ctx context.Context, facilityID string) (domain.PayRules, error) {
	r, ok, err := s.store.PayRules(ctx, facilityID)
	if err != nil {
		return domain.PayRules{}, err
	}
	if !ok {
		return domain.DefaultPayRules(), nil
	}
	return r, nil
}

// PayRulesInput are the rules as the client sends them: percentages with at most two decimals.
type PayRulesInput struct {
	ConsultShare, ProcedureShare, TaxRate float64
	PayoutDay                             int
	Bank                                  map[string]string
}

// bp converts a percentage with at most two decimals to basis points.
func bp(v float64) (int, bool) {
	x := v * 100
	r := math.Round(x)
	return int(r), math.Abs(x-r) < 1e-6
}

// UpdatePayRules validates and saves the rules.
func (s *Service) UpdatePayRules(ctx context.Context, a authctx.Principal, in PayRulesInput) (domain.PayRules, error) {
	if !canWrite(a) {
		return domain.PayRules{}, domain.ErrForbidden
	}
	fields := map[string]string{}
	var r domain.PayRules
	var ok bool
	if r.ConsultBP, ok = bp(in.ConsultShare); !ok || in.ConsultShare < 0 || in.ConsultShare > 100 {
		fields["consult_share"] = "must be 0 to 100 with at most 2 decimals"
	}
	if r.ProcedureBP, ok = bp(in.ProcedureShare); !ok || in.ProcedureShare < 0 || in.ProcedureShare > 100 {
		fields["procedure_share"] = "must be 0 to 100 with at most 2 decimals"
	}
	if r.TaxBP, ok = bp(in.TaxRate); !ok || in.TaxRate < 0 || in.TaxRate > 50 {
		fields["tax_rate"] = "must be 0 to 50 with at most 2 decimals"
	}
	if in.PayoutDay < 1 || in.PayoutDay > 28 {
		fields["payout_day"] = "must be 1 to 28"
	}
	r.PayoutDay = in.PayoutDay
	r.Bank = map[string]string{}
	for id, text := range in.Bank {
		key := "bank." + id
		text = strings.TrimSpace(text)
		switch {
		case !uuidRe.MatchString(id):
			fields[key] = "the key must be a doctor's user id"
		case len([]rune(text)) > 60:
			fields[key] = "must be at most 60 characters"
		case digitRun.MatchString(strings.NewReplacer(" ", "", "-", "", ".", "").Replace(text)):
			fields[key] = "Do not type a full account number. Write the bank and the last 4 digits."
		default:
			if _, err := s.store.DoctorName(ctx, a.FacilityID, id); err != nil {
				if errors.Is(err, domain.ErrUserNotFound) {
					fields[key] = "not a doctor of this facility"
					continue
				}
				return domain.PayRules{}, err
			}
			if text != "" {
				r.Bank[id] = text
			}
		}
	}
	if len(fields) > 0 {
		return domain.PayRules{}, &domain.ValidationError{Fields: fields}
	}
	out, err := s.store.SavePayRules(ctx, a.FacilityID, a.UserID, r)
	if err != nil {
		return domain.PayRules{}, err
	}
	if err := s.record(ctx, a, "accounting.payrules.update", "pay_rules", a.FacilityID, map[string]any{
		"consult_bp": r.ConsultBP, "procedure_bp": r.ProcedureBP, "tax_bp": r.TaxBP, "payout_day": r.PayoutDay, "bank_entries": len(r.Bank)}); err != nil {
		return domain.PayRules{}, err
	}
	return out, nil
}

// scope resolves which doctor the caller may look at. all is true for the all-doctors summary (staff roles with no doctor_id).
func scope(a authctx.Principal, param string) (doctorID string, all bool, err error) {
	switch {
	case isDoctor(a):
		if param == "" {
			return "", false, bad("doctor_id", "required")
		}
		if param != "me" && param != a.UserID {
			return "", false, domain.ErrForbidden
		}
		return a.UserID, false, nil
	case canRead(a):
		if param == "" {
			return "", true, nil
		}
		if param == "me" {
			return a.UserID, false, nil
		}
		return param, false, nil
	}
	return "", false, domain.ErrForbidden
}

// DoctorEarnings is one doctor's month.
type DoctorEarnings struct {
	DoctorID, DoctorName, Month string
	Rules                       domain.PayRules
	Earned
	Payout     *domain.Payout
	PayoutDate string
}

// SummaryRow is one doctor in the all-doctors summary.
type SummaryRow struct {
	DoctorID, DoctorName string
	Earned, Tax, Net     int64
	Status               string
}

// EarningsResult is either one doctor or the summary.
type EarningsResult struct {
	One     *DoctorEarnings
	Month   string
	Summary []SummaryRow
}

func (s *Service) earningsOf(ctx context.Context, facilityID, month string, loc *time.Location, start, end time.Time, bills []domain.PaidBill, doc domain.Doctor, rules domain.PayRules) (DoctorEarnings, error) {
	e := EarningsFor(bills, doc.ID, loc, start, end, rules)
	out := DoctorEarnings{DoctorID: doc.ID, DoctorName: doc.Name, Month: month, Rules: rules, Earned: e}
	if e.Visits == nil {
		out.Visits = []EarnVisit{}
	}
	p, err := s.store.PayoutFor(ctx, facilityID, doc.ID, month)
	if err != nil {
		return DoctorEarnings{}, err
	}
	if p != nil { // set aside: the payout is the record
		out.Payout = p
		out.Earned.Earned, out.Tax, out.Net = p.Earned, p.Tax, p.Net
	}
	out.PayoutDate = end.AddDate(0, 0, rules.PayoutDay-1).Format(domain.DateLayout)
	return out, nil
}

// Earnings returns one doctor's earnings for a month, or the all-doctors summary for staff without a doctor_id.
func (s *Service) Earnings(ctx context.Context, a authctx.Principal, month, doctorParam string) (EarningsResult, error) {
	id, all, err := scope(a, doctorParam)
	if err != nil {
		return EarningsResult{}, err
	}
	loc := s.location(ctx, a.FacilityID)
	start, end, err := parseMonth(month, loc)
	if err != nil {
		return EarningsResult{}, err
	}
	rules, err := s.rules(ctx, a.FacilityID)
	if err != nil {
		return EarningsResult{}, err
	}
	bills, err := s.bills.PaidBetween(ctx, a.FacilityID, start, end)
	if err != nil {
		return EarningsResult{}, fmt.Errorf("earnings bills: %w", err)
	}
	if all {
		docs, err := s.store.Doctors(ctx, a.FacilityID)
		if err != nil {
			return EarningsResult{}, err
		}
		res := EarningsResult{Month: month, Summary: []SummaryRow{}}
		for _, d := range docs {
			e, err := s.earningsOf(ctx, a.FacilityID, month, loc, start, end, bills, d, rules)
			if err != nil {
				return EarningsResult{}, err
			}
			status := "none"
			if e.Payout != nil {
				status = domain.PayoutSetAside
				if e.Payout.PaidAt != nil {
					status = domain.PayoutPaid
				}
			}
			res.Summary = append(res.Summary, SummaryRow{DoctorID: d.ID, DoctorName: d.Name, Earned: e.Earned.Earned, Tax: e.Tax, Net: e.Net, Status: status})
		}
		return res, nil
	}
	name, err := s.store.DoctorName(ctx, a.FacilityID, id)
	if err != nil {
		return EarningsResult{}, err
	}
	e, err := s.earningsOf(ctx, a.FacilityID, month, loc, start, end, bills, domain.Doctor{ID: id, Name: name}, rules)
	if err != nil {
		return EarningsResult{}, err
	}
	return EarningsResult{One: &e, Month: month}, nil
}

// csvCell neutralises spreadsheet formulas in text.
func csvCell(v string) string {
	if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
		return "'" + v
	}
	return v
}

func rp(n int64) string { return strconv.FormatInt(n, 10) }

func pctText(b int) string {
	if b%100 == 0 {
		return strconv.Itoa(b/100) + "%"
	}
	return strconv.FormatFloat(float64(b)/100, 'f', 2, 64) + "%"
}

// Statement builds the doctor's monthly statement as CSV (with a byte-order mark) and audits the export: it names patients.
func (s *Service) Statement(ctx context.Context, a authctx.Principal, month, doctorParam string) ([]byte, string, error) {
	id, all, err := scope(a, doctorParam)
	if err != nil {
		return nil, "", err
	}
	if all {
		return nil, "", bad("doctor_id", "required")
	}
	res, err := s.Earnings(ctx, a, month, id)
	if err != nil {
		return nil, "", err
	}
	e := res.One
	start, _, _ := parseMonth(month, s.location(ctx, a.FacilityID))
	var buf bytes.Buffer
	buf.WriteString("\ufeff")
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{"Doctor", csvCell(e.DoctorName)})
	_ = w.Write([]string{"Month", start.Month().String() + " " + strconv.Itoa(start.Year())})
	_ = w.Write([]string{"Consultation share", pctText(e.Rules.ConsultBP)})
	_ = w.Write([]string{"Procedure share", pctText(e.Rules.ProcedureBP)})
	_ = w.Write([]string{"Tax rate (estimate)", pctText(e.Rules.TaxBP)})
	_ = w.Write([]string{"Payout date", e.PayoutDate})
	_ = w.Write(nil)
	_ = w.Write([]string{"Date", "Bill", "Patient", "What", "Consultation share", "Procedure share", "Your share"})
	for _, v := range e.Visits {
		_ = w.Write([]string{v.Date, csvCell(v.Number), csvCell(v.Patient), csvCell(v.What), rp(v.Consult), rp(v.Procedure), rp(v.Share)})
	}
	_ = w.Write([]string{"Earned", "", "", "", "", "", rp(e.Earned.Earned)})
	_ = w.Write([]string{"Tax held back (estimate)", "", "", "", "", "", rp(-e.Tax)})
	_ = w.Write([]string{"To be paid", "", "", "", "", "", rp(e.Net)})
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, "", fmt.Errorf("statement csv: %w", err)
	}
	if err := s.record(ctx, a, "accounting.statement.export", "doctor_earnings", e.DoctorID, map[string]any{"month": month, "visits": len(e.Visits)}); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), "statement-" + month + ".csv", nil
}

// Accrue sets a doctor's month aside: the server recomputes the earnings and posts Dr 5400, Cr 2200.
func (s *Service) Accrue(ctx context.Context, a authctx.Principal, doctorID, month string) (domain.Payout, error) {
	if !canWrite(a) {
		return domain.Payout{}, domain.ErrForbidden
	}
	loc := s.location(ctx, a.FacilityID)
	start, end, err := parseMonth(month, loc)
	if err != nil {
		return domain.Payout{}, err
	}
	name, err := s.store.DoctorName(ctx, a.FacilityID, doctorID)
	if err != nil {
		return domain.Payout{}, err
	}
	now := s.now().UTC()
	if now.Before(end) {
		return domain.Payout{}, &domain.MonthNotEndedError{Ends: end.AddDate(0, 0, -1).Format(domain.DateLayout), From: end.Format(domain.DateLayout)}
	}
	if p, err := s.store.PayoutFor(ctx, a.FacilityID, doctorID, month); err != nil {
		return domain.Payout{}, err
	} else if p != nil {
		return domain.Payout{}, domain.ErrAlreadySetAside
	}
	rules, err := s.rules(ctx, a.FacilityID)
	if err != nil {
		return domain.Payout{}, err
	}
	bills, err := s.bills.PaidBetween(ctx, a.FacilityID, start, end)
	if err != nil {
		return domain.Payout{}, fmt.Errorf("payout bills: %w", err)
	}
	e := EarningsFor(bills, doctorID, loc, start, end, rules)
	if e.Earned <= 0 {
		return domain.Payout{}, domain.ErrNothingEarned
	}
	if err := s.locked(ctx, a.FacilityID, now); err != nil {
		return domain.Payout{}, err
	}
	out, err := s.store.CreatePayout(ctx, a.FacilityID, a.UserID, domain.Payout{DoctorID: doctorID, DoctorName: name, Month: month, Earned: e.Earned, Tax: e.Tax, Net: e.Net, AccruedAt: now})
	if err != nil {
		return domain.Payout{}, err
	}
	if err := s.record(ctx, a, "accounting.payout.accrue", "doctor_payout", out.ID, map[string]any{"month": month, "earned": out.Earned, "tax": out.Tax}); err != nil {
		return domain.Payout{}, err
	}
	return out, nil
}

// PayPayout marks a payout paid and posts Dr 2200, Cr 2300 (tax held back), Cr 1120 (net).
func (s *Service) PayPayout(ctx context.Context, a authctx.Principal, id, paidOn string) (domain.Payout, error) {
	if !canWrite(a) {
		return domain.Payout{}, domain.ErrForbidden
	}
	loc := s.location(ctx, a.FacilityID)
	now := s.now().UTC()
	paidAt := now
	if paidOn != "" {
		day, ok := parseDate(paidOn, loc)
		if !ok {
			return domain.Payout{}, bad("paid_on", "must be a date, YYYY-MM-DD")
		}
		if day.After(now) {
			return domain.Payout{}, bad("paid_on", "cannot be in the future")
		}
		if paidOn != now.In(loc).Format(domain.DateLayout) {
			paidAt = day.Add(12 * time.Hour).UTC()
		}
	}
	cur, err := s.store.Payout(ctx, a.FacilityID, id)
	if err != nil {
		return domain.Payout{}, err
	}
	if cur.PaidAt != nil {
		return domain.Payout{}, domain.ErrAlreadyPaid
	}
	if paidAt.In(loc).Format(domain.DateLayout) < cur.AccruedAt.In(loc).Format(domain.DateLayout) {
		return domain.Payout{}, bad("paid_on", "cannot be before the month was set aside")
	}
	if err := s.locked(ctx, a.FacilityID, paidAt); err != nil {
		return domain.Payout{}, err
	}
	out, err := s.store.Pay(ctx, a.FacilityID, id, a.UserID, paidAt, func(domain.Payout) error { return nil })
	if err != nil {
		return domain.Payout{}, err
	}
	if err := s.record(ctx, a, "accounting.payout.pay", "doctor_payout", out.ID, map[string]any{"month": out.Month, "net": out.Net, "tax": out.Tax}); err != nil {
		return domain.Payout{}, err
	}
	return out, nil
}

// PayoutsQuery selects payouts.
type PayoutsQuery struct {
	Month, DoctorID, Status, Cursor string
	Limit                           int
}

// PayoutsPage is a page of payouts.
type PayoutsPage struct {
	Data       []domain.Payout
	NextCursor string
}

// ListPayouts lists payouts. A doctor sees only their own.
func (s *Service) ListPayouts(ctx context.Context, a authctx.Principal, q PayoutsQuery) (PayoutsPage, error) {
	switch {
	case isDoctor(a):
		if q.DoctorID != "" && q.DoctorID != "me" && q.DoctorID != a.UserID {
			return PayoutsPage{}, domain.ErrForbidden
		}
		q.DoctorID = a.UserID
	case canRead(a):
		if q.DoctorID == "me" {
			q.DoctorID = a.UserID
		}
	default:
		return PayoutsPage{}, domain.ErrForbidden
	}
	if q.Month != "" {
		if _, _, err := parseMonth(q.Month, time.UTC); err != nil {
			return PayoutsPage{}, err
		}
	}
	switch q.Status {
	case "", domain.PayoutSetAside, domain.PayoutPaid:
	default:
		return PayoutsPage{}, bad("status", "must be set_aside or paid")
	}
	if q.Limit == 0 {
		q.Limit = 20
	}
	if q.Limit < 1 || q.Limit > 100 {
		return PayoutsPage{}, bad("limit", "must be 1 to 100")
	}
	rows, err := s.store.ListPayouts(ctx, a.FacilityID, domain.PayoutFilter{Month: q.Month, DoctorID: q.DoctorID, Status: q.Status, Cursor: q.Cursor, Limit: q.Limit + 1})
	if err != nil {
		return PayoutsPage{}, err
	}
	p := PayoutsPage{Data: rows}
	if len(rows) > q.Limit {
		p.Data = rows[:q.Limit]
		last := rows[q.Limit-1]
		p.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(last.AccruedAt.UnixNano(), 10) + "|" + last.ID))
	}
	if p.Data == nil {
		p.Data = []domain.Payout{}
	}
	return p, nil
}
