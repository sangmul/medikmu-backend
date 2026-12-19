package service

import (
	"bytes"
	"context"
	"encoding/csv"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const defaultBookLimit = 100

// ListControlledProducts lists the controlled products with their balance (pharmacist, admin).
func (s *Service) ListControlledProducts(ctx context.Context, who authctx.Principal) ([]domain.ControlledProduct, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return nil, err
	}
	return s.store.ControlledProducts(ctx, who.FacilityID)
}

// window turns from/to dates (YYYY-MM-DD, facility zone) into instants: [from 00:00, to+1 day 00:00).
func (s *Service) window(from, to string, f map[string]string) (*time.Time, *time.Time) {
	var a, b *time.Time
	if from != "" {
		if d, ok := parseDate(from); ok {
			t := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, s.zone)
			a = &t
		} else {
			f["from"] = "format YYYY-MM-DD"
		}
	}
	if to != "" {
		if d, ok := parseDate(to); ok {
			t := time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, s.zone)
			b = &t
		} else {
			f["to"] = "format YYYY-MM-DD"
		}
	}
	return a, b
}

func cursorAt(cursor string, f map[string]string) (*time.Time, string) {
	if cursor == "" {
		return nil, ""
	}
	parts, ok := decodeCursor(cursor, 2)
	at, err := time.Parse(time.RFC3339Nano, firstOf(parts))
	if !ok || err != nil || !uuidRe.MatchString(parts[1]) {
		f["cursor"] = "tidak valid"
		return nil, ""
	}
	return &at, parts[1]
}

// BookPage is a window of the stock book.
type BookPage struct {
	Product domain.Product
	Book    domain.StockBook
	Next    string
}

// StockBook returns the register of a controlled product (pharmacist, admin). Reading it is audited: it carries dispensing references.
func (s *Service) StockBook(ctx context.Context, who authctx.Principal, productID, from, to string, limit int, cursor string) (BookPage, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return BookPage{}, err
	}
	if !uuidRe.MatchString(productID) {
		return BookPage{}, domain.ErrProductNotFound
	}
	f := map[string]string{}
	q := domain.BookQuery{Limit: limit}
	q.From, q.To = s.window(from, to, f)
	q.AfterAt, q.AfterID = cursorAt(cursor, f)
	if limit < 0 || limit > MaxStockLimit {
		f["limit"] = "antara 1 dan 200"
	}
	if len(f) > 0 {
		return BookPage{}, &domain.ValidationError{Fields: f}
	}
	if q.Limit == 0 {
		q.Limit = defaultBookLimit
	}
	p, err := s.store.GetProduct(ctx, who.FacilityID, productID, s.today())
	if err != nil {
		return BookPage{}, err
	}
	if !p.Controlled {
		return BookPage{}, domain.ErrNotControlledProduct
	}
	book, err := s.store.StockBook(ctx, who.FacilityID, productID, q)
	if err != nil {
		return BookPage{}, err
	}
	page := BookPage{Product: p, Book: book}
	if len(book.Rows) > q.Limit {
		page.Book.Rows = book.Rows[:q.Limit]
		last := book.Rows[q.Limit-1]
		page.Next = encodeCursor(last.At.UTC().Format(time.RFC3339Nano), last.MovementID)
	}
	if err := s.rec(ctx, who, "controlled.register_read", "product", p.ID, nil); err != nil {
		return BookPage{}, err
	}
	return page, nil
}

// CountIn is a daily count request.
type CountIn struct {
	WitnessID string
	Lines     []domain.CountLine
}

// CreateCount records a daily count (pharmacist only), with a witness who is a different member.
func (s *Service) CreateCount(ctx context.Context, who authctx.Principal, in CountIn) (domain.Count, error) {
	if err := s.access(ctx, who, PH); err != nil {
		return domain.Count{}, err
	}
	switch {
	case in.WitnessID == "":
		return domain.Count{}, domain.ErrCountWitnessRequired
	case in.WitnessID == who.UserID:
		return domain.Count{}, domain.ErrWitnessSame
	}
	if err := s.checkWitness(ctx, who, in.WitnessID); err != nil {
		return domain.Count{}, err
	}
	f := map[string]string{}
	seen := map[string]bool{}
	lines := make([]domain.CountLine, 0, len(in.Lines))
	for i, l := range in.Lines {
		key := "lines[" + strconv.Itoa(i) + "]"
		if !uuidRe.MatchString(l.ProductID) {
			f[key+".product_id"] = "tidak valid"
		} else if seen[l.ProductID] {
			f[key+".product_id"] = "sudah ada di hitungan ini"
		}
		seen[l.ProductID] = true
		if l.Counted < 0 {
			f[key+".counted"] = "bilangan bulat, minimal 0"
		}
		l.Reason = strings.TrimSpace(l.Reason)
		if utf8.RuneCountInString(l.Reason) > 120 {
			f[key+".reason"] = "maksimal 120 karakter"
		}
		lines = append(lines, l)
	}
	if len(f) > 0 {
		return domain.Count{}, &domain.ValidationError{Fields: f}
	}
	if len(lines) == 0 {
		return domain.Count{}, domain.ErrCountIncomplete
	}
	c, err := s.store.CreateCount(ctx, who.FacilityID, who.UserID, in.WitnessID, lines)
	if err != nil {
		return domain.Count{}, err
	}
	return c, s.rec(ctx, who, "controlled.count", "controlled_count", c.ID, map[string]any{"lines": len(c.Lines), "differences": c.Differences, "witness_id": in.WitnessID})
}

// CountPage is a page of counts.
type CountPage struct {
	Counts []domain.Count
	Next   string
}

// ListCounts lists the daily counts (pharmacist, admin).
func (s *Service) ListCounts(ctx context.Context, who authctx.Principal, from, to string, limit int, cursor string) (CountPage, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return CountPage{}, err
	}
	f := map[string]string{}
	q := domain.CountQuery{Limit: limit}
	q.From, q.To = s.window(from, to, f)
	q.AfterAt, q.AfterID = cursorAt(cursor, f)
	if limit < 0 || limit > MaxStockLimit {
		f["limit"] = "antara 1 dan 200"
	}
	if len(f) > 0 {
		return CountPage{}, &domain.ValidationError{Fields: f}
	}
	if q.Limit == 0 {
		q.Limit = DefaultStockLimit
	}
	rows, err := s.store.ListCounts(ctx, who.FacilityID, q)
	if err != nil {
		return CountPage{}, err
	}
	page := CountPage{Counts: rows}
	if len(rows) > q.Limit {
		page.Counts = rows[:q.Limit]
		last := rows[q.Limit-1]
		page.Next = encodeCursor(last.At.UTC().Format(time.RFC3339Nano), last.ID)
	}
	return page, nil
}

// CreateControlledOrder drafts a controlled-drug order with its forms (pharmacist, admin; only the pharmacist signs).
func (s *Service) CreateControlledOrder(ctx context.Context, who authctx.Principal, supplierID string, lines []LineIn) (domain.PurchaseOrder, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return domain.PurchaseOrder{}, err
	}
	if !uuidRe.MatchString(supplierID) {
		return domain.PurchaseOrder{}, domain.ErrSupplierNotFound
	}
	ls, err := normalizeLines(lines, false)
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	o, err := s.store.CreateOrder(ctx, who.FacilityID, who.UserID, domain.NewOrder{SupplierID: supplierID, Kind: domain.KindControlled, Status: domain.PODraft, Lines: ls, FormYear: s.now().In(s.zone).Year()})
	if err != nil {
		return domain.PurchaseOrder{}, err
	}
	return o, s.poRec(ctx, who, "po.create", o)
}

// SignForm records that a form was signed in ink (pharmacist only); the SIPA number is read at signing time.
func (s *Service) SignForm(ctx context.Context, who authctx.Principal, poID, formID string) (domain.Form, error) {
	if err := s.access(ctx, who, PH); err != nil {
		return domain.Form{}, err
	}
	if !uuidRe.MatchString(poID) {
		return domain.Form{}, domain.ErrPONotFound
	}
	if !uuidRe.MatchString(formID) {
		return domain.Form{}, domain.ErrFormNotFound
	}
	sipa, err := s.store.Sipa(ctx, who.UserID)
	if err != nil {
		return domain.Form{}, err
	}
	if strings.TrimSpace(sipa) == "" {
		return domain.Form{}, domain.ErrSipaMissing
	}
	f, err := s.store.SignForm(ctx, who.FacilityID, who.UserID, poID, formID, strings.TrimSpace(sipa))
	if err != nil {
		return domain.Form{}, err
	}
	return f, s.rec(ctx, who, "order_form.sign", "order_form", f.ID, map[string]any{"number": f.Number, "po_id": poID})
}

// Stage is where a controlled order is in its flow.
type Stage struct {
	Stage    string
	Unsigned int
}

// OrderStage reports the stage of a controlled order (pharmacist, admin).
func (s *Service) OrderStage(ctx context.Context, who authctx.Principal, poID string) (Stage, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return Stage{}, err
	}
	o, err := s.loadOrder(ctx, who, poID)
	if err != nil {
		return Stage{}, err
	}
	if o.Kind != domain.KindControlled {
		return Stage{}, domain.ErrPONotFound
	}
	return Stage{Stage: domain.StageOf(o.Status, o.Reply != nil), Unsigned: unsigned(o)}, nil
}

func unsigned(o domain.PurchaseOrder) int {
	n := 0
	for _, f := range o.Forms {
		if f.SignedAt == nil {
			n++
		}
	}
	return n
}

// FormPrint returns the data to print an order form (pharmacist, admin).
func (s *Service) FormPrint(ctx context.Context, who authctx.Principal, formID string) (domain.FormPrint, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return domain.FormPrint{}, err
	}
	if !uuidRe.MatchString(formID) {
		return domain.FormPrint{}, domain.ErrFormNotFound
	}
	return s.store.FormPrint(ctx, who.FacilityID, formID)
}

// SipnapRow is one line of the monthly report.
type SipnapRow struct {
	At                             time.Time
	Product, Type, Ref, Pharmacist string
	Witness                        string
	Qty, Balance                   int
}

// Sipnap is the monthly report.
type Sipnap struct {
	Month    string
	Due      string
	DaysLeft int
	Rows     []SipnapRow
}

// SipnapReport builds the SIPNAP export of a month (pharmacist, admin). The export is audited.
func (s *Service) SipnapReport(ctx context.Context, who authctx.Principal, month string) (Sipnap, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return Sipnap{}, err
	}
	m, err := time.ParseInLocation("2006-01", month, s.zone)
	if err != nil {
		return Sipnap{}, &domain.ValidationError{Fields: map[string]string{"month": "format YYYY-MM"}}
	}
	rows, err := s.store.SipnapRows(ctx, who.FacilityID, m, m.AddDate(0, 1, 0))
	if err != nil {
		return Sipnap{}, err
	}
	now := s.now().In(s.zone)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.zone)
	due := domain.SipnapDue(today)
	out := Sipnap{Month: month, Due: due.Format("2006-01-02"), DaysLeft: int(due.Sub(today).Hours()/24 + 0.5)}
	for _, r := range rows {
		row := SipnapRow{At: r.At, Product: r.Product, Type: r.Type, Ref: r.Ref, Qty: r.Qty, Balance: r.Balance}
		if r.By != nil {
			row.Pharmacist = r.By.Name
		}
		if r.Witness != nil {
			row.Witness = r.Witness.Name
		}
		out.Rows = append(out.Rows, row)
	}
	return out, s.rec(ctx, who, "controlled.sipnap_export", "sipnap", month, map[string]any{"rows": len(out.Rows)})
}

// CSV renders the report; text cells that start like a formula are prefixed with an apostrophe.
func (s *Service) CSV(r Sipnap) []byte {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	_ = w.Write([]string{"Date and time", "Product", "Type", "Quantity", "Balance", "Reference", "Pharmacist", "Witness"})
	for _, x := range r.Rows {
		_ = w.Write([]string{x.At.In(s.zone).Format("2006-01-02 15:04"), safeCell(x.Product), x.Type, strconv.Itoa(x.Qty), strconv.Itoa(x.Balance), safeCell(x.Ref), safeCell(x.Pharmacist), safeCell(x.Witness)})
	}
	w.Flush()
	return b.Bytes()
}

func safeCell(v string) string {
	if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
		return "'" + v
	}
	return v
}
