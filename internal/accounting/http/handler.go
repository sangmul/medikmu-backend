// Package accountinghttp serves /accounting: the journal, reports, day closes and BPJS claims.
package accountinghttp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
	"github.com/sangmul/medikmu-backend/internal/accounting/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Accounting is the subset of the service the HTTP layer needs.
type Accounting interface {
	Accounts(a authctx.Principal) ([]domain.Account, error)
	Journal(ctx context.Context, a authctx.Principal, q service.JournalQuery) (service.JournalPage, error)
	CreateEntry(ctx context.Context, a authctx.Principal, in service.EntryInput) (domain.Entry, error)
	Reverse(ctx context.Context, a authctx.Principal, id string) (domain.Entry, error)
	ProfitAndLoss(ctx context.Context, a authctx.Principal, from, to string) (service.PnL, string, string, error)
	BalanceSheet(ctx context.Context, a authctx.Principal, asOf string) (service.Sheet, string, error)
	Overview(ctx context.Context, a authctx.Principal, days int) (service.Overview, error)
	DayClose(ctx context.Context, a authctx.Principal, date string) (service.DayView, error)
	CloseDay(ctx context.Context, a authctx.Principal, date string, in service.CloseInput) (domain.DayClose, error)
	ListDayCloses(ctx context.Context, a authctx.Principal, from, to, cursor string, limit int) (service.DayClosesPage, error)
	Unclaimed(ctx context.Context, a authctx.Principal) ([]service.Unclaimed, error)
	CreateClaim(ctx context.Context, a authctx.Principal, refs []service.ItemRef) (domain.Claim, error)
	ListClaims(ctx context.Context, a authctx.Principal, status, cursor string, limit int) (service.ClaimsPage, error)
	GetClaim(ctx context.Context, a authctx.Principal, id string) (domain.Claim, error)
	SubmitClaim(ctx context.Context, a authctx.Principal, id string) (domain.Claim, error)
	MarkClaimPaid(ctx context.Context, a authctx.Principal, id string, in service.PaidInput) (domain.Claim, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Accounting
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Accounting, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(pattern string, f http.HandlerFunc) { mux.Handle(pattern, auth(f)) }
	route("GET /api/v1/accounting/accounts", h.accounts)
	route("GET /api/v1/accounting/journal", h.journal)
	route("POST /api/v1/accounting/journal/entries", h.createEntry)
	route("POST /api/v1/accounting/journal/entries/{id}/reverse", h.reverse)
	route("GET /api/v1/accounting/reports/profit-and-loss", h.pnl)
	route("GET /api/v1/accounting/reports/balance-sheet", h.balanceSheet)
	route("GET /api/v1/accounting/overview", h.overview)
	route("GET /api/v1/accounting/day-close/{date}", h.dayClose)
	route("POST /api/v1/accounting/day-close/{date}", h.closeDay)
	route("GET /api/v1/accounting/day-closes", h.dayCloses)
	route("GET /api/v1/accounting/claims/unclaimed", h.unclaimed)
	route("GET /api/v1/accounting/claims", h.listClaims)
	route("POST /api/v1/accounting/claims", h.createClaim)
	route("GET /api/v1/accounting/claims/{id}", h.getClaim)
	route("POST /api/v1/accounting/claims/{id}/submit", h.submitClaim)
	route("POST /api/v1/accounting/claims/{id}/mark-paid", h.markPaid)
}

func principal(r *http.Request) authctx.Principal {
	a, _ := authctx.From(r.Context())
	return a
}

// fail maps a service error to a response. It returns after writing.
func fail(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		code := "invalid_request"
		if ve.Code != "" {
			code = ve.Code
		}
		msg := "Permintaan tidak valid."
		switch code {
		case "entry_unbalanced":
			msg = "Total debit dan kredit harus sama."
		case "reason_required":
			msg = "Selisih kas harus disertai alasan."
		case "claim_blocked":
			msg = "Ada item yang belum bisa diklaim."
		}
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, code, msg, ve.Fields)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses ke pembukuan.")
	case errors.Is(err, domain.ErrEntryNotFound):
		httpx.Error(w, http.StatusNotFound, "entry_not_found", "Jurnal tidak ditemukan.")
	case errors.Is(err, domain.ErrClaimNotFound):
		httpx.Error(w, http.StatusNotFound, "claim_not_found", "Klaim tidak ditemukan.")
	case errors.Is(err, domain.ErrAlreadyReversed):
		httpx.Error(w, http.StatusConflict, "already_reversed", "Jurnal ini sudah dibalik.")
	case errors.Is(err, domain.ErrMonthLocked):
		httpx.Error(w, http.StatusConflict, "month_locked", "Bulan ini sudah dikunci. Koreksi lewat jurnal balik di bulan yang masih terbuka.")
	case errors.Is(err, domain.ErrDayAlreadyClosed):
		httpx.Error(w, http.StatusConflict, "day_already_closed", "Hari ini sudah ditutup. Hanya jurnal balik yang dapat mengubahnya.")
	case errors.Is(err, domain.ErrItemAlreadyClaimed):
		httpx.Error(w, http.StatusConflict, "item_already_claimed", "Ada item yang sudah masuk klaim lain.")
	case errors.Is(err, domain.ErrInvalidTransition):
		httpx.Error(w, http.StatusConflict, "invalid_transition", "Status klaim tidak dapat diubah ke tahap ini.")
	case errors.Is(err, domain.ErrInvalidCursor):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", map[string]string{"cursor": "invalid"})
	default:
		slog.Error("accounting request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}

// decode reads an optional JSON body: an empty body is fine.
func decode(w http.ResponseWriter, r *http.Request, dst any, required bool) bool {
	err := httpx.DecodeJSON(w, r, dst)
	if err == nil || (!required && errors.Is(err, io.EOF)) {
		return true
	}
	httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan bukan JSON yang valid.")
	return false
}

func intParam(w http.ResponseWriter, v, name string) (int, bool) {
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", map[string]string{name: "must be a number"})
		return 0, false
	}
	return n, true
}

type accountJSON struct {
	Code string `json:"code"`
	Name string `json:"name"`
	Type string `json:"type"`
}

func (h *Handler) accounts(w http.ResponseWriter, r *http.Request) {
	as, err := h.svc.Accounts(principal(r))
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]accountJSON, len(as))
	for i, a := range as {
		out[i] = accountJSON{a.Code, a.Name, a.Type}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": out})
}

type lineJSON struct {
	Account string `json:"account"`
	Debit   int64  `json:"debit"`
	Credit  int64  `json:"credit"`
}

type entryJSON struct {
	ID       string     `json:"id"`
	At       time.Time  `json:"at"`
	Source   string     `json:"source"`
	Ref      string     `json:"ref"`
	Memo     string     `json:"memo"`
	Auto     bool       `json:"auto"`
	Reverses *string    `json:"reverses"`
	Lines    []lineJSON `json:"lines"`
}

func toEntry(e domain.Entry) entryJSON {
	out := entryJSON{ID: e.ID, At: e.At.UTC(), Source: e.Source, Ref: e.Ref, Memo: e.Memo, Auto: e.Auto, Lines: make([]lineJSON, len(e.Lines))}
	if e.Reverses != "" {
		r := e.Reverses
		out.Reverses = &r
	}
	for i, l := range e.Lines {
		out.Lines[i] = lineJSON{l.Account, l.Debit, l.Credit}
	}
	return out
}

func (h *Handler) journal(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := intParam(w, q.Get("limit"), "limit")
	if !ok {
		return
	}
	p, err := h.svc.Journal(r.Context(), principal(r), service.JournalQuery{From: q.Get("from"), To: q.Get("to"), Source: q.Get("source"), Account: q.Get("account"), Q: q.Get("q"), Cursor: q.Get("cursor"), Limit: limit})
	if err != nil {
		fail(w, err)
		return
	}
	data := make([]entryJSON, len(p.Entries))
	for i, e := range p.Entries {
		data[i] = toEntry(e)
	}
	var next *string
	if p.NextCursor != "" {
		next = &p.NextCursor
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": data, "next_cursor": next, "totals": map[string]int64{"debit": p.Debit, "credit": p.Credit}})
}

func (h *Handler) createEntry(w http.ResponseWriter, r *http.Request) {
	var body struct {
		At    *time.Time `json:"at"`
		Memo  string     `json:"memo"`
		Ref   string     `json:"ref"`
		Lines []lineJSON `json:"lines"`
	}
	if !decode(w, r, &body, true) {
		return
	}
	lines := make([]domain.Line, len(body.Lines))
	for i, l := range body.Lines {
		lines[i] = domain.Line{Account: l.Account, Debit: l.Debit, Credit: l.Credit}
	}
	e, err := h.svc.CreateEntry(r.Context(), principal(r), service.EntryInput{At: body.At, Memo: body.Memo, Ref: body.Ref, Line: lines})
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, toEntry(e))
}

func (h *Handler) reverse(w http.ResponseWriter, r *http.Request) {
	var body struct{}
	if !decode(w, r, &body, false) {
		return
	}
	e, err := h.svc.Reverse(r.Context(), principal(r), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, toEntry(e))
}

type reportLineJSON struct {
	Code   string `json:"code"`
	Name   string `json:"name"`
	Amount int64  `json:"amount"`
}

func toLines(in []service.ReportLine) []reportLineJSON {
	out := make([]reportLineJSON, len(in))
	for i, l := range in {
		out[i] = reportLineJSON{l.Code, l.Name, l.Amount}
	}
	return out
}

func (h *Handler) pnl(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p, from, to, err := h.svc.ProfitAndLoss(r.Context(), principal(r), q.Get("from"), q.Get("to"))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"from": from, "to": to, "revenue": toLines(p.Revenue), "total_revenue": p.TotalRevenue, "cost": p.Cost, "gross_profit": p.GrossProfit,
		"margin": p.Margin, "expenses": toLines(p.Expenses), "total_expenses": p.TotalExpenses, "net_profit": p.NetProfit,
	})
}

func (h *Handler) balanceSheet(w http.ResponseWriter, r *http.Request) {
	s, asOf, err := h.svc.BalanceSheet(r.Context(), principal(r), r.URL.Query().Get("as_of"))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"as_of": asOf, "assets": toLines(s.Assets), "total_assets": s.TotalAssets, "liabilities": toLines(s.Liabilities), "total_liabilities": s.TotalLiabilities,
		"equity": toLines(s.Equity), "total_equity": s.TotalEquity, "balanced": s.Balanced,
	})
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request) {
	days, ok := intParam(w, r.URL.Query().Get("days"), "days")
	if !ok {
		return
	}
	o, err := h.svc.Overview(r.Context(), principal(r), days)
	if err != nil {
		fail(w, err)
		return
	}
	per := make([]map[string]any, len(o.SalesPerDay))
	for i, d := range o.SalesPerDay {
		per[i] = map[string]any{"date": d.Date, "total": d.Total}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"from": o.From, "to": o.To, "sales_per_day": per,
		"by_method":       map[string]int64{"cash": o.Cash, "qris": o.QRIS, "card": o.Card, "insurers": o.Insurers},
		"receivable_bpjs": o.ReceivableBPJS, "cash_on_hand": o.CashOnHand, "bank": o.Bank, "open_bills": o.OpenBills,
	})
}

func toClose(c domain.DayClose) map[string]any {
	return map[string]any{
		"id": c.ID, "date": c.Date, "closed_at": c.ClosedAt.UTC(), "closed_by": map[string]string{"user_id": c.ClosedByID, "name": c.ClosedByName},
		"expected_cash": c.ExpectedCash, "counted_cash": c.CountedCash, "difference": c.Difference, "reason": c.Reason, "fees": c.Fees, "needs_review": c.NeedsReview,
	}
}

func (h *Handler) dayClose(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.DayClose(r.Context(), principal(r), r.PathValue("date"))
	if err != nil {
		fail(w, err)
		return
	}
	f := v.Figures
	var closeJSON any
	if v.Close != nil {
		closeJSON = toClose(*v.Close)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"date": v.Date, "close": closeJSON, "figures": map[string]any{
		"cash": f.Cash, "qris": f.QRIS, "card": f.Card, "insurers": f.Insurers, "fees": f.Fees, "expected_cash": f.ExpectedCash,
		"prescriptions": f.Prescriptions, "other_sales": f.OtherSales, "total_sales": f.TotalSales, "open_bills": f.OpenBills,
	}})
}

func (h *Handler) closeDay(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CountedCash *float64 `json:"counted_cash"`
		Reason      string   `json:"reason"`
	}
	if !decode(w, r, &body, true) {
		return
	}
	if body.CountedCash == nil || *body.CountedCash != math.Trunc(*body.CountedCash) {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", map[string]string{"counted_cash": "must be whole rupiah"})
		return
	}
	c, err := h.svc.CloseDay(r.Context(), principal(r), r.PathValue("date"), service.CloseInput{CountedCash: int64(*body.CountedCash), Reason: body.Reason})
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, toClose(c))
}

func (h *Handler) dayCloses(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := intParam(w, q.Get("limit"), "limit")
	if !ok {
		return
	}
	p, err := h.svc.ListDayCloses(r.Context(), principal(r), q.Get("from"), q.Get("to"), q.Get("cursor"), limit)
	if err != nil {
		fail(w, err)
		return
	}
	data := make([]map[string]any, len(p.Data))
	for i, c := range p.Data {
		data[i] = toClose(c)
	}
	var next *string
	if p.NextCursor != "" {
		next = &p.NextCursor
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": data, "next_cursor": next})
}

type dxJSON struct {
	Code    string `json:"code"`
	Title   string `json:"title"`
	Primary bool   `json:"primary"`
}

func toItem(it domain.ClaimItem) map[string]any {
	dx := make([]dxJSON, len(it.Dx))
	for i, d := range it.Dx {
		dx[i] = dxJSON{d.Code, d.Title, d.Primary}
	}
	return map[string]any{"kind": it.Kind, "id": it.ID, "label": it.Label, "amount": it.Amount, "date": it.Date, "dx": dx}
}

func toClaim(c domain.Claim) map[string]any {
	items := make([]map[string]any, len(c.Items))
	for i, it := range c.Items {
		items[i] = toItem(it)
	}
	return map[string]any{"id": c.ID, "number": c.Number, "from": c.From, "to": c.To, "items": items, "total": c.Total, "status": c.Status,
		"reference": c.Reference, "created_at": c.CreatedAt.UTC(), "submitted_at": c.SubmittedAt, "paid_at": c.PaidAt}
}

func (h *Handler) unclaimed(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.Unclaimed(r.Context(), principal(r))
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]map[string]any, len(items))
	for i, it := range items {
		m := toItem(it.ClaimItem)
		if it.Problem != "" {
			m["claim_problem"] = it.Problem
		} else {
			m["claim_problem"] = nil
		}
		out[i] = m
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) createClaim(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Items []struct {
			Kind string `json:"kind"`
			ID   string `json:"id"`
		} `json:"items"`
	}
	if !decode(w, r, &body, true) {
		return
	}
	refs := make([]service.ItemRef, len(body.Items))
	for i, it := range body.Items {
		refs[i] = service.ItemRef{Kind: it.Kind, ID: it.ID}
	}
	c, err := h.svc.CreateClaim(r.Context(), principal(r), refs)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, toClaim(c))
}

func (h *Handler) listClaims(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := intParam(w, q.Get("limit"), "limit")
	if !ok {
		return
	}
	p, err := h.svc.ListClaims(r.Context(), principal(r), q.Get("status"), q.Get("cursor"), limit)
	if err != nil {
		fail(w, err)
		return
	}
	data := make([]map[string]any, len(p.Data))
	for i, c := range p.Data {
		data[i] = toClaim(c)
	}
	var next *string
	if p.NextCursor != "" {
		next = &p.NextCursor
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": data, "next_cursor": next})
}

func (h *Handler) getClaim(w http.ResponseWriter, r *http.Request) {
	c, err := h.svc.GetClaim(r.Context(), principal(r), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, toClaim(c))
}

func (h *Handler) submitClaim(w http.ResponseWriter, r *http.Request) {
	var body struct{}
	if !decode(w, r, &body, false) {
		return
	}
	c, err := h.svc.SubmitClaim(r.Context(), principal(r), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, toClaim(c))
}

func (h *Handler) markPaid(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PaidOn    string `json:"paid_on"`
		Reference string `json:"reference"`
	}
	if !decode(w, r, &body, false) {
		return
	}
	c, err := h.svc.MarkClaimPaid(r.Context(), principal(r), r.PathValue("id"), service.PaidInput{PaidOn: body.PaidOn, Reference: body.Reference})
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, toClaim(c))
}
