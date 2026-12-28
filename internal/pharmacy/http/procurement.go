package pharmacyhttp

import (
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

func tsPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ts(*t)
}

func poBody(o domain.PurchaseOrder) map[string]any {
	lines := make([]map[string]any, len(o.Lines))
	for i, l := range o.Lines {
		lines[i] = map[string]any{"product_id": l.ProductID, "name": l.Name, "strength": nilIf(l.Strength), "unit": l.Unit, "qty": l.Qty, "unit_cost": l.UnitCost, "received": l.Received, "note": nilIf(l.Note)}
	}
	var rep, reply, replyKind any
	if o.Rep != nil {
		rep = map[string]any{"name": o.Rep.Name, "phone": nilIf(o.Rep.Phone), "taken_at": tsp(o.Rep.TakenAt), "delivery": nilIf(o.Rep.Delivery), "note": nilIf(o.Rep.Note)}
	}
	if r := o.Reply; r != nil {
		ls := make([]map[string]any, len(r.Lines))
		for i, l := range r.Lines {
			var price any
			if l.Price != nil {
				price = *l.Price
			}
			ls[i] = map[string]any{"product_id": l.ProductID, "can_supply": l.CanSupply, "price": price, "note": nilIf(l.Note)}
		}
		reply = map[string]any{"lines": ls, "delivery_date": nilIf(r.DeliveryDate), "delivery_time": nilIf(r.DeliveryTime), "courier": nilIf(r.Courier), "text": r.Text, "at": tsp(r.At), "replied_by_user_id": nilIf(r.ByUserID), "replied_by_name": nilIf(r.ByName)}
		replyKind = o.ReplyKind
	}
	receipts := make([]map[string]any, len(o.Receipts))
	for i, r := range o.Receipts {
		receipts[i] = map[string]any{"id": r.ID, "at": ts(r.At), "delivery_note": nilIf(r.DeliveryNote), "by_user_id": nilIf(r.ByUserID), "received_by_name": nilIf(r.ByName), "witness_user_id": nilIf(r.WitnessID), "witness_name": nilIf(r.WitnessName)}
	}
	problems := make([]map[string]any, len(o.Problems))
	for i, p := range o.Problems {
		var qty any
		if p.Qty != nil {
			qty = *p.Qty
		}
		problems[i] = map[string]any{"id": p.ID, "at": ts(p.At), "type": p.Type, "product_id": p.ProductID, "batch_id": nilIf(p.BatchID), "qty": qty,
			"choice": nilIf(p.Choice), "note": nilIf(p.Note), "credit_id": nilIf(p.CreditID), "by_user_id": nilIf(p.ByUserID), "reported_by_name": nilIf(p.ByName)}
	}
	return map[string]any{"id": o.ID, "number": o.Number, "supplier": map[string]any{"id": o.SupplierID, "name": o.SupplierName, "whatsapp": nilIf(o.SupplierWA)},
		"status": o.Status, "kind": o.Kind, "lines": lines, "subtotal": o.Subtotal(), "discount": o.Discount, "total": o.Total(), "created_at": ts(o.CreatedAt), "sent_at": tsPtr(o.SentAt),
		"receipts": receipts, "reply": reply, "reply_kind": replyKind, "problems": problems, "rep": rep, "controlled": controlledBody(o)}
}

type lineRequest struct {
	ProductID string `json:"product_id"`
	Qty       int    `json:"qty"`
	UnitCost  int64  `json:"unit_cost"`
	UnitPrice int64  `json:"unit_price"` // rep orders call the unit cost the unit price
}

func lineIns(in []lineRequest, rep bool) []service.LineIn {
	out := make([]service.LineIn, len(in))
	for i, l := range in {
		cost := l.UnitCost
		if rep {
			cost = l.UnitPrice
		}
		out[i] = service.LineIn{ProductID: l.ProductID, Qty: l.Qty, UnitCost: cost}
	}
	return out
}

func (h *Handler) reorderSuggestions(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	ro, err := h.svc.Reorder(r.Context(), a)
	if err != nil {
		writeError(w, r, err)
		return
	}
	groups := make([]map[string]any, len(ro.Suggestions))
	for i, g := range ro.Suggestions {
		lines := make([]map[string]any, len(g.Lines))
		for j, l := range g.Lines {
			lines[j] = map[string]any{"product_id": l.ProductID, "name": l.Name, "strength": nilIf(l.Strength), "sellable_qty": l.SellableQty, "min_stock": l.MinStock, "on_order": l.OnOrder, "on_order_draft": l.OnOrderDraft,
				"suggested_qty": l.SuggestedQty, "unit_cost": l.UnitCost}
		}
		groups[i] = map[string]any{"supplier_id": g.SupplierID, "supplier_name": g.SupplierName, "lines": lines}
	}
	respond(w, http.StatusOK, map[string]any{"suggestions": groups, "unassigned": ro.Unassigned})
}

func (h *Handler) listOrders(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.POList{Status: q.Get("status"), SupplierID: q.Get("supplier_id"), From: q.Get("from"), To: q.Get("to"), Q: q.Get("q"), Cursor: q.Get("cursor")}
	var ok bool
	if in.Limit, ok = intParam(w, r, "limit"); !ok {
		return
	}
	p, err := h.svc.ListOrders(r.Context(), a, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]map[string]any, len(p.Orders))
	for i, o := range p.Orders {
		items[i] = poBody(o)
	}
	respond(w, http.StatusOK, map[string]any{"data": items, "next_cursor": page(p.Next)})
}

func (h *Handler) getOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	o, err := h.svc.GetOrder(r.Context(), a, r.PathValue("id"))
	h.writeOrder(w, r, http.StatusOK, o, err)
}

func (h *Handler) writeOrder(w http.ResponseWriter, r *http.Request, status int, o domain.PurchaseOrder, err error) {
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, status, poBody(o))
}

func (h *Handler) createOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		SupplierID string        `json:"supplier_id"`
		Lines      []lineRequest `json:"lines"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	o, err := h.svc.CreateOrder(r.Context(), a, in.SupplierID, lineIns(in.Lines, false))
	h.writeOrder(w, r, http.StatusCreated, o, err)
}

func (h *Handler) updateOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Lines []lineRequest `json:"lines"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	o, err := h.svc.UpdateOrderLines(r.Context(), a, r.PathValue("id"), lineIns(in.Lines, false))
	h.writeOrder(w, r, http.StatusOK, o, err)
}

func (h *Handler) deleteOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	if err := h.svc.DeleteOrder(r.Context(), a, r.PathValue("id")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) sendOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	s, err := h.svc.SendOrder(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	body := poBody(s.Order)
	body["whatsapp_text"], body["whatsapp_url"] = s.Text, s.URL
	respond(w, http.StatusOK, body)
}

func (h *Handler) closeOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	o, err := h.svc.CloseOrder(r.Context(), a, r.PathValue("id"), in.Reason)
	h.writeOrder(w, r, http.StatusOK, o, err)
}

func (h *Handler) declineOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Text string `json:"text"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	o, err := h.svc.DeclineOrder(r.Context(), a, r.PathValue("id"), in.Text)
	h.writeOrder(w, r, http.StatusOK, o, err)
}

func (h *Handler) replyOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Lines []struct {
			ProductID string  `json:"product_id"`
			CanSupply int     `json:"can_supply"`
			Price     *int64  `json:"price"`
			Note      *string `json:"note"`
		} `json:"lines"`
		DeliveryDate *string `json:"delivery_date"`
		DeliveryTime *string `json:"delivery_time"`
		Courier      *string `json:"courier"`
		Text         string  `json:"text"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	ri := service.ReplyIn{DeliveryDate: str(in.DeliveryDate), DeliveryTime: str(in.DeliveryTime), Courier: str(in.Courier), Text: in.Text}
	for _, l := range in.Lines {
		ri.Lines = append(ri.Lines, service.ReplyLineIn{ProductID: l.ProductID, CanSupply: l.CanSupply, Price: l.Price, Note: str(l.Note)})
	}
	o, err := h.svc.RecordReply(r.Context(), a, r.PathValue("id"), ri)
	h.writeOrder(w, r, http.StatusOK, o, err)
}

func (h *Handler) createRepOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		SupplierID string `json:"supplier_id"`
		Rep        struct {
			Name     string  `json:"name"`
			Phone    *string `json:"phone"`
			Delivery *string `json:"delivery"`
			Note     *string `json:"note"`
		} `json:"rep"`
		Lines []lineRequest `json:"lines"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	o, err := h.svc.CreateRepOrder(r.Context(), a, service.RepIn{SupplierID: in.SupplierID, Name: in.Rep.Name, Phone: str(in.Rep.Phone), Delivery: str(in.Rep.Delivery),
		Note: str(in.Rep.Note), Lines: lineIns(in.Lines, true)})
	h.writeOrder(w, r, http.StatusCreated, o, err)
}

func (h *Handler) reviewRepOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	rv, err := h.svc.ReviewRepOrder(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	lines := make([]map[string]any, len(rv.Lines))
	for i, l := range rv.Lines {
		var last, pct any
		if l.LastPrice != nil {
			last = *l.LastPrice
		}
		if l.Pct != nil {
			pct = *l.Pct
		}
		lines[i] = map[string]any{"product_id": l.ProductID, "last_price": last, "tag": l.Tag, "pct": pct, "cold_box": l.ColdBox}
	}
	checks := make([]map[string]any, len(rv.Checks))
	for i, c := range rv.Checks {
		checks[i] = map[string]any{"id": c.ID, "title": c.Title, "detail": c.Detail, "ok": c.OK}
	}
	respond(w, http.StatusOK, map[string]any{"lines": lines, "subtotal": rv.Subtotal, "discount": rv.Discount, "total": rv.Total, "checks": checks, "clear": rv.Clear})
}

func (h *Handler) confirmRepOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Pin string `json:"pin"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	o, err := h.svc.ConfirmRepOrder(r.Context(), a, r.PathValue("id"), in.Pin)
	h.writeOrder(w, r, http.StatusOK, o, err)
}

func (h *Handler) rejectRepOrder(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	o, err := h.svc.RejectRepOrder(r.Context(), a, r.PathValue("id"), in.Reason)
	h.writeOrder(w, r, http.StatusOK, o, err)
}

func (h *Handler) setPin(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Pin     string  `json:"pin"`
		Current *string `json:"current_pin"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	if err := h.svc.SetPin(r.Context(), a, in.Pin, str(in.Current)); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// retryAfter is the Retry-After header value in whole seconds, rounded up.
func retryAfter(d time.Duration) string {
	return strconv.Itoa(int((d + time.Second - 1) / time.Second))
}
