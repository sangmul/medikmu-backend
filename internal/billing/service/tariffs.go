package service

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/billing/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Tariffs holds the fee, tariff and recap use cases (#40).
type Tariffs struct {
	store   domain.TariffStore
	doctors domain.Doctors
	labs    domain.LabCatalog
	audit   audit.Recorder
}

// NewTariffs builds the tariff use cases.
func NewTariffs(store domain.TariffStore, doctors domain.Doctors, labs domain.LabCatalog, rec audit.Recorder) *Tariffs {
	return &Tariffs{store: store, doctors: doctors, labs: labs, audit: rec}
}

func canSeeAllFees(a authctx.Principal) bool {
	return a.HasFacility() && (a.Role == domain.RoleAdmin || a.Role == domain.RoleFinance)
}

func (t *Tariffs) rec(ctx context.Context, a authctx.Principal, action, resource, id string, meta map[string]any) error {
	if err := t.audit.Record(ctx, audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: action, Resource: resource, ResourceID: id, Metadata: meta}); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func (t *Tariffs) doctorName(ctx context.Context, a authctx.Principal, userID string) (string, bool, error) {
	ds, err := t.doctors.Doctors(ctx, a)
	if err != nil {
		return "", false, err
	}
	for _, d := range ds {
		if d.UserID == userID {
			return d.Name, true, nil
		}
	}
	return "", false, nil
}

func (t *Tariffs) target(ctx context.Context, a authctx.Principal, userID string, write bool) (string, string, error) {
	if !a.HasFacility() {
		return "", "", domain.ErrForbidden
	}
	if userID == "me" {
		userID = a.UserID
	}
	self := userID == a.UserID && a.Role == domain.RoleDoctor
	if write {
		if !self {
			return "", "", domain.ErrForbidden
		}
	} else if !self && a.Role != domain.RoleAdmin && a.Role != domain.RoleFinance && a.Role != domain.RoleStaff {
		return "", "", domain.ErrForbidden
	}
	if !uuidRe.MatchString(userID) {
		return "", "", domain.ErrUserNotFound
	}
	name, ok, err := t.doctorName(ctx, a, userID)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", domain.ErrUserNotFound
	}
	return userID, name, nil
}

// DoctorFees returns a doctor's fee list, or the standard one while they never saved.
func (t *Tariffs) DoctorFees(ctx context.Context, a authctx.Principal, userID string) (domain.DoctorFees, error) {
	id, name, err := t.target(ctx, a, userID, false)
	if err != nil {
		return domain.DoctorFees{}, err
	}
	d, saved, err := t.store.DoctorFees(ctx, a.FacilityID, id)
	if err != nil {
		return domain.DoctorFees{}, err
	}
	d.DoctorName, d.IsDefault = name, !saved
	if !saved {
		d.Fees = domain.DefaultFees()
	}
	return d, nil
}

// FeeInput is one row of a PUT body.
type FeeInput struct {
	Code          string
	Name          string
	LengthMinutes int
	Amount        int64
}

// ValidateFees checks a fee list and returns the field errors keyed like details.fees[1].amount.
func ValidateFees(in []FeeInput) map[string]string {
	f := map[string]string{}
	if len(in) == 0 || len(in) > 20 {
		f["fees"] = "must have between 1 and 20 rows"
		return f
	}
	hasConsult := false
	for i, r := range in {
		k := func(field string) string { return "fees[" + strconv.Itoa(i) + "]." + field }
		if !domain.ValidFeeCode(r.Code) {
			f[k("code")] = "must be consultation, follow_up, vaccination, home_visit or other"
		}
		hasConsult = hasConsult || r.Code == domain.FeeConsultation
		if n := utf8.RuneCountInString(strings.TrimSpace(r.Name)); n < 2 || n > 80 {
			f[k("name")] = "must be 2-80 characters"
		}
		if r.LengthMinutes < 5 || r.LengthMinutes > 240 {
			f[k("length_minutes")] = "must be between 5 and 240"
		}
		if r.Amount < domain.MinFeeAmount || r.Amount > domain.MaxAmount {
			f[k("amount")] = "Every fee must be at least Rp 10.000 and at most Rp 100.000.000"
		}
	}
	if !hasConsult && len(f) == 0 {
		f["fees"] = "needs at least one consultation row"
	}
	return f
}

// SaveDoctorFees replaces the list; only the doctor themself edits it.
func (t *Tariffs) SaveDoctorFees(ctx context.Context, a authctx.Principal, userID string, in []FeeInput) (domain.DoctorFees, error) {
	id, _, err := t.target(ctx, a, userID, true)
	if err != nil {
		return domain.DoctorFees{}, err
	}
	if f := ValidateFees(in); len(f) > 0 {
		return domain.DoctorFees{}, &domain.ValidationError{Fields: f}
	}
	fees := make([]domain.Fee, len(in))
	for i, r := range in {
		fees[i] = domain.Fee{Code: r.Code, Name: strings.TrimSpace(r.Name), LengthMinutes: r.LengthMinutes, Amount: r.Amount}
	}
	if err := t.store.ReplaceDoctorFees(ctx, a.FacilityID, id, fees); err != nil {
		return domain.DoctorFees{}, err
	}
	if err := t.rec(ctx, a, "fees.update", "doctor_fees", id, map[string]any{"rows": len(fees)}); err != nil {
		return domain.DoctorFees{}, err
	}
	return t.DoctorFees(ctx, a, id)
}

// AllDoctorFees lists every doctor's fees (admin, finance).
func (t *Tariffs) AllDoctorFees(ctx context.Context, a authctx.Principal) ([]domain.DoctorFees, error) {
	if !canSeeAllFees(a) {
		return nil, domain.ErrForbidden
	}
	ds, err := t.doctors.Doctors(ctx, a)
	if err != nil {
		return nil, err
	}
	saved, err := t.store.AllDoctorFees(ctx, a.FacilityID)
	if err != nil {
		return nil, err
	}
	out := make([]domain.DoctorFees, 0, len(ds))
	for _, d := range ds {
		row, ok := saved[d.UserID]
		row.UserID, row.DoctorName, row.IsDefault = d.UserID, d.Name, !ok
		if !ok {
			row.Fees = domain.DefaultFees()
		}
		out = append(out, row)
	}
	return out, nil
}

// Tariffs returns the clinic's lab prices and letter fees. Staff, finance, admin and doctors read; a test without a clinic price shows its standard price.
func (t *Tariffs) Tariffs(ctx context.Context, a authctx.Principal) (domain.Tariffs, error) {
	if !a.HasFacility() || (a.Role != domain.RoleAdmin && a.Role != domain.RoleFinance && a.Role != domain.RoleStaff && a.Role != domain.RoleDoctor) {
		return domain.Tariffs{}, domain.ErrForbidden
	}
	return t.tariffs(ctx, a.FacilityID)
}

func (t *Tariffs) tariffs(ctx context.Context, facilityID string) (domain.Tariffs, error) {
	tests, err := t.labs.Tests(ctx, facilityID)
	if err != nil {
		return domain.Tariffs{}, err
	}
	prices, at1, err := t.store.LabPrices(ctx, facilityID)
	if err != nil {
		return domain.Tariffs{}, err
	}
	docs, at2, err := t.store.DocumentFees(ctx, facilityID)
	if err != nil {
		return domain.Tariffs{}, err
	}
	out := domain.Tariffs{DocumentFees: map[string]int64{}}
	for _, k := range domain.DocumentKinds {
		out.DocumentFees[k] = docs[k]
	}
	for _, x := range tests {
		x.Amount = x.StandardAmount
		if v, ok := prices[x.Code]; ok {
			x.Amount = v
		}
		out.Labs = append(out.Labs, x)
	}
	out.UpdatedAt = at1
	if at2 != nil && (at1 == nil || at2.After(*at1)) {
		out.UpdatedAt = at2
	}
	return out, nil
}

// SaveTariffs replaces the clinic's lab price overrides and letter fees (admin). Prices apply to new charges only.
func (t *Tariffs) SaveTariffs(ctx context.Context, a authctx.Principal, labs []domain.LabPrice, docs map[string]int64) (domain.Tariffs, error) {
	if !a.HasFacility() || a.Role != domain.RoleAdmin {
		return domain.Tariffs{}, domain.ErrForbidden
	}
	f := map[string]string{}
	tests, err := t.labs.Tests(ctx, a.FacilityID)
	if err != nil {
		return domain.Tariffs{}, err
	}
	known := map[string]bool{}
	for _, x := range tests {
		known[x.Code] = true
	}
	seen := map[string]bool{}
	unknown := false
	for i, l := range labs {
		k := "lab_prices[" + strconv.Itoa(i) + "]."
		switch {
		case !known[l.Code]:
			unknown = true
			f[k+"test_code"] = "unknown test"
		case seen[l.Code]:
			f[k+"test_code"] = "listed twice"
		}
		seen[l.Code] = true
		if l.Amount < domain.MinLabAmount || l.Amount > domain.MaxAmount {
			f[k+"amount"] = "At least Rp 1.000"
		}
	}
	for k, v := range docs {
		if !domain.ValidDocumentKind(k) {
			f["document_fees."+k] = "unknown letter kind"
		} else if v < 0 || v > domain.MaxDocumentFee {
			f["document_fees."+k] = "must be between 0 and 10,000,000"
		}
	}
	if len(f) > 0 {
		ve := &domain.ValidationError{Fields: f}
		if unknown && len(f) == 1 {
			ve.Code = "unknown_test"
		}
		return domain.Tariffs{}, ve
	}
	if err := t.store.ReplaceTariffs(ctx, a.FacilityID, labs, docs); err != nil {
		return domain.Tariffs{}, err
	}
	if err := t.rec(ctx, a, "tariffs.update", "tariffs", a.FacilityID, map[string]any{"lab_prices": len(labs), "document_fees": len(docs)}); err != nil {
		return domain.Tariffs{}, err
	}
	return t.tariffs(ctx, a.FacilityID)
}

// LabPrice is the price a new lab order is charged: the clinic's, or the standard one. For the labs module.
func (t *Tariffs) LabPrice(ctx context.Context, facilityID, testCode string) (int64, bool, error) {
	tr, err := t.tariffs(ctx, facilityID)
	if err != nil {
		return 0, false, err
	}
	for _, l := range tr.Labs {
		if l.Code == testCode {
			return l.Amount, l.BPJSCovered, nil
		}
	}
	return 0, false, domain.ErrUnknownTest
}

// DocumentFee is the fee of a letter kind (0 is free). For the documents module.
func (t *Tariffs) DocumentFee(ctx context.Context, facilityID, kind string) (int64, error) {
	docs, _, err := t.store.DocumentFees(ctx, facilityID)
	if err != nil {
		return 0, err
	}
	return docs[kind], nil
}

// RecapInput is GET /billing/recap.
type RecapInput struct{ From, To, DoctorID string }

// Recap sums the paid and open bills per doctor. A doctor only ever gets their own row and total.
func (t *Tariffs) Recap(ctx context.Context, a authctx.Principal, in RecapInput) (domain.Recap, error) {
	if !a.HasFacility() || (a.Role != domain.RoleAdmin && a.Role != domain.RoleStaff && a.Role != domain.RoleFinance && a.Role != domain.RoleDoctor) {
		return domain.Recap{}, domain.ErrForbidden
	}
	f := map[string]string{}
	from, err1 := time.Parse(domain.BillDateLayout, in.From)
	to, err2 := time.Parse(domain.BillDateLayout, in.To)
	switch {
	case err1 != nil:
		f["from"] = "required, YYYY-MM-DD"
	case err2 != nil:
		f["to"] = "required, YYYY-MM-DD"
	case to.Before(from):
		f["to"] = "must not be before from"
	case to.Sub(from) > (domain.MaxRecapDays-1)*24*time.Hour:
		f["to"] = fmt.Sprintf("range is at most %d days", domain.MaxRecapDays)
	}
	if in.DoctorID != "" && !uuidRe.MatchString(in.DoctorID) {
		f["doctor_id"] = "must be a valid id"
	}
	if len(f) > 0 {
		return domain.Recap{}, &domain.ValidationError{Fields: f}
	}
	doctorID := in.DoctorID
	own := a.Role == domain.RoleDoctor
	if own {
		doctorID = a.UserID
	}
	rows, err := t.store.Recap(ctx, a.FacilityID, in.From, in.To, doctorID)
	if err != nil {
		return domain.Recap{}, err
	}
	ds, err := t.doctors.Doctors(ctx, a)
	if err != nil {
		return domain.Recap{}, err
	}
	have := map[string]bool{}
	for _, r := range rows {
		have[r.DoctorID] = true
	}
	for _, d := range ds {
		if !have[d.UserID] && (doctorID == "" || doctorID == d.UserID) {
			rows = append(rows, domain.RecapRow{DoctorID: d.UserID, DoctorName: d.Name})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Collected != rows[j].Collected {
			return rows[i].Collected > rows[j].Collected
		}
		return rows[i].DoctorName < rows[j].DoctorName
	})
	out := domain.Recap{From: in.From, To: in.To, Rows: rows, Total: domain.RecapRow{DoctorName: "Total"}}
	for _, r := range rows {
		out.Total.Visits += r.Visits
		out.Total.Consultation += r.Consultation
		out.Total.Lab += r.Lab
		out.Total.Medicines += r.Medicines
		out.Total.Other += r.Other
		out.Total.Collected += r.Collected
		out.Total.Covered += r.Covered
		out.Total.Open += r.Open
	}
	return out, nil
}

// RecapCSV renders a recap as CSV with a UTF-8 BOM, and audits the export.
func (t *Tariffs) RecapCSV(ctx context.Context, a authctx.Principal, in RecapInput) ([]byte, error) {
	r, err := t.Recap(ctx, a, in)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString("\ufeff")
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{"Doctor", "Visits paid", "Consultation", "Lab", "Medicines", "Letters and other", "Collected", "Covered by BPJS", "Still open"})
	line := func(r domain.RecapRow) {
		n := func(v int64) string { return strconv.FormatInt(v, 10) }
		_ = w.Write([]string{CSVSafe(r.DoctorName), strconv.Itoa(r.Visits), n(r.Consultation), n(r.Lab), n(r.Medicines), n(r.Other), n(r.Collected), n(r.Covered), n(r.Open)})
	}
	for _, row := range r.Rows {
		line(row)
	}
	line(r.Total)
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, fmt.Errorf("recap csv: %w", err)
	}
	if err := t.rec(ctx, a, "bill.recap.export", "bill_recap", a.FacilityID, map[string]any{"from": in.From, "to": in.To, "rows": len(r.Rows)}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// CSVSafe stops a spreadsheet from running a cell as a formula: a leading = + - @ tab or CR gets a quote in front.
func CSVSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}
