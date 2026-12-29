package pharmacyhttp

import (
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// createSale is POST /pharmacy/sales (a counter sale).
func (h *Handler) createSale(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Cart []struct {
			ProductID string `json:"product_id"`
			Qty       int    `json:"qty"`
		} `json:"cart"`
		Method   string  `json:"method"`
		Paid     int64   `json:"paid"`
		Customer *string `json:"customer"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	ci := service.CounterInput{Method: in.Method, Paid: in.Paid, Customer: str(in.Customer)}
	for _, l := range in.Cart {
		ci.Cart = append(ci.Cart, service.CartLine{ProductID: l.ProductID, Qty: l.Qty})
	}
	sale, err := h.svc.CreateCounterSale(r.Context(), a, ci)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, saleBody(sale))
}

// listSales is GET /pharmacy/sales.
func (h *Handler) listSales(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, ok := intParam(w, r, "limit")
	if !ok {
		return
	}
	p, err := h.svc.ListSales(r.Context(), a, service.SaleList{From: q.Get("from"), To: q.Get("to"), Source: q.Get("source"), Method: q.Get("method"), State: q.Get("state"),
		Q: q.Get("q"), Limit: limit, Cursor: q.Get("cursor")})
	if err != nil {
		writeError(w, r, err)
		return
	}
	data := make([]map[string]any, len(p.Rows))
	for i, s := range p.Rows {
		data[i] = map[string]any{"id": s.ID, "number": s.Number, "at": ts(s.At), "source": s.Source, "rx_number": nilIf(s.RxNumber), "customer": s.Customer, "method": s.Method,
			"total": s.Total, "value": s.Value, "refunded": s.Refunded, "state": s.State, "served_by": s.ServedBy}
	}
	respond(w, http.StatusOK, map[string]any{"data": data, "next_cursor": page(p.NextCursor),
		"totals": map[string]any{"count": p.Totals.Count, "gross": p.Totals.Gross, "refunds": p.Totals.Refunds}})
}

// getSale is GET /pharmacy/sales/{id}.
func (h *Handler) getSale(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	s, err := h.svc.GetSale(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, saleBody(s))
}

// createReturn is POST /pharmacy/sales/{id}/returns.
func (h *Handler) createReturn(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Items []struct {
			ProductID string `json:"product_id"`
			Qty       int    `json:"qty"`
		} `json:"items"`
		Reason    string  `json:"reason"`
		Restock   bool    `json:"restock"`
		WitnessID *string `json:"witness_user_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	ri := service.ReturnIn{Reason: in.Reason, Restock: in.Restock, WitnessID: str(in.WitnessID)}
	for _, it := range in.Items {
		ri.Items = append(ri.Items, domain.ReturnLine{ProductID: it.ProductID, Qty: it.Qty})
	}
	res, err := h.svc.CreateReturn(r.Context(), a, r.PathValue("id"), ri)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, map[string]any{"return": returnBody(res.Return),
		"sale": map[string]any{"id": res.Sale.ID, "state": res.Sale.State, "refunded": res.Sale.Refunded}})
}
