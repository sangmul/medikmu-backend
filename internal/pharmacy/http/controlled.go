package pharmacyhttp

import (
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

func formBody(f domain.Form) map[string]any {
	var by any
	if f.SignedBy != nil {
		by = person(*f.SignedBy)
	}
	ids := f.ProductIDs
	if ids == nil {
		ids = []string{}
	}
	return map[string]any{"id": f.ID, "kind": f.Kind, "number": f.Number, "product_ids": ids, "copies": f.Copies, "signed_at": tsPtr(f.SignedAt), "signed_by": by, "sipa": nilIf(f.SIPA)}
}

func controlledBody(o domain.PurchaseOrder) any {
	if o.Kind != domain.KindControlled {
		return nil
	}
	forms := make([]map[string]any, len(o.Forms))
	for i, f := range o.Forms {
		forms[i] = formBody(f)
	}
	return map[string]any{"forms": forms}
}

func countBody(c domain.Count) map[string]any {
	lines := make([]map[string]any, len(c.Lines))
	for i, l := range c.Lines {
		lines[i] = map[string]any{"product_id": l.ProductID, "expected": l.Expected, "counted": l.Counted, "reason": nilIf(l.Reason)}
	}
	return map[string]any{"id": c.ID, "at": ts(c.At), "by": person(c.By), "witness": person(c.Witness), "differences": c.Differences, "lines": lines}
}

func (h *Handler) controlledProducts(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	ps, err := h.svc.ListControlledProducts(r.Context(), a)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]map[string]any, len(ps))
	for i, p := range ps {
		var last any
		if p.LastCount != nil {
			last = map[string]any{"at": ts(p.LastCount.At), "counted": p.LastCount.Counted, "expected": p.LastCount.Expected}
		}
		items[i] = map[string]any{"product_id": p.ProductID, "name": p.Name, "strength": nilIf(p.Strength), "unit": p.Unit, "kind": p.Kind, "balance": p.Balance, "last_count": last}
	}
	respond(w, http.StatusOK, map[string]any{"data": items})
}

func (h *Handler) stockBook(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, ok := intParam(w, r, "limit")
	if !ok {
		return
	}
	p, err := h.svc.StockBook(r.Context(), a, r.PathValue("product_id"), q.Get("from"), q.Get("to"), limit, q.Get("cursor"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	rows := make([]map[string]any, len(p.Book.Rows))
	for i, b := range p.Book.Rows {
		var by, wit any
		if b.By != nil {
			by = person(*b.By)
		}
		if b.Witness != nil {
			wit = person(*b.Witness)
		}
		rows[i] = map[string]any{"movement_id": b.MovementID, "at": ts(b.At), "type": b.Type, "qty": b.Qty, "balance": b.Balance, "ref": nilIf(b.Ref), "reason": nilIf(b.Reason), "batch_no": b.BatchNo, "by": by, "witness": wit}
	}
	respond(w, http.StatusOK, map[string]any{"product": map[string]any{"id": p.Product.ID, "name": p.Product.Name, "strength": nilIf(p.Product.Strength), "kind": p.Product.ControlledKind},
		"opening_balance": p.Book.Opening, "closing_balance": p.Book.Closing, "data": rows, "next_cursor": page(p.Next)})
}

func (h *Handler) createCount(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		WitnessID string `json:"witness_user_id"`
		Lines     []struct {
			ProductID string  `json:"product_id"`
			Counted   *int    `json:"counted"`
			Reason    *string `json:"reason"`
		} `json:"lines"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	ci := service.CountIn{WitnessID: in.WitnessID}
	for _, l := range in.Lines {
		if l.Counted == nil { // a line without a number is an incomplete count, not a zero
			writeError(w, r, domain.ErrCountIncomplete)
			return
		}
		ci.Lines = append(ci.Lines, domain.CountLine{ProductID: l.ProductID, Counted: *l.Counted, Reason: str(l.Reason)})
	}
	c, err := h.svc.CreateCount(r.Context(), a, ci)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, countBody(c))
}

func (h *Handler) listCounts(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, ok := intParam(w, r, "limit")
	if !ok {
		return
	}
	p, err := h.svc.ListCounts(r.Context(), a, q.Get("from"), q.Get("to"), limit, q.Get("cursor"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]map[string]any, len(p.Counts))
	for i, c := range p.Counts {
		items[i] = countBody(c)
	}
	respond(w, http.StatusOK, map[string]any{"data": items, "next_cursor": page(p.Next)})
}

func (h *Handler) createControlledOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		SupplierID string        `json:"supplier_id"`
		Lines      []lineRequest `json:"lines"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	o, err := h.svc.CreateControlledOrder(r.Context(), a, in.SupplierID, lineIns(in.Lines, false))
	h.writeOrder(w, r, http.StatusCreated, o, err)
}

func (h *Handler) signForm(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct{}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	f, err := h.svc.SignForm(r.Context(), a, r.PathValue("po_id"), r.PathValue("form_id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, formBody(f))
}

func (h *Handler) orderStage(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	st, err := h.svc.OrderStage(r.Context(), a, r.PathValue("po_id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"stage": st.Stage, "stages": domain.Stages, "unsigned_forms": st.Unsigned})
}

func (h *Handler) formPrint(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	p, err := h.svc.FormPrint(r.Context(), a, r.PathValue("form_id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	lines := make([]map[string]any, len(p.Lines))
	for i, l := range p.Lines {
		lines[i] = map[string]any{"product_id": l.ProductID, "name": l.Name, "strength": nilIf(l.Strength), "unit": l.Unit, "qty": l.Qty}
	}
	respond(w, http.StatusOK, map[string]any{"number": p.Form.Number, "kind": p.Form.Kind, "copies": p.Form.Copies, "po_number": p.PONumber, "supplier": p.Supplier, "facility": p.Facility,
		"pharmacist": nilIf(p.Pharmacist), "sipa": nilIf(p.Form.SIPA), "signed_at": tsPtr(p.Form.SignedAt), "lines": lines})
}

func (h *Handler) sipnap(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	rep, err := h.svc.SipnapReport(r.Context(), a, r.URL.Query().Get("month"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	if r.URL.Query().Get("format") == "csv" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="sipnap-`+rep.Month+`.csv"`)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(h.svc.CSV(rep)) // #nosec G705 -- text/csv download, cells are formula-escaped, not HTML
		return
	}
	rows := make([]map[string]any, len(rep.Rows))
	for i, x := range rep.Rows {
		rows[i] = map[string]any{"at": ts(x.At), "product": x.Product, "type": x.Type, "qty": x.Qty, "balance": x.Balance, "ref": nilIf(x.Ref), "pharmacist": nilIf(x.Pharmacist), "witness": nilIf(x.Witness)}
	}
	respond(w, http.StatusOK, map[string]any{"month": rep.Month, "due": map[string]any{"date": rep.Due, "days_left": rep.DaysLeft}, "rows": rows})
}
