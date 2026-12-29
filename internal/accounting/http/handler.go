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
	Month(ctx context.Context, a authctx.Principal, month string) (service.MonthView, error)
	Confirm(ctx context.Context, a authctx.Principal, month, check string, on bool) (service.MonthView, error)
	Prepare(ctx context.Context, a authctx.Principal, month string) (service.MonthView, error)
	Lock(ctx context.Context, a authctx.Principal, month string) (service.MonthView, error)
	InventoryValue(ctx context.Context, a authctx.Principal) (service.Value, error)
	UnpostedStock(ctx context.Context, a authctx.Principal, from, to string) ([]domain.Movement, []domain.Movement, error)
	PostStock(ctx context.Context, a authctx.Principal, ids []string) (domain.Entry, error)
	PayRules(ctx context.Context, a authctx.Principal) (domain.PayRules, error)
	UpdatePayRules(ctx context.Context, a authctx.Principal, in service.PayRulesInput) (domain.PayRules, error)
	Earnings(ctx context.Context, a authctx.Principal, month, doctor string) (service.EarningsResult, error)
	Statement(ctx context.Context, a authctx.Principal, month, doctor string) ([]byte, string, error)
	Accrue(ctx context.Context, a authctx.Principal, doctorID, month string) (domain.Payout, error)
	PayPayout(ctx context.Context, a authctx.Principal, id, paidOn string) (domain.Payout, error)
	ListPayouts(ctx context.Context, a authctx.Principal, q service.PayoutsQuery) (service.PayoutsPage, error)
	TaxRules(ctx context.Context, a authctx.Principal) ([]service.TaxRuleView, error)
	UpdateTaxRules(ctx context.Context, a authctx.Principal, changes map[string]service.TaxRuleChange) ([]service.TaxRuleView, error)
	Withholding(ctx context.Context, a authctx.Principal, month string) (service.Withholding, error)
	WithholdingCSV(ctx context.Context, a authctx.Principal, month string) ([]byte, string, error)
	SetDoctorTaxID(ctx context.Context, a authctx.Principal, doctorID, taxID string) (string, error)
	SetOwnTaxID(ctx context.Context, a authctx.Principal, taxID string) (string, error)
	SendSlip(ctx context.Context, a authctx.Principal, doctorID string, year int) (domain.TaxSlip, error)
	PayTax(ctx context.Context, a authctx.Principal, month, reference string) (domain.TaxPayment, error)
	Obligations(ctx context.Context, a authctx.Principal, month string) (service.Obligations, error)
	MarkFiled(ctx context.Context, a authctx.Principal, key, reference string) (domain.TaxFiling, error)
	Unfile(ctx context.Context, a authctx.Principal, key string) error
	Tick(ctx context.Context, a authctx.Principal, key string, on bool) error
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
	route("GET /api/v1/accounting/months/{month}", h.month)
	route("PUT /api/v1/accounting/months/{month}/confirmations/{checkId}", h.confirm)
	route("POST /api/v1/accounting/months/{month}/prepare", h.prepare)
	route("POST /api/v1/accounting/months/{month}/lock", h.lock)
	route("GET /api/v1/accounting/inventory-value", h.inventoryValue)
	route("GET /api/v1/accounting/stock-adjustments/unposted", h.unposted)
	route("POST /api/v1/accounting/stock-adjustments/post", h.postStock)
	route("GET /api/v1/accounting/pay-rules", h.payRules)
	route("PUT /api/v1/accounting/pay-rules", h.updatePayRules)
	route("GET /api/v1/accounting/doctor-earnings", h.earnings)
	route("GET /api/v1/accounting/doctor-earnings/statement", h.statement)
	route("GET /api/v1/accounting/payouts", h.listPayouts)
	route("POST /api/v1/accounting/payouts", h.createPayout)
	route("POST /api/v1/accounting/payouts/{id}/pay", h.payPayout)
	route("GET /api/v1/accounting/tax/rules", h.taxRules)
	route("PUT /api/v1/accounting/tax/rules", h.updateTaxRules)
	route("GET /api/v1/accounting/tax/withholding", h.withholding)
	route("PUT /api/v1/accounting/tax/doctors/{userId}/tax-id", h.doctorTaxID)
	route("PUT /api/v1/me/tax-id", h.ownTaxID)
	route("POST /api/v1/accounting/tax/slips", h.sendSlip)
	route("POST /api/v1/accounting/tax/payments", h.payTax)
	route("GET /api/v1/accounting/tax/obligations", h.obligations)
	route("POST /api/v1/accounting/tax/filings", h.markFiled)
	route("DELETE /api/v1/accounting/tax/filings/{key}", h.unfile)
	route("PUT /api/v1/accounting/tax/ticks/{key}", h.tick)
}

func principal(r *http.Request) authctx.Principal {
	a, _ := authctx.From(r.Context())
	return a
}

// fail maps a service error to a response. It returns after writing.
func fail(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	var mne *domain.MonthNotEndedError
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
		case "checks_not_ready":
			msg = "Masih ada pemeriksaan yang belum selesai."
		case "month_not_ended":
			msg = "Bulan ini berakhir pada " + ve.Fields["ends"] + ". Penutupan dapat disiapkan mulai " + ve.Fields["from"] + "."
		case "not_manual_check":
			msg = "Pemeriksaan ini dihitung otomatis dan tidak dapat dicentang."
		case "invalid_tax_id":
			msg = "NPWP/NIK harus terdiri dari 15 atau 16 digit."
		case "invalid_key":
			msg = "Kunci kewajiban pajak tidak valid."
		case "unknown_rule":
			msg = "Aturan pajak tidak dikenal."
		case "unvalued_movement":
			msg = "Ada mutasi stok yang belum punya harga pokok."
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
	case errors.Is(err, domain.ErrUserNotFound):
		httpx.Error(w, http.StatusNotFound, "user_not_found", "Dokter tidak ditemukan.")
	case errors.Is(err, domain.ErrPayoutNotFound):
		httpx.Error(w, http.StatusNotFound, "payout_not_found", "Pembayaran tidak ditemukan.")
	case errors.Is(err, domain.ErrAlreadyPaid):
		httpx.Error(w, http.StatusConflict, "already_paid", "Honor ini sudah dibayar.")
	case errors.Is(err, domain.ErrAlreadySetAside):
		httpx.Error(w, http.StatusConflict, "already_set_aside", "Bulan ini sudah dicadangkan untuk dokter tersebut.")
	case errors.Is(err, domain.ErrNothingEarned):
		httpx.Error(w, http.StatusUnprocessableEntity, "nothing_earned", "Tidak ada honor yang diperoleh bulan ini.")
	case errors.As(err, &mne):
		httpx.Error(w, http.StatusConflict, "month_not_ended", "Bulan ini berakhir pada "+mne.Ends+". Cadangkan mulai "+mne.From+", setelah semua biaya masuk.")
	case errors.Is(err, domain.ErrNotPrepared):
		httpx.Error(w, http.StatusConflict, "not_prepared", "Seseorang harus menyiapkan penutupan terlebih dahulu.")
	case errors.Is(err, domain.ErrSamePerson):
		httpx.Error(w, http.StatusForbidden, "same_person", "Orang yang menyiapkan penutupan tidak dapat menyetujuinya. Minta orang lain untuk mengunci.")
	case errors.Is(err, domain.ErrAlreadyPosted):
		httpx.Error(w, http.StatusConflict, "already_posted", "Mutasi stok ini sudah dibukukan.")
	case errors.Is(err, domain.ErrNoPharmacy):
		httpx.Error(w, http.StatusNotFound, "pharmacy_not_enabled", "Fasilitas ini tidak memiliki stok apotek.")
	case errors.Is(err, domain.ErrSlipAlreadySent):
		httpx.Error(w, http.StatusConflict, "slip_already_sent", "Bukti potong tahun ini sudah ditandai terkirim.")
	case errors.Is(err, domain.ErrNoTaxID):
		httpx.Error(w, http.StatusUnprocessableEntity, "no_tax_id", "Dokter ini belum memiliki NPWP/NIK. Aturan pemotongan lain bisa berlaku, sesuai penasihat pajak Anda. Bukti potong belum dikirim.")
	case errors.Is(err, domain.ErrNothingOwed):
		httpx.Error(w, http.StatusUnprocessableEntity, "nothing_owed", "Belum ada pajak yang harus dibayar. Pajak jatuh tempo setelah honor dokter dibayarkan untuk bulan tersebut.")
	case errors.Is(err, domain.ErrTaxPaid):
		httpx.Error(w, http.StatusConflict, "already_paid", "Pajak bulan ini sudah ditandai lunas.")
	case errors.Is(err, domain.ErrAlreadyFiled):
		httpx.Error(w, http.StatusConflict, "already_filed", "SPT ini sudah ditandai dilaporkan.")
	case errors.Is(err, domain.ErrNoEncryptionKey):
		httpx.Error(w, http.StatusServiceUnavailable, "encryption_not_configured", "Penyimpanan NPWP/NIK belum dikonfigurasi di server.")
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

type actorJSON struct {
	UserID string `json:"user_id"`
	Name   string `json:"name"`
}

func toMonth(v service.MonthView) map[string]any {
	checks := make([]map[string]any, len(v.Checks))
	for i, c := range v.Checks {
		var action any
		if c.ActionLabel != "" {
			action = map[string]string{"label": c.ActionLabel, "to": c.ActionTo}
		}
		checks[i] = map[string]any{"id": c.ID, "title": c.Title, "state": c.State, "manual": c.Manual, "detail": c.Detail, "action": action}
	}
	var prepBy, lock any
	if v.Close.PreparedAt != nil {
		prepBy = actorJSON{v.Close.PreparedByID, v.Close.PreparedBy}
	}
	if v.Close.LockedAt != nil {
		lock = map[string]any{"by": actorJSON{v.Close.LockedByID, v.Close.LockedBy}, "at": v.Close.LockedAt.UTC()}
	}
	var blocker any
	if v.Blocker != "" {
		blocker = v.Blocker
	}
	var preparedAt any
	if v.Close.PreparedAt != nil {
		preparedAt = v.Close.PreparedAt.UTC()
	}
	return map[string]any{"month": v.Close.Month, "checks": checks, "confirmed": v.Close.Confirmed, "prepared_by": prepBy, "prepared_at": preparedAt, "lock": lock,
		"status": map[string]any{"ready": v.Ready, "ended": v.Ended, "can_prepare": v.CanPrepare, "locked": v.Locked, "blocker": blocker}}
}

func (h *Handler) month(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.Month(r.Context(), principal(r), r.PathValue("month"))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, toMonth(v))
}

func (h *Handler) confirm(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Confirmed *bool `json:"confirmed"`
	}
	if !decode(w, r, &body, true) {
		return
	}
	if body.Confirmed == nil {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", map[string]string{"confirmed": "required"})
		return
	}
	v, err := h.svc.Confirm(r.Context(), principal(r), r.PathValue("month"), r.PathValue("checkId"), *body.Confirmed)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, toMonth(v))
}

func (h *Handler) prepare(w http.ResponseWriter, r *http.Request) {
	var body struct{}
	if !decode(w, r, &body, false) {
		return
	}
	v, err := h.svc.Prepare(r.Context(), principal(r), r.PathValue("month"))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, toMonth(v))
}

func (h *Handler) lock(w http.ResponseWriter, r *http.Request) {
	var body struct{}
	if !decode(w, r, &body, false) {
		return
	}
	v, err := h.svc.Lock(r.Context(), principal(r), r.PathValue("month"))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, toMonth(v))
}

func (h *Handler) inventoryValue(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.InventoryValue(r.Context(), principal(r))
	if err != nil {
		fail(w, err)
		return
	}
	groups := make([]map[string]any, len(v.ByGroup))
	for i, g := range v.ByGroup {
		groups[i] = map[string]any{"group": g.Group, "amount": g.Amount, "share": g.Share}
	}
	explained := make([]map[string]any, len(v.Explained))
	for i, e := range v.Explained {
		explained[i] = map[string]any{"label": e.Label, "amount": e.Amount}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"as_of": v.AsOf, "total": v.Total, "products": v.Products, "batches": v.Batches, "without_cost": v.WithoutCost, "by_group": groups,
		"expiring":     map[string]any{"amount": v.ExpiringAmount, "products": v.ExpiringProducts, "within_30": v.ExpiringWithin30},
		"cost_per_day": v.CostPerDay, "days_of_stock": v.DaysOfStock,
		"reconciliation": map[string]any{"shelf": v.Shelf, "books": v.Books, "difference": v.Difference, "explained": explained, "unexplained": v.Unexplained},
	})
}

func toMovements(in []domain.Movement) []map[string]any {
	out := make([]map[string]any, len(in))
	for i, m := range in {
		o := map[string]any{"id": m.ID, "date": m.Date, "product": m.Product, "batch": m.Batch, "qty": m.Qty}
		if m.UnitCost != nil {
			o["unit_cost"], o["value"] = *m.UnitCost, m.Value()
		}
		out[i] = o
	}
	return out
}

func (h *Handler) unposted(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pending, unvalued, err := h.svc.UnpostedStock(r.Context(), principal(r), q.Get("from"), q.Get("to"))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"pending": toMovements(pending), "unvalued": toMovements(unvalued)})
}

func (h *Handler) postStock(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"movement_ids"`
	}
	if !decode(w, r, &body, true) {
		return
	}
	e, err := h.svc.PostStock(r.Context(), principal(r), body.IDs)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"entry": toEntry(e), "posted": body.IDs})
}

func toRules(r domain.PayRules) map[string]any {
	var at any
	if r.UpdatedAt != nil {
		at = r.UpdatedAt.UTC()
	}
	bank := r.Bank
	if bank == nil {
		bank = map[string]string{}
	}
	return map[string]any{"consult_share": float64(r.ConsultBP) / 100, "procedure_share": float64(r.ProcedureBP) / 100, "tax_rate": float64(r.TaxBP) / 100,
		"payout_day": r.PayoutDay, "bank": bank, "updated_at": at}
}

func (h *Handler) payRules(w http.ResponseWriter, r *http.Request) {
	rules, err := h.svc.PayRules(r.Context(), principal(r))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, toRules(rules))
}

func (h *Handler) updatePayRules(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ConsultShare   *float64          `json:"consult_share"`
		ProcedureShare *float64          `json:"procedure_share"`
		TaxRate        *float64          `json:"tax_rate"`
		PayoutDay      *int              `json:"payout_day"`
		Bank           map[string]string `json:"bank"`
	}
	if !decode(w, r, &body, true) {
		return
	}
	missing := map[string]string{}
	for k, v := range map[string]bool{"consult_share": body.ConsultShare == nil, "procedure_share": body.ProcedureShare == nil, "tax_rate": body.TaxRate == nil, "payout_day": body.PayoutDay == nil} {
		if v {
			missing[k] = "required"
		}
	}
	if len(missing) > 0 {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", missing)
		return
	}
	rules, err := h.svc.UpdatePayRules(r.Context(), principal(r), service.PayRulesInput{ConsultShare: *body.ConsultShare, ProcedureShare: *body.ProcedureShare, TaxRate: *body.TaxRate, PayoutDay: *body.PayoutDay, Bank: body.Bank})
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, toRules(rules))
}

func (h *Handler) earnings(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	res, err := h.svc.Earnings(r.Context(), principal(r), q.Get("month"), q.Get("doctor_id"))
	if err != nil {
		fail(w, err)
		return
	}
	if res.One == nil {
		rows := make([]map[string]any, len(res.Summary))
		for i, s := range res.Summary {
			rows[i] = map[string]any{"doctor_id": s.DoctorID, "doctor_name": s.DoctorName, "earned": s.Earned, "tax": s.Tax, "net": s.Net, "payout_status": s.Status}
		}
		httpx.JSON(w, http.StatusOK, map[string]any{"month": res.Month, "data": rows})
		return
	}
	e := res.One
	visits := make([]map[string]any, len(e.Visits))
	for i, v := range e.Visits {
		visits[i] = map[string]any{"bill_id": v.BillID, "number": v.Number, "patient": v.Patient, "date": v.Date, "what": v.What, "consult": v.Consult, "procedure": v.Procedure, "share": v.Share}
	}
	var payout any
	if p := e.Payout; p != nil {
		var paidAt, paidBy any
		if p.PaidAt != nil {
			paidAt, paidBy = p.PaidAt.UTC(), p.PaidBy
		}
		payout = map[string]any{"id": p.ID, "accrued_at": p.AccruedAt.UTC(), "accrued_by": p.AccruedBy, "paid_at": paidAt, "paid_by": paidBy}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"doctor_id": e.DoctorID, "doctor_name": e.DoctorName, "month": e.Month,
		"rules":  map[string]any{"consult_share": float64(e.Rules.ConsultBP) / 100, "procedure_share": float64(e.Rules.ProcedureBP) / 100, "tax_rate": float64(e.Rules.TaxBP) / 100, "payout_day": e.Rules.PayoutDay},
		"visits": visits, "consult_count": e.ConsultCount, "consult_paid": e.ConsultPaid, "consult_share": e.ConsultShare,
		"procedure_count": e.ProcedureCount, "procedure_paid": e.ProcedurePaid, "procedure_share": e.ProcedureShare,
		"earned": e.Earned.Earned, "tax": e.Tax, "net": e.Net, "payout": payout, "payout_date": e.PayoutDate,
	})
}

func (h *Handler) statement(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if f := q.Get("format"); f != "" && f != "csv" {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", map[string]string{"format": "must be csv"})
		return
	}
	if q.Get("doctor_id") == "" {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", map[string]string{"doctor_id": "required"})
		return
	}
	body, name, err := h.svc.Statement(r.Context(), principal(r), q.Get("month"), q.Get("doctor_id"))
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body) //nolint:gosec // a CSV attachment built by the service with formula-safe cells
}

func toPayout(p domain.Payout) map[string]any {
	var paidAt, paidBy any
	if p.PaidAt != nil {
		paidAt, paidBy = p.PaidAt.UTC(), p.PaidBy
	}
	return map[string]any{"id": p.ID, "doctor_id": p.DoctorID, "doctor_name": p.DoctorName, "month": p.Month, "earned": p.Earned, "tax": p.Tax, "net": p.Net,
		"accrued_at": p.AccruedAt.UTC(), "accrued_by": p.AccruedBy, "paid_at": paidAt, "paid_by": paidBy}
}

func (h *Handler) createPayout(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DoctorID string `json:"doctor_id"`
		Month    string `json:"month"`
	}
	if !decode(w, r, &body, true) {
		return
	}
	p, err := h.svc.Accrue(r.Context(), principal(r), body.DoctorID, body.Month)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, toPayout(p))
}

func (h *Handler) payPayout(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PaidOn string `json:"paid_on"`
	}
	if !decode(w, r, &body, false) {
		return
	}
	p, err := h.svc.PayPayout(r.Context(), principal(r), r.PathValue("id"), body.PaidOn)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, toPayout(p))
}

func (h *Handler) listPayouts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := intParam(w, q.Get("limit"), "limit")
	if !ok {
		return
	}
	page, err := h.svc.ListPayouts(r.Context(), principal(r), service.PayoutsQuery{Month: q.Get("month"), DoctorID: q.Get("doctor_id"), Status: q.Get("status"), Cursor: q.Get("cursor"), Limit: limit})
	if err != nil {
		fail(w, err)
		return
	}
	data := make([]map[string]any, len(page.Data))
	for i, p := range page.Data {
		data[i] = toPayout(p)
	}
	var next *string
	if page.NextCursor != "" {
		next = &page.NextCursor
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": data, "next_cursor": next})
}

func toRuleView(r service.TaxRuleView) map[string]any {
	return map[string]any{"id": r.ID, "label": r.Label, "due_day": r.DueDay, "month": r.Month, "source": r.Source, "registered": r.Registered, "verified": r.Verified}
}

func rulesJSON(in []service.TaxRuleView) map[string]any {
	out := make([]map[string]any, 0, len(in))
	for _, r := range in {
		out = append(out, toRuleView(r))
	}
	return map[string]any{"rules": out}
}

func (h *Handler) taxRules(w http.ResponseWriter, r *http.Request) {
	rules, err := h.svc.TaxRules(r.Context(), principal(r))
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, rulesJSON(rules))
}

func (h *Handler) updateTaxRules(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Rules map[string]struct {
			DueDay     *int    `json:"due_day"`
			Month      *int    `json:"month"`
			Source     *string `json:"source"`
			Registered *bool   `json:"registered"`
		} `json:"rules"`
	}
	if !decode(w, r, &body, true) {
		return
	}
	changes := map[string]service.TaxRuleChange{}
	for id, c := range body.Rules {
		changes[id] = service.TaxRuleChange{DueDay: c.DueDay, Month: c.Month, Source: c.Source, Registered: c.Registered}
	}
	rules, err := h.svc.UpdateTaxRules(r.Context(), principal(r), changes)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, rulesJSON(rules))
}

func (h *Handler) withholding(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch q.Get("format") {
	case "", "json":
	case "csv":
		body, name, err := h.svc.WithholdingCSV(r.Context(), principal(r), q.Get("month"))
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		w.Header().Set("Cache-Control", "private, no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body) //nolint:gosec // a CSV attachment built by the service with formula-safe cells
		return
	default:
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", map[string]string{"format": "must be json or csv"})
		return
	}
	v, err := h.svc.Withholding(r.Context(), principal(r), q.Get("month"))
	if err != nil {
		fail(w, err)
		return
	}
	rows := make([]map[string]any, 0, len(v.Rows))
	for _, x := range v.Rows {
		var id *string
		if x.TaxID != "" {
			t := x.TaxID
			id = &t
		}
		rows = append(rows, map[string]any{"doctor_id": x.DoctorID, "name": x.Name, "tax_id": id, "fee": x.Fee, "held": x.Held, "year_fee": x.YearFee, "year_held": x.YearHeld, "slip": x.Slip})
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.JSON(w, http.StatusOK, map[string]any{"month": v.Month, "rows": rows, "fee": v.Fee, "held": v.Held, "slips_sent": v.SlipsSent, "missing_tax_id": v.MissingTaxID})
}

func taxIDBody(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct {
		TaxID *string `json:"tax_id"`
	}
	if !decode(w, r, &body, true) {
		return "", false
	}
	if body.TaxID == nil {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", map[string]string{"tax_id": "required"})
		return "", false
	}
	return *body.TaxID, true
}

func taxIDJSON(userID, v string) map[string]any {
	var t *string
	if v != "" {
		t = &v
	}
	return map[string]any{"user_id": userID, "tax_id": t}
}

func (h *Handler) doctorTaxID(w http.ResponseWriter, r *http.Request) {
	raw, ok := taxIDBody(w, r)
	if !ok {
		return
	}
	id := r.PathValue("userId")
	v, err := h.svc.SetDoctorTaxID(r.Context(), principal(r), id, raw)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, taxIDJSON(id, v))
}

func (h *Handler) ownTaxID(w http.ResponseWriter, r *http.Request) {
	raw, ok := taxIDBody(w, r)
	if !ok {
		return
	}
	a := principal(r)
	v, err := h.svc.SetOwnTaxID(r.Context(), a, raw)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, taxIDJSON(a.UserID, v))
}

func (h *Handler) sendSlip(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DoctorID string `json:"doctor_id"`
		Year     int    `json:"year"`
	}
	if !decode(w, r, &body, true) {
		return
	}
	sl, err := h.svc.SendSlip(r.Context(), principal(r), body.DoctorID, body.Year)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"doctor_id": sl.DoctorID, "year": sl.Year, "sent_at": sl.SentAt.UTC().Format(time.RFC3339), "sent_by": sl.SentBy})
}

func (h *Handler) payTax(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Month     string `json:"month"`
		Reference string `json:"reference"`
	}
	if !decode(w, r, &body, true) {
		return
	}
	p, err := h.svc.PayTax(r.Context(), principal(r), body.Month, body.Reference)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"id": p.ID, "month": p.Month, "amount": p.Amount, "paid_at": p.PaidAt.UTC().Format(time.RFC3339), "paid_by": p.PaidBy, "reference": p.Reference})
}

func (h *Handler) obligations(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.Obligations(r.Context(), principal(r), r.URL.Query().Get("month"))
	if err != nil {
		fail(w, err)
		return
	}
	obs := make([]map[string]any, 0, len(v.Obligations))
	for _, o := range v.Obligations {
		var note *string
		if o.AmountNote != "" {
			n := o.AmountNote
			note = &n
		}
		obs = append(obs, map[string]any{"key": o.Key, "rule_id": o.RuleID, "title": o.Title, "period": o.Period, "amount": o.Amount, "amount_note": note, "due": o.Due, "status": o.Status, "done": o.Done, "verified": o.Verified})
	}
	checks := make([]map[string]any, 0, len(v.FileChecks))
	for _, c := range v.FileChecks {
		checks = append(checks, map[string]any{"id": c.ID, "title": c.Title, "detail": c.Detail, "ok": c.OK})
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"month": v.Month, "obligations": obs, "file_checks": checks})
}

func (h *Handler) markFiled(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key       string `json:"key"`
		Reference string `json:"reference"`
	}
	if !decode(w, r, &body, true) {
		return
	}
	f, err := h.svc.MarkFiled(r.Context(), principal(r), body.Key, body.Reference)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"key": f.Key, "filed_at": f.FiledAt.UTC().Format(time.RFC3339), "filed_by": f.FiledBy, "reference": f.Reference})
}

func (h *Handler) unfile(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.Unfile(r.Context(), principal(r), r.PathValue("key")); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) tick(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Ticked *bool `json:"ticked"`
	}
	if !decode(w, r, &body, true) {
		return
	}
	if body.Ticked == nil {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", map[string]string{"ticked": "required"})
		return
	}
	key := r.PathValue("key")
	if err := h.svc.Tick(r.Context(), principal(r), key, *body.Ticked); err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"key": key, "ticked": *body.Ticked})
}
