package pharmacyhttp

import (
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

func creditBody(c domain.Credit) map[string]any {
	var qty any
	if c.Qty != nil {
		qty = *c.Qty
	}
	return map[string]any{"id": c.ID, "number": c.Number, "supplier_id": c.SupplierID, "po_number": nilIf(c.PONumber), "product_id": nilIf(c.ProductID), "qty": qty, "amount": c.Amount,
		"reason": c.Reason, "status": c.Status, "asked_at": c.AskedDate, "received_at": nilIf(c.ReceivedDate)}
}

func invoiceBody(v domain.Invoice) map[string]any {
	var mismatch, paidBy any
	if v.Mismatch != nil {
		mismatch = *v.Mismatch
	}
	if v.PaidBy != nil {
		paidBy = person(*v.PaidBy)
	}
	return map[string]any{"id": v.ID, "number": v.Number, "supplier_id": v.SupplierID, "po_number": nilIf(v.PONumber), "date": v.Date, "due": v.Due, "amount": v.Amount, "status": v.Status,
		"mismatch": mismatch, "overdue": v.Overdue, "paid_at": nilIf(v.PaidOn), "paid_by": paidBy}
}

func (h *Handler) receiveOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		DeliveryNote *string `json:"delivery_note"`
		WitnessID    *string `json:"witness_user_id"`
		Lines        []struct {
			ProductID string  `json:"product_id"`
			Received  int     `json:"received"`
			BatchNo   string  `json:"batch_no"`
			Expiry    string  `json:"expiry"`
			Shelf     *string `json:"shelf"`
			Problem   *string `json:"problem"`
		} `json:"lines"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	ri := domain.ReceiptInput{DeliveryNote: str(in.DeliveryNote), WitnessID: str(in.WitnessID)}
	for _, l := range in.Lines {
		ri.Lines = append(ri.Lines, domain.ReceiptLine{ProductID: l.ProductID, Received: l.Received, BatchNo: l.BatchNo, Expiry: l.Expiry, Shelf: str(l.Shelf), Problem: str(l.Problem)})
	}
	res, err := h.svc.ReceiveOrder(r.Context(), a, r.PathValue("id"), ri)
	if err != nil {
		writeError(w, r, err)
		return
	}
	batches := make([]map[string]any, len(res.Batches))
	for i, b := range res.Batches {
		batches[i] = batchBody(b)
	}
	respond(w, http.StatusCreated, map[string]any{"purchase_order": poBody(res.Order), "batches": batches,
		"receipt": map[string]any{"at": ts(res.Receipt.At), "delivery_note": nilIf(res.Receipt.DeliveryNote), "by": person(res.Receipt.By)}})
}

func (h *Handler) reportProblem(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Type         string  `json:"type"`
		ProductID    string  `json:"product_id"`
		BatchID      *string `json:"batch_id"`
		Choice       *string `json:"choice"`
		ChargedPrice *int64  `json:"charged_price"`
		Note         *string `json:"note"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	res, err := h.svc.ReportProblem(r.Context(), a, r.PathValue("id"), domain.ProblemInput{Type: in.Type, ProductID: in.ProductID, BatchID: str(in.BatchID), Choice: str(in.Choice),
		ChargedPrice: in.ChargedPrice, Note: str(in.Note)})
	if err != nil {
		writeError(w, r, err)
		return
	}
	p := res.Outcome.Problem
	var qty, credit any
	if p.Qty != nil {
		qty = *p.Qty
	}
	if res.Outcome.Credit != nil {
		c := creditBody(*res.Outcome.Credit)
		credit = map[string]any{"id": c["id"], "number": c["number"], "amount": c["amount"], "status": c["status"]}
	}
	respond(w, http.StatusCreated, map[string]any{
		"problem": map[string]any{"id": p.ID, "type": p.Type, "product_id": p.ProductID, "batch_id": nilIf(p.BatchID), "qty": qty, "choice": nilIf(p.Choice), "note": nilIf(p.Note),
			"credit_id": nilIf(p.CreditID), "at": ts(p.At), "by": person(p.By)},
		"next": res.Next, "supplier_message": res.Message, "supplier_whatsapp_url": nilIf(res.WhatsApp), "credit": credit})
}

func (h *Handler) listCredits(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, ok := intParam(w, r, "limit")
	if !ok {
		return
	}
	p, err := h.svc.ListCredits(r.Context(), a, q.Get("status"), q.Get("supplier_id"), limit, q.Get("cursor"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]map[string]any, len(p.Credits))
	for i, c := range p.Credits {
		items[i] = creditBody(c)
	}
	respond(w, http.StatusOK, map[string]any{"data": items, "next_cursor": page(p.Next), "open_total": p.OpenTotal})
}

func (h *Handler) receiveCredit(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct{}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	c, err := h.svc.ReceiveCredit(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, creditBody(c))
}

func (h *Handler) listInvoices(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, ok := intParam(w, r, "limit")
	if !ok {
		return
	}
	p, err := h.svc.ListInvoices(r.Context(), a, q.Get("status"), q.Get("supplier_id"), q.Get("due_before"), limit, q.Get("cursor"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]map[string]any, len(p.Invoices))
	for i, v := range p.Invoices {
		items[i] = invoiceBody(v)
	}
	respond(w, http.StatusOK, map[string]any{"data": items, "next_cursor": page(p.Next), "unpaid_total": p.UnpaidTotal})
}

func (h *Handler) createInvoice(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		SupplierID string  `json:"supplier_id"`
		Number     string  `json:"number"`
		PONumber   *string `json:"po_number"`
		Date       string  `json:"date"`
		Due        string  `json:"due"`
		Amount     int64   `json:"amount"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	v, err := h.svc.CreateInvoice(r.Context(), a, domain.InvoiceInput{SupplierID: in.SupplierID, Number: in.Number, PONumber: str(in.PONumber), Date: in.Date, Due: in.Due, Amount: in.Amount})
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, invoiceBody(v))
}

func (h *Handler) payInvoice(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		PaidOn    *string `json:"paid_on"`
		Method    *string `json:"method"`
		Reference *string `json:"reference"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	v, err := h.svc.PayInvoice(r.Context(), a, r.PathValue("id"), str(in.PaidOn), str(in.Method), str(in.Reference))
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, invoiceBody(v))
}
