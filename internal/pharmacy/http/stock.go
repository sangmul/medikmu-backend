package pharmacyhttp

import (
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

func movementBody(m domain.Movement) map[string]any {
	var cost, witness any
	if m.UnitCost != nil {
		cost = *m.UnitCost
	}
	if m.Witness != nil {
		witness = person(*m.Witness)
	}
	return map[string]any{"id": m.ID, "product_id": m.ProductID, "product_name": m.ProductName, "batch_no": m.BatchNo, "type": m.Type, "qty": m.Qty, "reason": nilIf(m.Reason),
		"ref": nilIf(m.Ref), "unit_cost": cost, "witness": witness, "by": person(m.By), "at": ts(m.At)}
}

func changeBody(c service.StockChange) map[string]any {
	return map[string]any{"batch": batchBody(c.Batch), "movement": movementBody(c.Movement)}
}

func (h *Handler) listBatches(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.BatchList{ProductID: q.Get("product_id"), State: q.Get("state"), Q: q.Get("q"), Cursor: q.Get("cursor")}
	var ok bool
	if in.Limit, ok = intParam(w, r, "limit"); !ok {
		return
	}
	if in.WithinDays, ok = intParam(w, r, "expiring_within_days"); !ok {
		return
	}
	p, err := h.svc.ListBatches(r.Context(), a, in)
	h.writeBatches(w, r, p, err)
}

func (h *Handler) listQuarantine(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	p, err := h.svc.ListQuarantine(r.Context(), a)
	h.writeBatches(w, r, p, err)
}

func (h *Handler) writeBatches(w http.ResponseWriter, r *http.Request, p service.BatchPage, err error) {
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]map[string]any, len(p.Batches))
	for i, b := range p.Batches {
		items[i] = batchBody(b)
	}
	respond(w, http.StatusOK, map[string]any{"data": items, "next_cursor": page(p.Next)})
}

func (h *Handler) receiveStock(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		ProductID string  `json:"product_id"`
		BatchNo   string  `json:"batch_no"`
		Expiry    string  `json:"expiry"`
		Qty       int     `json:"qty"`
		UnitCost  *int64  `json:"unit_cost"`
		Shelf     *string `json:"shelf"`
		Reason    string  `json:"reason"`
		Witness   *string `json:"witness_user_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	c, err := h.svc.ReceiveStock(r.Context(), a, service.ReceiveInput{ProductID: in.ProductID, BatchNo: in.BatchNo, Expiry: in.Expiry, Qty: in.Qty, UnitCost: in.UnitCost,
		Shelf: str(in.Shelf), Reason: in.Reason, WitnessID: str(in.Witness)})
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, changeBody(c))
}

func (h *Handler) adjustBatch(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Counted *int    `json:"counted"`
		Reason  string  `json:"reason"`
		Witness *string `json:"witness_user_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil || in.Counted == nil {
		invalid(w, r)
		return
	}
	c, err := h.svc.AdjustBatch(r.Context(), a, r.PathValue("id"), *in.Counted, in.Reason, str(in.Witness))
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, changeBody(c))
}

func (h *Handler) writeOffBatch(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Reason  string  `json:"reason"`
		Witness *string `json:"witness_user_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	c, err := h.svc.WriteOffBatch(r.Context(), a, r.PathValue("id"), in.Reason, str(in.Witness))
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, changeBody(c))
}

func (h *Handler) holdBatch(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	b, err := h.svc.HoldBatch(r.Context(), a, r.PathValue("id"), in.Reason)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, batchBody(b))
}

func (h *Handler) releaseBatch(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	if r.ContentLength != 0 { // the body is `{}`; anything else is a malformed request
		var in struct{}
		if err := httpx.DecodeJSON(w, r, &in); err != nil {
			invalid(w, r)
			return
		}
	}
	b, err := h.svc.ReleaseBatch(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, batchBody(b))
}

func (h *Handler) listMovements(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.MovementList{ProductID: q.Get("product_id"), BatchNo: q.Get("batch_no"), Type: q.Get("type"), Ref: q.Get("ref"), From: q.Get("from"), To: q.Get("to"), Q: q.Get("q"), Cursor: q.Get("cursor")}
	var ok bool
	if in.Limit, ok = intParam(w, r, "limit"); !ok {
		return
	}
	p, err := h.svc.ListMovements(r.Context(), a, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]map[string]any, len(p.Movements))
	for i, m := range p.Movements {
		items[i] = movementBody(m)
	}
	respond(w, http.StatusOK, map[string]any{"data": items, "next_cursor": page(p.Next)})
}

func (h *Handler) stockSummary(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	s, err := h.svc.StockSummary(r.Context(), a)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"products": s.Products, "out": s.Out, "low": s.Low, "expiring_soon_batches": s.ExpiringSoonBatches, "expired_batches": s.ExpiredBatches,
		"quarantined_batches": s.QuarantinedBatches, "stock_value_at_cost": map[string]any{"value": s.ValueAtCost, "unknown": s.CostUnknown}, "stock_value_at_price": s.ValueAtPrice})
}

func (h *Handler) listWitnesses(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	ws, err := h.svc.Witnesses(r.Context(), a)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]map[string]any, len(ws))
	for i, x := range ws {
		items[i] = map[string]any{"user_id": x.ID, "full_name": x.Name, "role": x.Role}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": items})
}
