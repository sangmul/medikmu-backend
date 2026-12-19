package pharmacyhttp

import (
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

func supplierBody(s domain.Supplier) map[string]any {
	return map[string]any{"id": s.ID, "name": s.Name, "whatsapp": nilIf(s.WhatsApp), "contact": nilIf(s.Contact), "credit_limit": s.CreditLimit, "verified": s.Verified,
		"discount": map[string]any{"pct": s.DiscountPct, "above": s.DiscountAbove}, "outstanding": s.Outstanding, "created_at": ts(s.CreatedAt)}
}

type supplierRequest struct {
	Name        string  `json:"name"`
	WhatsApp    *string `json:"whatsapp"`
	Contact     *string `json:"contact"`
	CreditLimit int64   `json:"credit_limit"`
	Verified    bool    `json:"verified"`
	Discount    *struct {
		Pct   float64 `json:"pct"`
		Above int64   `json:"above"`
	} `json:"discount"`
}

func (q supplierRequest) input() service.SupplierInput {
	in := service.SupplierInput{Name: q.Name, CreditLimit: q.CreditLimit, Verified: q.Verified}
	if q.WhatsApp != nil {
		in.WhatsApp = *q.WhatsApp
	}
	if q.Contact != nil {
		in.Contact = *q.Contact
	}
	if q.Discount != nil {
		in.DiscountPct, in.DiscountAbove = q.Discount.Pct, q.Discount.Above
	}
	return in
}

func (h *Handler) listSuppliers(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.SupplierList{Q: q.Get("q"), Cursor: q.Get("cursor")}
	var ok bool
	if in.Limit, ok = intParam(w, r, "limit"); !ok {
		return
	}
	switch q.Get("verified") {
	case "":
	case "true":
		t := true
		in.Verified = &t
	case "false":
		f := false
		in.Verified = &f
	default:
		writeError(w, r, &domain.ValidationError{Fields: map[string]string{"verified": "harus true atau false"}})
		return
	}
	p, err := h.svc.ListSuppliers(r.Context(), a, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]map[string]any, len(p.Suppliers))
	for i, s := range p.Suppliers {
		items[i] = supplierBody(s)
	}
	respond(w, http.StatusOK, map[string]any{"data": items, "next_cursor": page(p.Next)})
}

func (h *Handler) createSupplier(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in supplierRequest
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	s, err := h.svc.CreateSupplier(r.Context(), a, in.input())
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, supplierBody(s))
}

func (h *Handler) updateSupplier(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in supplierRequest
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	s, err := h.svc.UpdateSupplier(r.Context(), a, r.PathValue("id"), in.input())
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, supplierBody(s))
}

func (h *Handler) deleteSupplier(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	if err := h.svc.DeleteSupplier(r.Context(), a, r.PathValue("id")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
