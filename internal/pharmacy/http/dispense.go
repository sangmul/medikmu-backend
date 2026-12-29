package pharmacyhttp

import (
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

func saleBody(s domain.Sale) map[string]any {
	items := make([]map[string]any, len(s.Items))
	for i, it := range s.Items {
		items[i] = map[string]any{"product_id": it.ProductID, "name": it.Name, "strength": nilIf(it.Strength), "unit": it.Unit, "qty": it.Qty, "unit_price": it.UnitPrice}
	}
	fees := make([]map[string]any, len(s.Fees))
	for i, f := range s.Fees {
		fees[i] = map[string]any{"label": f.Label, "amount": f.Amount}
	}
	allocs := make([]map[string]any, len(s.Allocations))
	for i, a := range s.Allocations {
		var cost any
		if a.UnitCost != nil {
			cost = *a.UnitCost
		}
		allocs[i] = map[string]any{"product_id": a.ProductID, "batch_id": a.BatchID, "batch_no": a.BatchNo, "expiry": a.Expiry, "qty": a.Qty, "unit_cost": cost, "returned": a.Returned}
	}
	return map[string]any{"id": s.ID, "number": s.Number, "source": s.Source, "rx_number": nilIf(s.RxNumber), "at": ts(s.At), "customer": s.Customer, "method": s.Method,
		"items": items, "fees": fees, "value": s.Value, "total": s.Total, "paid": s.Paid, "change": s.Change, "bpjs_covered": s.BPJSCovered, "billing_note": nilIf(s.BillingNote),
		"cost": s.Cost, "cost_known": s.CostKnown, "allocations": allocs, "returns": returnsBody(s.Returns), "state": stateOf(s), "refunded": s.Refunded,
		"returnable": returnableBody(s.Returnable), "served_by": map[string]any{"user_id": nilIf(s.ServedByID), "full_name": s.ServedByName}}
}

func stateOf(s domain.Sale) string {
	if s.State == "" {
		return domain.StateComplete
	}
	return s.State
}

func returnableBody(rs []domain.Returnable) []map[string]any {
	out := make([]map[string]any, len(rs))
	for i, r := range rs {
		out[i] = map[string]any{"product_id": r.ProductID, "qty": r.Qty}
	}
	return out
}

func returnBody(r domain.SaleReturn) map[string]any {
	items := make([]map[string]any, len(r.Items))
	for i, it := range r.Items {
		items[i] = map[string]any{"product_id": it.ProductID, "name": it.Name, "qty": it.Qty, "amount": it.Amount}
	}
	return map[string]any{"id": r.ID, "at": ts(r.At), "by": map[string]any{"user_id": nilIf(r.ByID), "full_name": r.ByName}, "reason": r.Reason, "restock": r.Restock,
		"items": items, "amount": r.Amount, "cost": r.Cost}
}

func returnsBody(rs []domain.SaleReturn) []map[string]any {
	out := make([]map[string]any, len(rs))
	for i, r := range rs {
		out[i] = returnBody(r)
	}
	return out
}

// dispense is POST /pharmacy/prescriptions/{id}/dispense.
func (h *Handler) dispense(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Collector struct {
			Relation  string `json:"relation"`
			Name      string `json:"name"`
			IDChecked bool   `json:"id_checked"`
		} `json:"collector"`
		Payment struct {
			Covered bool   `json:"covered"`
			Billed  bool   `json:"billed"`
			Method  string `json:"method"`
			Paid    int64  `json:"paid"`
		} `json:"payment"`
		Fees []struct {
			Label  string `json:"label"`
			Amount int64  `json:"amount"`
		} `json:"fees"`
		BillingNote *string `json:"billing_note"`
		WitnessID   *string `json:"witness_user_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		invalid(w, r)
		return
	}
	di := service.DispenseInput{Relation: in.Collector.Relation, CollectorName: in.Collector.Name, IDChecked: in.Collector.IDChecked, Covered: in.Payment.Covered,
		Billed: in.Payment.Billed, Method: in.Payment.Method, Paid: in.Payment.Paid, BillingNote: str(in.BillingNote), WitnessID: str(in.WitnessID)}
	for _, f := range in.Fees {
		di.Fees = append(di.Fees, domain.SaleFee{Label: f.Label, Amount: f.Amount})
	}
	res, err := h.svc.Dispense(r.Context(), a, r.PathValue("id"), di)
	if err != nil {
		writeError(w, r, err)
		return
	}
	var sale, line any
	if res.Sale != nil {
		sale = saleBody(*res.Sale)
	}
	if res.VisitBillLineID != "" {
		line = res.VisitBillLineID
	}
	respond(w, http.StatusCreated, map[string]any{"prescription": map[string]any{"id": res.Rx.ID, "status": res.Rx.Status, "collected_by": nilIf(res.Rx.CollectedBy)},
		"sale": sale, "visit_bill_line_id": line})
}

// dispensePreview is GET /pharmacy/prescriptions/{id}/dispense-preview.
func (h *Handler) dispensePreview(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	p, err := h.svc.DispensePreview(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	lines := make([]map[string]any, len(p.Plan.Lines))
	for i, l := range p.Plan.Lines {
		lines[i] = map[string]any{"product_id": l.ProductID, "name": l.Name, "strength": nilIf(l.Strength), "unit": l.Unit, "qty": l.Qty, "unit_price": l.UnitPrice}
	}
	allocs := make([]map[string]any, len(p.Allocations))
	for i, al := range p.Allocations {
		allocs[i] = map[string]any{"batch_id": al.BatchID, "batch_no": al.BatchNo, "expiry": al.Expiry, "qty": al.Qty}
	}
	short := make([]map[string]any, len(p.Plan.Shortages))
	for i, s := range p.Plan.Shortages {
		short[i] = map[string]any{"product_id": s.ProductID, "name": s.Name, "need": s.Need, "have": s.Have}
	}
	unmatched := p.Plan.Unmatched
	if unmatched == nil {
		unmatched = []string{}
	}
	var visit any
	if p.Visit != nil {
		visit = map[string]any{"id": p.Visit.ID, "bill_status": p.Visit.BillStatus}
	}
	respond(w, http.StatusOK, map[string]any{"lines": lines, "allocations": allocs, "shortages": short, "unmatched": unmatched, "catalogue_value": p.Plan.Value,
		"needs_witness": p.NeedsWitness, "default_mode": p.DefaultMode, "visit": visit, "bpjs_patient": p.BPJSPatient})
}

// saleReceipt is GET /pharmacy/sales/{id}/receipt.
func (h *Handler) saleReceipt(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	rc, err := h.svc.SaleReceipt(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	s := rc.Sale
	items := make([]map[string]any, len(s.Items))
	for i, it := range s.Items {
		items[i] = map[string]any{"name": it.Name, "strength": nilIf(it.Strength), "qty": it.Qty, "unit_price": it.UnitPrice, "line_total": int64(it.Qty) * it.UnitPrice}
	}
	fees := make([]map[string]any, len(s.Fees))
	for i, f := range s.Fees {
		fees[i] = map[string]any{"label": f.Label, "amount": f.Amount}
	}
	respond(w, http.StatusOK, map[string]any{
		"pharmacy": map[string]any{"name": rc.Pharmacy.Name, "address": rc.Pharmacy.Address, "phone": rc.Pharmacy.Phone, "license_no": nilIf(rc.Pharmacy.License)},
		"number":   s.Number, "at": ts(s.At), "rx_number": nilIf(s.RxNumber), "customer": s.Customer, "served_by": s.ServedByName, "method": s.Method,
		"items": items, "fees": fees, "value": s.Value, "total": s.Total, "paid": s.Paid, "change": s.Change, "refunded": s.Refunded, "returns": returnsBody(s.Returns), "bpjs_covered": s.BPJSCovered,
		"billing_note": nilIf(s.BillingNote), "footer_note": nilIf(rc.FooterNote)})
}
