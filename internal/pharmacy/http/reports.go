package pharmacyhttp

import (
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// reportSummary is GET /pharmacy/reports/summary.
func (h *Handler) reportSummary(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	rep, err := h.svc.Report(r.Context(), a, service.ReportRange{Period: q.Get("period"), From: q.Get("from"), To: q.Get("to")})
	if err != nil {
		writeError(w, r, err)
		return
	}
	byDay := make([]map[string]any, len(rep.ByDay))
	for i, d := range rep.ByDay {
		byDay[i] = map[string]any{"date": d.Date, "amount": d.Amount}
	}
	byMethod := make([]map[string]any, len(rep.ByMethod))
	for i, m := range rep.ByMethod {
		byMethod[i] = map[string]any{"method": m.Method, "amount": m.Amount}
	}
	top := make([]map[string]any, len(rep.Top))
	for i, t := range rep.Top {
		top[i] = map[string]any{"product_id": t.ProductID, "name": t.Name, "strength": nilIf(t.Strength), "units": t.Units, "amount": t.Amount}
	}
	var margin any
	if rep.Margin != nil {
		margin = *rep.Margin
	}
	respond(w, http.StatusOK, map[string]any{"range": map[string]any{"from": rep.From, "to": rep.To}, "gross": rep.Gross, "refunds": rep.Refunds, "revenue": rep.Revenue,
		"count": rep.Count, "average": rep.Average, "cogs": rep.COGS, "cost_missing": rep.CostMissing, "gross_profit": rep.GrossProfit, "margin": margin, "losses": rep.Losses,
		"losses_unknown": rep.LossesUnknown, "rx_revenue": rep.RxRevenue, "counter_revenue": rep.CounterRevenue, "bpjs_claim": rep.BPJSClaim, "units": rep.Units,
		"by_day": byDay, "by_method": byMethod, "top": top})
}

// salesCSV is GET /pharmacy/reports/sales.csv.
func (h *Handler) salesCSV(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	started := false
	err := h.svc.ExportSalesCSV(r.Context(), a, q.Get("from"), q.Get("to"), func() io.Writer {
		started = true
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="sales-`+strings.ReplaceAll(q.Get("from"), "/", "")+`.csv"`)
		w.Header().Set("Cache-Control", "no-store")
		return w
	})
	if err != nil {
		if started {
			slog.Error("sales export failed midway", "error", err) // the status line is already out
			return
		}
		writeError(w, r, err)
	}
}

// expiryRisk is GET /pharmacy/reports/expiry-risk.
func (h *Handler) expiryRisk(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	within, ok := intParam(w, r, "within_days")
	if !ok {
		return
	}
	limit, ok := intParam(w, r, "limit")
	if !ok {
		return
	}
	p, err := h.svc.ExpiryRisk(r.Context(), a, within, limit, r.URL.Query().Get("cursor"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	data := make([]map[string]any, len(p.Rows))
	for i, e := range p.Rows {
		var atCost any
		if e.ValueAtCost != nil {
			atCost = *e.ValueAtCost
		}
		data[i] = map[string]any{"product_id": e.ProductID, "name": e.Name, "strength": nilIf(e.Strength), "batch_id": e.BatchID, "batch_no": e.BatchNo, "expiry": e.Expiry,
			"days": e.Days, "qty": e.Qty, "value": e.Value, "value_at_cost": atCost, "expired": e.Expired}
	}
	respond(w, http.StatusOK, map[string]any{"data": data, "next_cursor": page(p.NextCursor),
		"totals": map[string]any{"expired_value": p.Totals.ExpiredValue, "expiring_value": p.Totals.ExpiringValue}})
}

// stockValuation is GET /pharmacy/reports/stock-valuation.
func (h *Handler) stockValuation(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	v, err := h.svc.StockValuation(r.Context(), a)
	if err != nil {
		writeError(w, r, err)
		return
	}
	groups := make([]map[string]any, len(v.ByGroup))
	for i, g := range v.ByGroup {
		groups[i] = map[string]any{"group": g.Group, "at_cost": g.AtCost, "at_price": g.AtPrice}
	}
	respond(w, http.StatusOK, map[string]any{"at_cost": map[string]any{"value": v.AtCost, "unknown": v.CostUnknown}, "at_price": v.AtPrice, "by_group": groups})
}
