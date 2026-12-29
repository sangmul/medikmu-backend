package service

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/csvsafe"
)

// ---- dates ----

func clampDay(year int, month time.Month, day int) int {
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if day > last {
		return last
	}
	return day
}

// MonthlyDue is the due date of a monthly obligation: day of the month after the period, clamped to that month's length.
func MonthlyDue(month string, day int) string {
	g := monthRe.FindStringSubmatch(month)
	if g == nil {
		return ""
	}
	y, _ := strconv.Atoi(g[1])
	m, _ := strconv.Atoi(g[2])
	next := time.Date(y, time.Month(m)+1, 1, 0, 0, 0, 0, time.UTC)
	return time.Date(next.Year(), next.Month(), clampDay(next.Year(), next.Month(), day), 0, 0, 0, 0, time.UTC).Format(domain.DateLayout)
}

// YearlyDue is the due date of a yearly obligation: day of the given month of the year after the period, clamped.
func YearlyDue(year, month, day int) string {
	y := year + 1
	return time.Date(y, time.Month(month), clampDay(y, time.Month(month), day), 0, 0, 0, 0, time.UTC).Format(domain.DateLayout)
}

func monthTitle(month string) string {
	g := monthRe.FindStringSubmatch(month)
	y, _ := strconv.Atoi(g[1])
	m, _ := strconv.Atoi(g[2])
	return time.Month(m).String() + " " + strconv.Itoa(y)
}

// ---- tax ID sealing ----

func (s *Service) gcm() (cipher.AEAD, error) {
	if len(s.taxKey) != 32 {
		return nil, domain.ErrNoEncryptionKey
	}
	block, err := aes.NewCipher(s.taxKey)
	if err != nil {
		return nil, fmt.Errorf("tax id cipher: %w", err)
	}
	return cipher.NewGCM(block)
}

// seal encrypts a tax ID with AES-256-GCM; the user id is bound as additional data so a copied ciphertext opens for nobody else.
func (s *Service) seal(userID, taxID string) ([]byte, error) {
	g, err := s.gcm()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("tax id nonce: %w", err)
	}
	return g.Seal(nonce, nonce, []byte(taxID), []byte(userID)), nil
}

func (s *Service) open(userID string, sealed []byte) (string, error) {
	g, err := s.gcm()
	if err != nil {
		return "", err
	}
	if len(sealed) < g.NonceSize() {
		return "", fmt.Errorf("tax id: short ciphertext")
	}
	plain, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], []byte(userID))
	if err != nil {
		return "", fmt.Errorf("tax id: %w", err)
	}
	return string(plain), nil
}

// MaskTaxID keeps the last four digits.
func MaskTaxID(v string) string {
	if len(v) <= 4 {
		return v
	}
	return strings.Repeat("*", len(v)-4) + v[len(v)-4:]
}

var taxIDSeparators = strings.NewReplacer(".", "", "-", "", " ", "")
var digitsRe = regexp.MustCompile(`^[0-9]{15,16}$`)

// NormalizeTaxID strips dots, dashes and spaces and checks for 15 or 16 digits; empty stays empty (removal).
func NormalizeTaxID(v string) (string, bool) {
	v = taxIDSeparators.Replace(strings.TrimSpace(v))
	if v == "" {
		return "", true
	}
	return v, digitsRe.MatchString(v)
}

func (s *Service) setTaxID(ctx context.Context, a authctx.Principal, userID, raw string) (string, error) {
	v, ok := NormalizeTaxID(raw)
	if !ok {
		return "", &domain.ValidationError{Code: "invalid_tax_id", Fields: map[string]string{"tax_id": "harus terdiri dari 15 atau 16 digit"}}
	}
	if v == "" {
		if err := s.store.DeleteTaxID(ctx, userID); err != nil {
			return "", err
		}
	} else {
		sealed, err := s.seal(userID, v)
		if err != nil {
			return "", err
		}
		if err := s.store.SetTaxID(ctx, userID, sealed); err != nil {
			return "", err
		}
	}
	if err := s.record(ctx, a, "accounting.tax.taxid.update", "user", userID, nil); err != nil {
		return "", err
	}
	return v, nil
}

// SetDoctorTaxID lets the admin set or remove a doctor's tax ID (the doctor must belong to the facility).
func (s *Service) SetDoctorTaxID(ctx context.Context, a authctx.Principal, doctorID, raw string) (string, error) {
	if !canWrite(a) {
		return "", domain.ErrForbidden
	}
	if _, err := s.store.DoctorName(ctx, a.FacilityID, doctorID); err != nil {
		return "", err
	}
	return s.setTaxID(ctx, a, doctorID, raw)
}

// SetOwnTaxID lets a practitioner set or remove their own tax ID (shared with MyTax).
func (s *Service) SetOwnTaxID(ctx context.Context, a authctx.Principal, raw string) (string, error) {
	if !a.HasFacility() || (a.Role != domain.RoleDoctor && a.Role != domain.RoleAdmin) {
		return "", domain.ErrForbidden
	}
	return s.setTaxID(ctx, a, a.UserID, raw)
}

// ---- rules ----

// TaxRuleView is a rule with the defaults filled in.
type TaxRuleView struct {
	ID, Label  string
	DueDay     int
	Month      *int
	Source     *string
	Registered *bool
	Verified   bool
}

var taxRuleOrder = []string{domain.RulePPh21Pay, domain.RulePPh21Return, domain.RuleSlips, domain.RuleAnnual, domain.RulePPN}

var taxRuleLabels = map[string]string{
	domain.RulePPh21Pay:    "PPh 21: pay the tax held back",
	domain.RulePPh21Return: "PPh 21: monthly return",
	domain.RuleSlips:       "Withholding slips to doctors",
	domain.RuleAnnual:      "Annual return",
	domain.RulePPN:         "PPN returns",
}

func intp(v int) *int { return &v }

// defaultTaxRule is a placeholder, not a statement of the rule: it shows as not verified until a source is written down.
func defaultTaxRule(id string) domain.TaxRule {
	switch id {
	case domain.RulePPh21Pay:
		return domain.TaxRule{ID: id, DueDay: intp(10)}
	case domain.RulePPh21Return:
		return domain.TaxRule{ID: id, DueDay: intp(20)}
	case domain.RuleSlips:
		return domain.TaxRule{ID: id, DueDay: intp(31), Month: intp(1)}
	case domain.RuleAnnual:
		return domain.TaxRule{ID: id, DueDay: intp(30), Month: intp(4)}
	default:
		f := false
		return domain.TaxRule{ID: id, DueDay: intp(31), Registered: &f}
	}
}

func merge(def, saved domain.TaxRule) domain.TaxRule {
	if saved.DueDay != nil {
		def.DueDay = saved.DueDay
	}
	if saved.Month != nil && def.Month != nil {
		def.Month = saved.Month
	}
	def.Source = saved.Source
	if saved.Registered != nil && def.ID == domain.RulePPN {
		def.Registered = saved.Registered
	}
	return def
}

func (s *Service) mergedRules(ctx context.Context, facilityID string) (map[string]domain.TaxRule, error) {
	saved, err := s.store.TaxRules(ctx, facilityID)
	if err != nil {
		return nil, err
	}
	by := map[string]domain.TaxRule{}
	for _, r := range saved {
		by[r.ID] = r
	}
	out := map[string]domain.TaxRule{}
	for _, id := range taxRuleOrder {
		out[id] = merge(defaultTaxRule(id), by[id])
	}
	return out, nil
}

// TaxRules returns the merged rules in a fixed order.
func (s *Service) TaxRules(ctx context.Context, a authctx.Principal) ([]TaxRuleView, error) {
	if !canRead(a) {
		return nil, domain.ErrForbidden
	}
	m, err := s.mergedRules(ctx, a.FacilityID)
	if err != nil {
		return nil, err
	}
	out := make([]TaxRuleView, 0, len(taxRuleOrder))
	for _, id := range taxRuleOrder {
		r := m[id]
		v := TaxRuleView{ID: id, Label: taxRuleLabels[id], DueDay: *r.DueDay, Month: r.Month, Registered: r.Registered, Verified: r.Source != ""}
		if r.Source != "" {
			src := r.Source
			v.Source = &src
		}
		out = append(out, v)
	}
	return out, nil
}

// TaxRuleChange is what a PUT sends for one rule: only the fields present change.
type TaxRuleChange struct {
	DueDay     *int
	Month      *int
	Source     *string
	Registered *bool
}

// UpdateTaxRules applies the changes and returns the merged rules.
func (s *Service) UpdateTaxRules(ctx context.Context, a authctx.Principal, changes map[string]TaxRuleChange) ([]TaxRuleView, error) {
	if !canWrite(a) {
		return nil, domain.ErrForbidden
	}
	if len(changes) == 0 {
		return nil, bad("rules", "required")
	}
	ids := make([]string, 0, len(changes))
	for id := range changes {
		if taxRuleLabels[id] == "" {
			return nil, &domain.ValidationError{Code: "unknown_rule", Fields: map[string]string{"rules": "unknown rule " + id}}
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	saved, err := s.store.TaxRules(ctx, a.FacilityID)
	if err != nil {
		return nil, err
	}
	by := map[string]domain.TaxRule{}
	for _, r := range saved {
		by[r.ID] = r
	}
	next := map[string]domain.TaxRule{}
	for _, id := range ids {
		c, cur := changes[id], by[id]
		cur.ID = id
		path := "rules." + id + "."
		if c.DueDay != nil {
			if *c.DueDay < 1 || *c.DueDay > 31 {
				return nil, bad(path+"due_day", "must be 1 to 31")
			}
			cur.DueDay = c.DueDay
		}
		if c.Month != nil {
			if defaultTaxRule(id).Month == nil {
				return nil, bad(path+"month", "this rule falls due monthly")
			}
			if *c.Month < 1 || *c.Month > 12 {
				return nil, bad(path+"month", "must be 1 to 12")
			}
			cur.Month = c.Month
		}
		if c.Source != nil {
			src := strings.TrimSpace(*c.Source)
			if len([]rune(src)) > 200 {
				return nil, bad(path+"source", "at most 200 characters")
			}
			cur.Source = src
		}
		if c.Registered != nil {
			if id != domain.RulePPN {
				return nil, bad(path+"registered", "only PPN has a registration")
			}
			cur.Registered = c.Registered
		}
		next[id] = cur
	}
	for _, id := range ids {
		if err := s.store.SaveTaxRule(ctx, a.FacilityID, a.UserID, next[id]); err != nil {
			return nil, err
		}
	}
	if err := s.record(ctx, a, "accounting.tax.rules.update", "tax_rules", "", map[string]any{"rules": ids}); err != nil {
		return nil, err
	}
	return s.TaxRules(ctx, a)
}

// ---- withholding ----

// WithholdingRow is one doctor's month and year to date.
type WithholdingRow struct {
	DoctorID, Name, TaxID        string // TaxID is already masked for roles other than admin
	Fee, Held, YearFee, YearHeld int64
	Slip                         string
	hasTaxID, setAside           bool
}

// Slip states.
const (
	SlipSent    = "sent"
	SlipReady   = "ready"
	SlipNoTaxID = "no_tax_id"
)

// Withholding is the tax held back from doctors' fees for a month.
type Withholding struct {
	Month        string
	Rows         []WithholdingRow
	Fee, Held    int64
	SlipsSent    int
	MissingTaxID []string
}

func (s *Service) withholding(ctx context.Context, facilityID, month string) (Withholding, error) {
	loc := s.location(ctx, facilityID)
	mStart, mEnd, err := parseMonth(month, loc)
	if err != nil {
		return Withholding{}, err
	}
	year := mStart.Year()
	yStart := time.Date(year, 1, 1, 0, 0, 0, 0, loc)
	rules, err := s.rules(ctx, facilityID)
	if err != nil {
		return Withholding{}, err
	}
	docs, err := s.store.Doctors(ctx, facilityID)
	if err != nil {
		return Withholding{}, err
	}
	bills, err := s.bills.PaidBetween(ctx, facilityID, yStart, mEnd)
	if err != nil {
		return Withholding{}, fmt.Errorf("withholding bills: %w", err)
	}
	payouts, err := s.store.PayoutsOfMonths(ctx, facilityID, fmt.Sprintf("%04d-01", year), month)
	if err != nil {
		return Withholding{}, err
	}
	frozen := map[string]domain.Payout{}
	for _, p := range payouts {
		frozen[p.DoctorID+"|"+p.Month] = p
	}
	slips, err := s.store.SlipsOfYear(ctx, facilityID, year)
	if err != nil {
		return Withholding{}, err
	}
	ids := make([]string, 0, len(docs))
	for _, d := range docs {
		ids = append(ids, d.ID)
	}
	sealed, err := s.store.TaxIDs(ctx, ids)
	if err != nil {
		return Withholding{}, err
	}
	out := Withholding{Month: month, Rows: []WithholdingRow{}, MissingTaxID: []string{}}
	for _, d := range docs {
		row := WithholdingRow{DoctorID: d.ID, Name: d.Name}
		for m := 1; m <= int(mStart.Month()); m++ {
			label := fmt.Sprintf("%04d-%02d", year, m)
			var fee, held int64
			if p, ok := frozen[d.ID+"|"+label]; ok {
				fee, held = p.Earned, p.Tax
			} else {
				ms := time.Date(year, time.Month(m), 1, 0, 0, 0, 0, loc)
				e := EarningsFor(bills, d.ID, loc, ms, ms.AddDate(0, 1, 0), rules)
				fee, held = e.Earned, e.Tax
			}
			row.YearFee += fee
			row.YearHeld += held
			if label == month {
				row.Fee, row.Held = fee, held
				_, row.setAside = frozen[d.ID+"|"+label]
			}
		}
		if row.YearFee == 0 {
			continue
		}
		_, row.hasTaxID = sealed[d.ID]
		switch {
		case slips[d.ID].SentAt != (time.Time{}):
			row.Slip = SlipSent
			out.SlipsSent++
		case !row.hasTaxID:
			row.Slip = SlipNoTaxID
		default:
			row.Slip = SlipReady
		}
		if !row.hasTaxID && row.Fee > 0 {
			out.MissingTaxID = append(out.MissingTaxID, d.Name)
		}
		out.Fee += row.Fee
		out.Held += row.Held
		out.Rows = append(out.Rows, row)
	}
	return out, nil
}

// Withholding returns the month's withholding. Tax IDs come masked to the last four digits unless the caller is the admin,
// whose reading of full values is audited.
func (s *Service) Withholding(ctx context.Context, a authctx.Principal, month string) (Withholding, error) {
	if !canRead(a) {
		return Withholding{}, domain.ErrForbidden
	}
	w, err := s.withholding(ctx, a.FacilityID, month)
	if err != nil {
		return Withholding{}, err
	}
	ids := make([]string, 0, len(w.Rows))
	for _, r := range w.Rows {
		ids = append(ids, r.DoctorID)
	}
	sealed, err := s.store.TaxIDs(ctx, ids)
	if err != nil {
		return Withholding{}, err
	}
	full := false
	for i, r := range w.Rows {
		b, ok := sealed[r.DoctorID]
		if !ok {
			continue
		}
		plain, err := s.open(r.DoctorID, b)
		if err != nil {
			return Withholding{}, err
		}
		if a.Role == domain.RoleAdmin {
			w.Rows[i].TaxID = plain
			full = true
		} else {
			w.Rows[i].TaxID = MaskTaxID(plain)
		}
	}
	if full {
		if err := s.record(ctx, a, "accounting.tax.taxid.read", "tax_withholding", month, map[string]any{"doctors": len(w.Rows)}); err != nil {
			return Withholding{}, err
		}
	}
	return w, nil
}

// WithholdingCSV is the withholding as a spreadsheet: Doctor, Tax ID, Fee, Held back, Slip, and a Total row.
func (s *Service) WithholdingCSV(ctx context.Context, a authctx.Principal, month string) ([]byte, string, error) {
	w, err := s.Withholding(ctx, a, month)
	if err != nil {
		return nil, "", err
	}
	var b strings.Builder
	b.WriteString("\ufeffDoctor,Tax ID,Fee,Held back,Slip\n")
	for _, r := range w.Rows {
		fmt.Fprintf(&b, "%s,%s,%d,%d,%s\n", csvsafe.Cell(r.Name), csvsafe.Cell(r.TaxID), r.Fee, r.Held, r.Slip)
	}
	fmt.Fprintf(&b, "Total,,%d,%d,\n", w.Fee, w.Held)
	return []byte(b.String()), "withholding-" + month + ".csv", nil
}

// SendSlip marks a doctor's yearly withholding slip as sent. The clinic sends the file itself.
func (s *Service) SendSlip(ctx context.Context, a authctx.Principal, doctorID string, year int) (domain.TaxSlip, error) {
	if !canWrite(a) {
		return domain.TaxSlip{}, domain.ErrForbidden
	}
	if year < 2000 || year > s.now().Year()+1 {
		return domain.TaxSlip{}, bad("year", "must be a valid year")
	}
	if _, err := s.store.DoctorName(ctx, a.FacilityID, doctorID); err != nil {
		return domain.TaxSlip{}, err
	}
	have, err := s.store.TaxIDs(ctx, []string{doctorID})
	if err != nil {
		return domain.TaxSlip{}, err
	}
	if _, ok := have[doctorID]; !ok {
		return domain.TaxSlip{}, domain.ErrNoTaxID
	}
	sl, err := s.store.CreateSlip(ctx, a.FacilityID, a.UserID, doctorID, year, s.now().UTC())
	if err != nil {
		return domain.TaxSlip{}, err
	}
	if err := s.record(ctx, a, "accounting.tax.slip", "doctor", doctorID, map[string]any{"year": year}); err != nil {
		return domain.TaxSlip{}, err
	}
	return sl, nil
}

// ---- payment ----

// TaxPaymentEntry is the journal entry of a tax payment: Dr 2300, Cr 1120.
func TaxPaymentEntry(p domain.TaxPayment) domain.Entry {
	return domain.Entry{ID: "tax_payment:" + p.ID, At: p.PaidAt, Source: domain.SourceTax, Ref: p.Month, Auto: true, Memo: "PPh 21 paid to the tax office, " + p.Month,
		Lines: []domain.Line{{Account: domain.TaxPayable, Debit: p.Amount}, {Account: domain.Bank, Credit: p.Amount}}}
}

func heldFromPaid(payouts []domain.Payout) int64 {
	var n int64
	for _, p := range payouts {
		if p.PaidAt != nil {
			n += p.Tax
		}
	}
	return n
}

// PayTax marks the PPh 21 held back for a month as paid. The amount is the tax of the doctors already paid for the month,
// computed here, never taken from the client. Once per month.
func (s *Service) PayTax(ctx context.Context, a authctx.Principal, month, reference string) (domain.TaxPayment, error) {
	if !canWrite(a) {
		return domain.TaxPayment{}, domain.ErrForbidden
	}
	if _, _, err := parseMonth(month, s.location(ctx, a.FacilityID)); err != nil {
		return domain.TaxPayment{}, err
	}
	reference = strings.TrimSpace(reference)
	if len([]rune(reference)) > 100 {
		return domain.TaxPayment{}, bad("reference", "at most 100 characters")
	}
	if p, err := s.store.TaxPaymentOf(ctx, a.FacilityID, month); err != nil {
		return domain.TaxPayment{}, err
	} else if p != nil {
		return domain.TaxPayment{}, domain.ErrTaxPaid
	}
	payouts, err := s.store.PayoutsOfMonths(ctx, a.FacilityID, month, month)
	if err != nil {
		return domain.TaxPayment{}, err
	}
	amount := heldFromPaid(payouts)
	if amount <= 0 {
		return domain.TaxPayment{}, domain.ErrNothingOwed
	}
	now := s.now().UTC()
	if err := s.locked(ctx, a.FacilityID, now); err != nil {
		return domain.TaxPayment{}, err
	}
	p, err := s.store.CreateTaxPayment(ctx, a.FacilityID, a.UserID, domain.TaxPayment{Month: month, Amount: amount, PaidAt: now, Reference: reference})
	if err != nil {
		return domain.TaxPayment{}, err
	}
	if err := s.record(ctx, a, "accounting.tax.payment", "tax_payment", p.ID, map[string]any{"month": month, "amount": amount}); err != nil {
		return domain.TaxPayment{}, err
	}
	return p, nil
}

// ---- filings and ticks ----

var filingKeyRe = regexp.MustCompile(`^(pph21-return:\d{4}-(0[1-9]|1[0-2])|annual:\d{4}|ppn:(\d{4}-(0[1-9]|1[0-2])|\d{4}))$`)
var tickKeyRe = regexp.MustCompile(`^vouchers:(\d{4}-(0[1-9]|1[0-2]))$`)

func invalidKey() error {
	return &domain.ValidationError{Code: "invalid_key", Fields: map[string]string{"key": "invalid"}}
}

func validFilingKey(key string) bool { return filingKeyRe.MatchString(key) }

// MarkFiled marks a return as filed.
func (s *Service) MarkFiled(ctx context.Context, a authctx.Principal, key, reference string) (domain.TaxFiling, error) {
	if !canWrite(a) {
		return domain.TaxFiling{}, domain.ErrForbidden
	}
	if !validFilingKey(key) {
		return domain.TaxFiling{}, invalidKey()
	}
	reference = strings.TrimSpace(reference)
	if len([]rune(reference)) > 100 {
		return domain.TaxFiling{}, bad("reference", "at most 100 characters")
	}
	f, err := s.store.CreateFiling(ctx, a.FacilityID, a.UserID, domain.TaxFiling{Key: key, FiledAt: s.now().UTC(), Reference: reference})
	if err != nil {
		return domain.TaxFiling{}, err
	}
	if err := s.record(ctx, a, "accounting.tax.filing", "tax_filing", key, map[string]any{"filed": true}); err != nil {
		return domain.TaxFiling{}, err
	}
	return f, nil
}

// Unfile removes a filing mark; removing one that is not there is not an error.
func (s *Service) Unfile(ctx context.Context, a authctx.Principal, key string) error {
	if !canWrite(a) {
		return domain.ErrForbidden
	}
	if !validFilingKey(key) {
		return invalidKey()
	}
	removed, err := s.store.DeleteFiling(ctx, a.FacilityID, key)
	if err != nil || !removed {
		return err
	}
	return s.record(ctx, a, "accounting.tax.filing", "tax_filing", key, map[string]any{"filed": false})
}

// Tick records a check the books cannot see.
func (s *Service) Tick(ctx context.Context, a authctx.Principal, key string, on bool) error {
	if !canWrite(a) {
		return domain.ErrForbidden
	}
	if !tickKeyRe.MatchString(key) {
		return invalidKey()
	}
	return s.store.SetTick(ctx, a.FacilityID, a.UserID, key, on)
}

// ---- obligations ----

// Obligation is a row of the tax center.
type Obligation struct {
	Key, RuleID, Title, Period, AmountNote, Status string
	Amount                                         *int64
	Due                                            *string
	Done, Verified                                 bool
}

// FileCheck is a check before a return is final.
type FileCheck struct {
	ID, Title, Detail string
	OK                bool
}

// Statuses of an obligation.
const (
	StatusBuilding      = "building"
	StatusReady         = "ready"
	StatusNotStarted    = "not_started"
	StatusFiled         = "filed"
	StatusPaid          = "paid"
	StatusNotRegistered = "not_registered"
)

// Obligations is the tax center of a month.
type Obligations struct {
	Month       string
	Obligations []Obligation
	FileChecks  []FileCheck
}

func i64p(v int64) *int64 { return &v }

// Obligations computes the tax center rows and file checks for a month from the rules, withholding, payouts, payments and filings.
func (s *Service) Obligations(ctx context.Context, a authctx.Principal, month string) (Obligations, error) {
	if !canRead(a) {
		return Obligations{}, domain.ErrForbidden
	}
	loc := s.location(ctx, a.FacilityID)
	mStart, mEnd, err := parseMonth(month, loc)
	if err != nil {
		return Obligations{}, err
	}
	year := mStart.Year()
	rules, err := s.mergedRules(ctx, a.FacilityID)
	if err != nil {
		return Obligations{}, err
	}
	w, err := s.withholding(ctx, a.FacilityID, month)
	if err != nil {
		return Obligations{}, err
	}
	payouts, err := s.store.PayoutsOfMonths(ctx, a.FacilityID, month, month)
	if err != nil {
		return Obligations{}, err
	}
	pay, err := s.store.TaxPaymentOf(ctx, a.FacilityID, month)
	if err != nil {
		return Obligations{}, err
	}
	ys := strconv.Itoa(year)
	keys := []string{"pph21-return:" + month, "annual:" + ys, "ppn:" + month}
	filings, err := s.store.Filings(ctx, a.FacilityID, keys)
	if err != nil {
		return Obligations{}, err
	}
	ticks, err := s.store.Ticks(ctx, a.FacilityID, []string{"vouchers:" + month})
	if err != nil {
		return Obligations{}, err
	}

	var out []Obligation
	for _, id := range taxRuleOrder {
		r := rules[id]
		o := Obligation{RuleID: id, Title: taxRuleLabels[id], Verified: r.Source != ""}
		switch id {
		case domain.RulePPh21Pay:
			o.Key, o.Period = "pph21-pay:"+month, monthTitle(month)
			d := MonthlyDue(month, *r.DueDay)
			o.Due = &d
			held := heldFromPaid(payouts)
			switch {
			case pay != nil:
				o.Amount, o.Status, o.Done = i64p(pay.Amount), StatusPaid, true
			case held > 0:
				o.Amount, o.Status = i64p(held), StatusReady
			default:
				o.Status = StatusBuilding
			}
		case domain.RulePPh21Return:
			o.Key, o.Period = "pph21-return:"+month, monthTitle(month)
			d := MonthlyDue(month, *r.DueDay)
			o.Due = &d
			o.Status = StatusNotStarted
			if _, ok := filings[o.Key]; ok {
				o.Status, o.Done = StatusFiled, true
			}
		case domain.RuleSlips:
			o.Key, o.Period = "slips:"+ys, "Year "+ys
			d := YearlyDue(year, *r.Month, *r.DueDay)
			o.Due = &d
			o.AmountNote = fmt.Sprintf("%d doctors", len(w.Rows))
			allTax := true
			for _, row := range w.Rows {
				allTax = allTax && row.hasTaxID
			}
			switch {
			case len(w.Rows) > 0 && w.SlipsSent == len(w.Rows):
				o.Status, o.Done = StatusFiled, true
			case len(w.Rows) > 0 && allTax:
				o.Status = StatusReady
			default:
				o.Status = StatusBuilding
			}
		case domain.RuleAnnual:
			o.Key, o.Period = "annual:"+ys, "Year "+ys
			d := YearlyDue(year, *r.Month, *r.DueDay)
			o.Due = &d
			pl, _, _, err := s.ProfitAndLoss(ctx, a, ys+"-01-01", mEnd.AddDate(0, 0, -1).In(loc).Format(domain.DateLayout))
			if err != nil {
				return Obligations{}, err
			}
			o.Amount, o.AmountNote = i64p(pl.NetProfit), "profit so far"
			o.Status = StatusBuilding
			if _, ok := filings[o.Key]; ok {
				o.Status, o.Done = StatusFiled, true
			}
		case domain.RulePPN:
			o.Key = "ppn:" + month
			if r.Registered == nil || !*r.Registered {
				o.Period, o.Status, o.Done = "Monthly", StatusNotRegistered, true
				break
			}
			o.Period = monthTitle(month)
			d := MonthlyDue(month, *r.DueDay)
			o.Due = &d
			o.Status = StatusNotStarted
			if _, ok := filings[o.Key]; ok {
				o.Status, o.Done = StatusFiled, true
			}
		}
		out = append(out, o)
	}

	mc, err := s.store.MonthClose(ctx, a.FacilityID, month)
	if err != nil {
		return Obligations{}, err
	}
	costs, err := s.costEntries(ctx, a.FacilityID, mStart, mEnd, loc)
	if err != nil {
		return Obligations{}, err
	}
	setAside := true
	for _, row := range w.Rows {
		if row.Fee > 0 && !row.setAside {
			setAside = false
		}
	}
	checks := []FileCheck{
		{ID: "bank", Title: "Books agree to the bank", Detail: "Needed before the return is final. Tick it in the month-end close.", OK: mc.Confirmed[domain.CheckBank]},
		{ID: "taxid", Title: fmt.Sprintf("Doctors with no tax ID: %d", len(w.MissingTaxID)), Detail: "A different rule may apply.", OK: len(w.MissingTaxID) == 0},
		{ID: "vouchers", Title: "Cost vouchers: check them", Detail: fmt.Sprintf("%d cost entries this month. Tick when the vouchers are filed.", costs), OK: ticks["vouchers:"+month]},
		{ID: "held", Title: "Withholding is up to date", Detail: idr(w.Held) + " held back so far this month.", OK: setAside},
	}
	if len(w.MissingTaxID) > 0 {
		checks[1].Detail = strings.Join(w.MissingTaxID, ", ") + ". A different rule may apply."
	}
	return Obligations{Month: month, Obligations: out, FileChecks: checks}, nil
}

// costEntries counts the manual entries of the month that book a cost.
func (s *Service) costEntries(ctx context.Context, facilityID string, from, to time.Time, loc *time.Location) (int, error) {
	es, err := s.entries(ctx, facilityID, from, to, loc)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range es {
		if e.Source != domain.SourceManual {
			continue
		}
		for _, l := range e.Lines {
			if l.Debit > 0 && strings.HasPrefix(l.Account, "5") {
				n++
				break
			}
		}
	}
	return n, nil
}

// Honor is a practitioner's fees at one facility from 1 January to the end of a month, and the tax held back from them.
type Honor struct {
	Fee, Held int64
	RateBP    int
}

// HonorFor adds up the practitioner's monthly earnings of a year through throughMonth, worked out exactly as the clinic's own statement
// does (a month already set aside uses its frozen payout). It is the port MyTax reads; the caller there has already established that the
// user works at the facility and asks only about themself.
func (s *Service) HonorFor(ctx context.Context, facilityID, userID string, year, throughMonth int) (Honor, error) {
	if throughMonth < 1 || throughMonth > 12 || year < 2000 {
		return Honor{}, bad("month", "invalid")
	}
	loc := s.location(ctx, facilityID)
	yStart := time.Date(year, 1, 1, 0, 0, 0, 0, loc)
	end := time.Date(year, time.Month(throughMonth)+1, 1, 0, 0, 0, 0, loc)
	rules, err := s.rules(ctx, facilityID)
	if err != nil {
		return Honor{}, err
	}
	bills, err := s.bills.PaidBetween(ctx, facilityID, yStart, end)
	if err != nil {
		return Honor{}, fmt.Errorf("honor bills: %w", err)
	}
	payouts, err := s.store.PayoutsOfMonths(ctx, facilityID, fmt.Sprintf("%04d-01", year), fmt.Sprintf("%04d-%02d", year, throughMonth))
	if err != nil {
		return Honor{}, err
	}
	frozen := map[string]domain.Payout{}
	for _, p := range payouts {
		if p.DoctorID == userID {
			frozen[p.Month] = p
		}
	}
	out := Honor{RateBP: rules.TaxBP}
	for m := 1; m <= throughMonth; m++ {
		label := fmt.Sprintf("%04d-%02d", year, m)
		if p, ok := frozen[label]; ok {
			out.Fee += p.Earned
			out.Held += p.Tax
			continue
		}
		ms := time.Date(year, time.Month(m), 1, 0, 0, 0, 0, loc)
		e := EarningsFor(bills, userID, loc, ms, ms.AddDate(0, 1, 0), rules)
		out.Fee += e.Earned
		out.Held += e.Tax
	}
	return out, nil
}

// OwnTaxID returns the caller's own tax ID in clear, empty when none. It is the one the caller typed; no one else's is reachable here.
func (s *Service) OwnTaxID(ctx context.Context, userID string) (string, error) {
	have, err := s.store.TaxIDs(ctx, []string{userID})
	if err != nil {
		return "", err
	}
	b, ok := have[userID]
	if !ok {
		return "", nil
	}
	return s.open(userID, b)
}
