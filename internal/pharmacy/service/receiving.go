package service

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// ReceiptResult is what POST .../receipts returns.
type ReceiptResult struct {
	Order   domain.PurchaseOrder
	Batches []domain.Batch
	Receipt domain.Receipt
}

// ReceiveOrder books a delivery against an order (pharmacist, admin; a controlled-drug order: pharmacist with a witness).
func (s *Service) ReceiveOrder(ctx context.Context, who authctx.Principal, poID string, in domain.ReceiptInput) (ReceiptResult, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return ReceiptResult{}, err
	}
	if !uuidRe.MatchString(poID) {
		return ReceiptResult{}, domain.ErrPONotFound
	}
	f := map[string]string{}
	note := strings.TrimSpace(in.DeliveryNote)
	if utf8.RuneCountInString(note) > 60 {
		f["delivery_note"] = "maksimal 60 karakter"
	}
	in.DeliveryNote = note
	var lines []domain.ReceiptLine
	for i, l := range in.Lines {
		key := fmt.Sprintf("lines[%d]", i)
		if !uuidRe.MatchString(l.ProductID) {
			f[key+".product_id"] = "tidak valid"
		}
		if l.Received < 0 {
			f[key+".received"] = "bilangan bulat, minimal 1"
		}
		if l.Received == 0 {
			continue // a line that did not arrive is not part of the receipt
		}
		l.BatchNo = strings.TrimSpace(l.BatchNo)
		if n := utf8.RuneCountInString(l.BatchNo); n < 1 || n > 60 {
			f[key+".batch_no"] = "wajib diisi, maksimal 60 karakter"
		}
		if _, ok := parseDate(l.Expiry); !ok {
			f[key+".expiry"] = "format YYYY-MM-DD"
		}
		l.Shelf = strings.TrimSpace(l.Shelf)
		if utf8.RuneCountInString(l.Shelf) > 30 {
			f[key+".shelf"] = "maksimal 30 karakter"
		}
		l.Problem = strings.TrimSpace(l.Problem)
		if utf8.RuneCountInString(l.Problem) > 120 {
			f[key+".problem"] = "maksimal 120 karakter"
		}
		lines = append(lines, l)
	}
	if len(f) > 0 {
		return ReceiptResult{}, &domain.ValidationError{Fields: f}
	}
	if len(lines) == 0 {
		return ReceiptResult{}, domain.ErrNothingReceived
	}
	for _, l := range lines {
		if l.Expiry < s.today() {
			return ReceiptResult{}, domain.ErrBatchExpired
		}
	}
	o, err := s.store.GetOrder(ctx, who.FacilityID, poID)
	if err != nil {
		return ReceiptResult{}, err
	}
	controlled := o.Kind == domain.KindControlled
	if controlled {
		if who.Role != PH {
			return ReceiptResult{}, domain.ErrForbidden
		}
		if err := s.checkWitness(ctx, who, in.WitnessID); err != nil {
			return ReceiptResult{}, err
		}
	}
	in.Lines = lines
	order, batches, rc, err := s.store.ReceiveOrder(ctx, who.FacilityID, who.UserID, s.today(), poID, in, controlled)
	if err != nil {
		return ReceiptResult{}, err
	}
	held := 0
	for _, l := range lines {
		if l.Problem != "" {
			held++
		}
	}
	if err := s.rec(ctx, who, "po.receive", "purchase_order", order.ID, map[string]any{"number": order.Number, "lines": len(lines), "held": held, "status": order.Status}); err != nil {
		return ReceiptResult{}, err
	}
	return ReceiptResult{Order: order, Batches: batches, Receipt: rc}, nil
}

// ProblemResult is what POST .../problems returns.
type ProblemResult struct {
	Outcome  domain.ProblemOutcome
	Next     []string
	Message  string
	WhatsApp string
}

// ReportProblem records a delivery problem (pharmacist, admin).
func (s *Service) ReportProblem(ctx context.Context, who authctx.Principal, poID string, in domain.ProblemInput) (ProblemResult, error) {
	if err := s.access(ctx, who, PH, AD); err != nil {
		return ProblemResult{}, err
	}
	if !uuidRe.MatchString(poID) {
		return ProblemResult{}, domain.ErrPONotFound
	}
	f := map[string]string{}
	if _, ok := domain.ProblemTitles[in.Type]; !ok {
		f["type"] = "tidak dikenal"
	}
	if !uuidRe.MatchString(in.ProductID) {
		f["product_id"] = "tidak valid"
	}
	if in.BatchID != "" && !uuidRe.MatchString(in.BatchID) {
		f["batch_id"] = "tidak valid"
	}
	in.Note = strings.TrimSpace(in.Note)
	if n := utf8.RuneCountInString(in.Note); n > 200 || (in.Type != domain.ProblemShortExpiry && n < 3) {
		f["note"] = "3 sampai 200 karakter"
	}
	if len(f) > 0 {
		return ProblemResult{}, &domain.ValidationError{Fields: f}
	}
	if domain.QuarantineProblem(in.Type) && in.BatchID == "" {
		return ProblemResult{}, domain.ErrBatchRequired
	}
	out, err := s.store.ReportProblem(ctx, who.FacilityID, who.UserID, s.today(), poID, in)
	if err != nil {
		return ProblemResult{}, err
	}
	sup, err := s.store.GetSupplier(ctx, who.FacilityID, out.Order.SupplierID)
	if err != nil {
		return ProblemResult{}, err
	}
	var name string
	for _, l := range out.Order.Lines {
		if l.ProductID == in.ProductID {
			name = l.Name
			if l.Strength != "" {
				name += " " + l.Strength
			}
		}
	}
	res := ProblemResult{Outcome: out}
	res.Next, res.Message = problemTexts(in, out, name)
	if sup.WhatsApp != "" {
		res.WhatsApp = WhatsAppURL(sup.WhatsApp, res.Message)
	}
	meta := map[string]any{"number": out.Order.Number, "type": in.Type, "product_id": in.ProductID}
	if out.Credit != nil {
		meta["credit_id"] = out.Credit.ID
	}
	if err := s.rec(ctx, who, "po.problem", "purchase_order", out.Order.ID, meta); err != nil {
		return ProblemResult{}, err
	}
	return res, nil
}

// problemTexts builds the "what happens next" lines and the message for the supplier, so the web does not repeat the logic.
func problemTexts(in domain.ProblemInput, out domain.ProblemOutcome, name string) ([]string, string) {
	var next []string
	var b strings.Builder
	fmt.Fprintf(&b, "Masalah pada %s", out.Order.Number)
	if out.DeliveryNote != "" {
		fmt.Fprintf(&b, ", surat jalan %s", out.DeliveryNote)
	}
	b.WriteString("\n")
	title := domain.ProblemTitles[in.Type]
	switch in.Type {
	case domain.ProblemShort:
		fmt.Fprintf(&b, "%s: %s, %d.\n", title, name, out.Missing)
		switch in.Choice {
		case domain.ChoiceCredit:
			next = []string{"Stok tetap sesuai yang diterima.", fmt.Sprintf("%d yang kurang tidak dihitung.", out.Missing), "Nota kredit diminta: " + domain.FormatRupiah(out.Credit.Amount)}
			b.WriteString("Mohon kirim nota kredit.")
		case domain.ChoiceLater:
			next = []string{"Pesanan tetap terbuka menunggu sisa kiriman."}
			b.WriteString("Mohon kirim sisanya.")
		default:
			next = []string{fmt.Sprintf("Jumlah pesanan diturunkan sesuai yang diterima; %d yang kurang dibatalkan.", out.Missing)}
			b.WriteString("Sisa pesanan kami batalkan.")
		}
	case domain.ProblemWrongPrice:
		fmt.Fprintf(&b, "%s: %s ditagih %s.\n", title, name, domain.FormatRupiah(*in.ChargedPrice))
		next = []string{"Nota kredit diminta untuk selisih harga: " + domain.FormatRupiah(out.Credit.Amount)}
		b.WriteString("Mohon kirim nota kredit selisih harga.")
	default:
		fmt.Fprintf(&b, "%s: %s, batch %s.", title, name, out.BatchNo)
		if in.Note != "" {
			b.WriteString(" " + in.Note + ".")
		}
		b.WriteString("\nMohon tukar atau kirim nota kredit.")
		next = []string{"Batch " + out.BatchNo + " dikarantina dan tidak bisa dijual.", "Kembalikan barang atau minta nota kredit dari pemasok."}
	}
	return next, b.String()
}

// CreditPage is a page of credit notes.
type CreditPage struct {
	Credits   []domain.Credit
	Next      string
	OpenTotal int64
}

// ListCredits lists supplier credit notes (admin, pharmacist, finance).
func (s *Service) ListCredits(ctx context.Context, who authctx.Principal, status, supplierID string, limit int, cursor string) (CreditPage, error) {
	if err := s.access(ctx, who, AD, PH, FI); err != nil {
		return CreditPage{}, err
	}
	f := map[string]string{}
	if status != "" && status != domain.CreditAsked && status != domain.CreditReceived {
		f["status"] = "asked atau received"
	}
	if supplierID != "" && !uuidRe.MatchString(supplierID) {
		f["supplier_id"] = "tidak valid"
	}
	if limit < 0 || limit > MaxStockLimit {
		f["limit"] = "antara 1 dan 200"
	}
	q := domain.CreditQuery{Status: status, SupplierID: supplierID, Limit: limit}
	if cursor != "" {
		parts, ok := decodeCursor(cursor, 2)
		at, err := time.Parse(time.RFC3339Nano, firstOf(parts))
		if !ok || err != nil || !uuidRe.MatchString(parts[1]) {
			f["cursor"] = "tidak valid"
		} else {
			q.AfterAt, q.AfterID = &at, parts[1]
		}
	}
	if len(f) > 0 {
		return CreditPage{}, &domain.ValidationError{Fields: f}
	}
	if q.Limit == 0 {
		q.Limit = DefaultStockLimit
	}
	rows, open, err := s.store.ListCredits(ctx, who.FacilityID, q)
	if err != nil {
		return CreditPage{}, err
	}
	page := CreditPage{Credits: rows, OpenTotal: open}
	if len(rows) > q.Limit {
		page.Credits = rows[:q.Limit]
		last := rows[q.Limit-1]
		page.Next = encodeCursor(last.AskedAt.UTC().Format(time.RFC3339Nano), last.ID)
	}
	return page, nil
}

// ReceiveCredit marks a credit note received (pharmacist, admin, finance).
func (s *Service) ReceiveCredit(ctx context.Context, who authctx.Principal, id string) (domain.Credit, error) {
	if err := s.access(ctx, who, PH, AD, FI); err != nil {
		return domain.Credit{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Credit{}, domain.ErrCreditNotFound
	}
	c, err := s.store.ReceiveCredit(ctx, who.FacilityID, who.UserID, id)
	if err != nil {
		return domain.Credit{}, err
	}
	return c, s.rec(ctx, who, "credit.receive", "supplier_credit", c.ID, map[string]any{"number": c.Number, "amount": c.Amount})
}

// InvoicePage is a page of supplier invoices.
type InvoicePage struct {
	Invoices    []domain.Invoice
	Next        string
	UnpaidTotal int64
}

// ListInvoices lists supplier invoices (admin, finance, pharmacist).
func (s *Service) ListInvoices(ctx context.Context, who authctx.Principal, status, supplierID, dueBefore string, limit int, cursor string) (InvoicePage, error) {
	if err := s.access(ctx, who, AD, FI, PH); err != nil {
		return InvoicePage{}, err
	}
	f := map[string]string{}
	if status != "" && status != domain.InvoiceUnpaid && status != domain.InvoicePaid {
		f["status"] = "unpaid atau paid"
	}
	if supplierID != "" && !uuidRe.MatchString(supplierID) {
		f["supplier_id"] = "tidak valid"
	}
	if dueBefore != "" {
		if _, ok := parseDate(dueBefore); !ok {
			f["due_before"] = "format YYYY-MM-DD"
		}
	}
	if limit < 0 || limit > MaxStockLimit {
		f["limit"] = "antara 1 dan 200"
	}
	q := domain.InvoiceQuery{Status: status, SupplierID: supplierID, DueBefore: dueBefore, Limit: limit}
	if cursor != "" {
		parts, ok := decodeCursor(cursor, 2)
		if _, valid := parseDate(firstOf(parts)); !ok || !valid || !uuidRe.MatchString(parts[1]) {
			f["cursor"] = "tidak valid"
		} else {
			q.AfterDue, q.AfterID = parts[0], parts[1]
		}
	}
	if len(f) > 0 {
		return InvoicePage{}, &domain.ValidationError{Fields: f}
	}
	if q.Limit == 0 {
		q.Limit = DefaultStockLimit
	}
	rows, unpaid, err := s.store.ListInvoices(ctx, who.FacilityID, s.today(), q)
	if err != nil {
		return InvoicePage{}, err
	}
	page := InvoicePage{Invoices: rows, UnpaidTotal: unpaid}
	if len(rows) > q.Limit {
		page.Invoices = rows[:q.Limit]
		last := rows[q.Limit-1]
		page.Next = encodeCursor(last.Due, last.ID)
	}
	return page, nil
}

// CreateInvoice records a supplier invoice (admin, finance, pharmacist).
func (s *Service) CreateInvoice(ctx context.Context, who authctx.Principal, in domain.InvoiceInput) (domain.Invoice, error) {
	if err := s.access(ctx, who, AD, FI, PH); err != nil {
		return domain.Invoice{}, err
	}
	f := map[string]string{}
	if !uuidRe.MatchString(in.SupplierID) {
		return domain.Invoice{}, domain.ErrSupplierNotFound
	}
	in.Number = strings.TrimSpace(in.Number)
	if n := utf8.RuneCountInString(in.Number); n < 1 || n > 60 {
		f["number"] = "wajib diisi, maksimal 60 karakter"
	}
	in.PONumber = strings.TrimSpace(in.PONumber)
	d, ok1 := parseDate(in.Date)
	du, ok2 := parseDate(in.Due)
	if !ok1 {
		f["date"] = "format YYYY-MM-DD"
	}
	if !ok2 {
		f["due"] = "format YYYY-MM-DD"
	}
	if ok1 && ok2 && du.Before(d) {
		f["due"] = "tidak boleh sebelum tanggal faktur"
	}
	if in.Amount < 1 {
		f["amount"] = "harus lebih dari 0"
	}
	if len(f) > 0 {
		return domain.Invoice{}, &domain.ValidationError{Fields: f}
	}
	v, err := s.store.CreateInvoice(ctx, who.FacilityID, who.UserID, s.today(), in)
	if err != nil {
		return domain.Invoice{}, err
	}
	return v, s.rec(ctx, who, "invoice.create", "supplier_invoice", v.ID, map[string]any{"supplier_id": v.SupplierID, "amount": v.Amount})
}

// PayInvoice marks an invoice paid (admin, finance). The paid hook lets accounting post it; nothing is posted here.
func (s *Service) PayInvoice(ctx context.Context, who authctx.Principal, id, paidOn, method, reference string) (domain.Invoice, error) {
	if err := s.access(ctx, who, AD, FI); err != nil {
		return domain.Invoice{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Invoice{}, domain.ErrInvoiceNotFound
	}
	f := map[string]string{}
	if paidOn == "" {
		paidOn = s.today()
	} else if _, ok := parseDate(paidOn); !ok {
		f["paid_on"] = "format YYYY-MM-DD"
	}
	method, reference = strings.TrimSpace(method), strings.TrimSpace(reference)
	if utf8.RuneCountInString(method) > 30 {
		f["method"] = "maksimal 30 karakter"
	}
	if utf8.RuneCountInString(reference) > 60 {
		f["reference"] = "maksimal 60 karakter"
	}
	if len(f) > 0 {
		return domain.Invoice{}, &domain.ValidationError{Fields: f}
	}
	v, err := s.store.PayInvoice(ctx, who.FacilityID, who.UserID, s.today(), id, paidOn, method, reference)
	if err != nil {
		return domain.Invoice{}, err
	}
	if err := s.rec(ctx, who, "invoice.pay", "supplier_invoice", v.ID, map[string]any{"supplier_id": v.SupplierID, "amount": v.Amount}); err != nil {
		return domain.Invoice{}, err
	}
	if s.onInvoicePaid != nil {
		s.onInvoicePaid(ctx, who, v, method, reference)
	}
	return v, nil
}
