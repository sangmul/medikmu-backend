package pharmacyhttp

import (
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

func productBody(p domain.Product) map[string]any {
	var margin any
	if m, ok := domain.MarginPct(p.Price, p.LatestCost); ok {
		margin = m
	}
	var cost any
	if p.LatestCost != nil {
		cost = *p.LatestCost
	}
	return map[string]any{"id": p.ID, "medicine_id": nilIf(p.MedicineID), "name": p.Name, "strength": nilIf(p.Strength), "group": p.Group, "unit": p.Unit, "price": p.Price,
		"min_stock": p.MinStock, "rx_only": p.RxOnly, "active": p.Active, "controlled": p.Controlled, "controlled_kind": nilIf(p.ControlledKind), "emergency": p.Emergency,
		"supplier_id": nilIf(p.SupplierID), "sellable_qty": p.SellableQty, "total_qty": p.TotalQty, "stock_status": p.Status(), "nearest_expiry": nilIf(p.NearestExpiry),
		"latest_cost": cost, "margin_pct": margin, "created_at": ts(p.CreatedAt), "updated_at": ts(p.UpdatedAt)}
}

func person(p domain.Person) map[string]any {
	return map[string]any{"user_id": p.ID, "full_name": p.Name}
}

func batchBody(b domain.Batch) map[string]any {
	var cost any
	if b.UnitCost != nil {
		cost = *b.UnitCost
	}
	var q any
	if b.Quarantine != nil {
		q = map[string]any{"reason": b.Quarantine.Reason, "since": ts(b.Quarantine.Since), "by": person(b.Quarantine.By)}
	}
	return map[string]any{"id": b.ID, "product_id": b.ProductID, "product_name": b.ProductName, "strength": nilIf(b.Strength), "batch_no": b.BatchNo, "expiry": b.Expiry,
		"days_to_expiry": b.DaysToExp, "qty": b.Qty, "received_at": b.ReceivedAt, "unit_cost": cost, "shelf": nilIf(b.Shelf), "quarantine": q}
}

type productRequest struct {
	Name           string  `json:"name"`
	Strength       *string `json:"strength"`
	Group          string  `json:"group"`
	Unit           string  `json:"unit"`
	Price          int64   `json:"price"`
	MinStock       int     `json:"min_stock"`
	RxOnly         bool    `json:"rx_only"`
	Controlled     bool    `json:"controlled"`
	ControlledKind *string `json:"controlled_kind"`
	Emergency      bool    `json:"emergency"`
	SupplierID     *string `json:"supplier_id"`
	MedicineID     *string `json:"medicine_id"`
	Active         *bool   `json:"active"`
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (q productRequest) input() service.ProductInput {
	return service.ProductInput{Name: q.Name, Strength: str(q.Strength), Group: q.Group, Unit: q.Unit, Price: q.Price, MinStock: q.MinStock, RxOnly: q.RxOnly, Controlled: q.Controlled,
		ControlledKind: str(q.ControlledKind), Emergency: q.Emergency, SupplierID: str(q.SupplierID), MedicineID: str(q.MedicineID), Active: q.Active}
}

// boolParam reads an optional boolean query parameter; ok=false when it is present and not true or false (422 written).
func boolParam(w http.ResponseWriter, r *http.Request, name string) (*bool, bool) {
	switch r.URL.Query().Get(name) {
	case "":
		return nil, true
	case "true":
		t := true
		return &t, true
	case "false":
		f := false
		return &f, true
	}
	writeError(w, r, &domain.ValidationError{Fields: map[string]string{name: "harus true atau false"}})
	return nil, false
}

func (h *Handler) listProducts(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.ProductList{Q: q.Get("q"), Group: q.Get("group"), Status: q.Get("stock_status"), SupplierID: q.Get("supplier_id"), Cursor: q.Get("cursor")}
	var ok bool
	if in.Limit, ok = intParam(w, r, "limit"); !ok {
		return
	}
	for name, dst := range map[string]**bool{"active": &in.Active, "controlled": &in.Controlled, "emergency": &in.Emergency, "rx_only": &in.RxOnly} {
		if *dst, ok = boolParam(w, r, name); !ok {
			return
		}
	}
	p, err := h.svc.ListProducts(r.Context(), a, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]map[string]any, len(p.Products))
	for i, x := range p.Products {
		items[i] = productBody(x)
	}
	respond(w, http.StatusOK, map[string]any{"data": items, "next_cursor": page(p.Next)})
}

func (h *Handler) getProduct(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	d, err := h.svc.GetProduct(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	body := productBody(d.Product)
	batches := make([]map[string]any, len(d.Batches))
	for i, b := range d.Batches {
		batches[i] = batchBody(b)
	}
	body["batches"] = batches
	respond(w, http.StatusOK, body)
}

func (h *Handler) createProduct(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in productRequest
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	p, err := h.svc.CreateProduct(r.Context(), a, in.input())
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, productBody(p))
}

func (h *Handler) updateProduct(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in productRequest
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	p, err := h.svc.UpdateProduct(r.Context(), a, r.PathValue("id"), in.input())
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, productBody(p))
}

func (h *Handler) deleteProduct(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	if err := h.svc.DeleteProduct(r.Context(), a, r.PathValue("id")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
