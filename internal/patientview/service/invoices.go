package service

import (
	"context"
	"fmt"

	"github.com/sangmul/medikmu-backend/internal/patientview/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

// SetInvoices connects the billing module (#38). Without it the invoice endpoints answer nothing. It is set after construction
// because billing is built after the clinical stack.
func (s *Service) SetInvoices(inv domain.Invoices) { s.invoices = inv }

// InvoiceView is an invoice with what the app shows around it.
type InvoiceView struct {
	domain.Invoice
	FamilyMemberID string
	FacilityID     string
	FacilityName   string
	Status         string // unpaid | paid
	Payer          string // private | bpjs
	Paid           int64
}

func (s *Service) invoiceView(m domain.Member, l domain.Link, in domain.Invoice) InvoiceView {
	v := InvoiceView{Invoice: in, FamilyMemberID: m.ID, FacilityID: l.FacilityID, FacilityName: l.FacilityName, Status: "unpaid", Payer: "private"}
	if in.Paid {
		v.Status, v.Paid = "paid", in.Total
	}
	if in.BPJS {
		v.Payer = "bpjs"
	}
	return v
}

// InvoiceQuery is GET /me/invoices.
type InvoiceQuery struct {
	FamilyMemberID string
	Status         string // unpaid | paid | all
	Limit          int
	Cursor         string
}

// InvoicePage is a page of invoices.
type InvoicePage struct {
	Rows []InvoiceView
	Next string
}

// invoiceCap bounds how many bills of one facility are read for a list or a lookup.
const invoiceCap = 100

func (s *Service) loadInvoices(ctx context.Context, who authctx.Principal, m domain.Member, action string) ([]InvoiceView, error) {
	var out []InvoiceView
	if s.invoices == nil {
		return out, nil
	}
	for _, l := range m.Links {
		rows, err := s.invoices.Invoices(ctx, l.FacilityID, l.PatientID, invoiceCap)
		if err != nil {
			return nil, err
		}
		if err := s.read(ctx, who, l, action, "invoice", l.PatientID); err != nil {
			return nil, err
		}
		for _, in := range rows {
			out = append(out, s.invoiceView(m, l, in))
		}
	}
	sortedBy(out, func(a, b InvoiceView) bool {
		if a.IssuedOn != b.IssuedOn {
			return a.IssuedOn > b.IssuedOn
		}
		return a.Number > b.Number
	})
	return out, nil
}

// Invoices lists the bills of a family member across their facilities, newest first. The read is audited per facility.
func (s *Service) Invoices(ctx context.Context, who authctx.Principal, q InvoiceQuery) (InvoicePage, error) {
	m, err := s.member(ctx, who, q.FamilyMemberID)
	if err != nil {
		return InvoicePage{}, err
	}
	fields := map[string]string{}
	limit, offset := paging(fields, q.Limit, domain.DefaultListLimit, q.Cursor)
	if q.Status != "" && q.Status != "unpaid" && q.Status != "paid" && q.Status != "all" {
		fields["status"] = "must be unpaid, paid or all"
	}
	if err := invalid(fields); err != nil {
		return InvoicePage{}, err
	}
	all, err := s.loadInvoices(ctx, who, m, "invoice.list")
	if err != nil {
		return InvoicePage{}, err
	}
	want := q.Status
	if want == "" {
		want = "all"
	}
	var rows []InvoiceView
	for _, v := range all {
		if want == "all" || v.Status == want {
			rows = append(rows, v)
		}
	}
	page, next := window(rows, offset, limit)
	return InvoicePage{Rows: page, Next: next}, nil
}

// findInvoice locates an invoice among the caller's members' links. Another account's invoice is the same not-found.
func (s *Service) findInvoice(ctx context.Context, who authctx.Principal, id string) (InvoiceView, domain.Link, error) {
	if !patientCaller(who) {
		return InvoiceView{}, domain.Link{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) || s.invoices == nil {
		return InvoiceView{}, domain.Link{}, domain.ErrInvoiceNotFound
	}
	members, err := s.members.All(ctx, who.UserID)
	if err != nil {
		return InvoiceView{}, domain.Link{}, err
	}
	for _, m := range members {
		for _, l := range m.Links {
			rows, err := s.invoices.Invoices(ctx, l.FacilityID, l.PatientID, invoiceCap)
			if err != nil {
				return InvoiceView{}, domain.Link{}, err
			}
			for _, in := range rows {
				if in.ID == id {
					return s.invoiceView(m, l, in), l, nil
				}
			}
		}
	}
	return InvoiceView{}, domain.Link{}, domain.ErrInvoiceNotFound
}

// Invoice returns one invoice with its payment (audited).
func (s *Service) Invoice(ctx context.Context, who authctx.Principal, id string) (InvoiceView, error) {
	v, l, err := s.findInvoice(ctx, who, id)
	if err != nil {
		return InvoiceView{}, err
	}
	if err := s.read(ctx, who, l, "invoice.view", "invoice", v.ID); err != nil {
		return InvoiceView{}, err
	}
	return v, nil
}

// ReceiptTemplate is stamped in the receipt's metadata.
const ReceiptTemplate = "patient-receipt-1"

// Receipt renders the receipt of a paid invoice (ErrInvoiceNotPaid otherwise). Audited as an export.
func (s *Service) Receipt(ctx context.Context, who authctx.Principal, id string) (pdf.File, error) {
	v, l, err := s.findInvoice(ctx, who, id)
	if err != nil {
		return pdf.File{}, err
	}
	if v.Status != "paid" || v.Payment == nil {
		return pdf.File{}, domain.ErrInvoiceNotPaid
	}
	if err := s.read(ctx, who, l, "invoice.receipt", "invoice", v.ID); err != nil {
		return pdf.File{}, err
	}
	doc := pdf.New("Kwitansi "+v.Number, ReceiptTemplate)
	doc.Footer = l.FacilityName
	w := doc.NewWriter()
	pdf.Header(w, pdf.Letterhead{Name: l.FacilityName}, "Kwitansi")
	w.Pair("Nomor:", v.Number, pdf.Style{Bold: true})
	w.Pair("Tanggal:", dmy(v.IssuedOn), pdf.Style{})
	w.Pair("Dibayar:", dmy(day(v.Payment.PaidAt, l)), pdf.Style{})
	w.Pair("Metode:", methodLabel(v.Payment.Method), pdf.Style{})
	w.Rule()
	rows := make([][]string, len(v.Lines))
	for i, ln := range v.Lines {
		note := ""
		if ln.Covered {
			note = "Ditanggung"
		}
		rows[i] = []string{ln.Description, rupiah(ln.Amount), note}
	}
	w.Table([]pdf.Col{{Title: "Keterangan", Width: 280}, {Title: "Jumlah", Width: 110, Align: pdf.Right}, {Title: "", Width: 87}}, rows)
	w.Rule()
	w.Pair("Total dibayar:", rupiah(v.Payment.Amount), pdf.Style{Bold: true})
	return pdf.File{Name: pdf.FileName("kwitansi", v.Number), Data: doc.Bytes()}, nil
}

// PayInvoice is reserved until a payment provider is chosen: the owner gets ErrNotImplemented (501). The invoice must be the caller's.
func (s *Service) PayInvoice(ctx context.Context, who authctx.Principal, id string) error {
	if _, _, err := s.findInvoice(ctx, who, id); err != nil {
		return err
	}
	return domain.ErrNotImplemented
}

func methodLabel(m string) string {
	switch m {
	case "cash":
		return "Tunai"
	case "qris":
		return "QRIS"
	case "debit_card":
		return "Kartu debit"
	case "bpjs":
		return "BPJS"
	}
	return m
}

// rupiah formats 215000 as "Rp 215.000".
func rupiah(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := fmt.Sprint(n)
	out := ""
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			out += "."
		}
		out += string(c)
	}
	if neg {
		return "-Rp " + out
	}
	return "Rp " + out
}
