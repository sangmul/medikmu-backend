// Package mytaxhttp serves /me/tax-return: a practitioner's own tax-return worksheet. No route takes another user's id.
package mytaxhttp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/mytax/domain"
	"github.com/sangmul/medikmu-backend/internal/mytax/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// MaxBody is the largest worksheet accepted.
const MaxBody = 256 << 10

// MyTax is the subset of the service the HTTP layer needs.
type MyTax interface {
	Get(ctx context.Context, a authctx.Principal, year int) (service.View, error)
	Put(ctx context.Context, a authctx.Principal, year, version int, ws domain.Worksheet) (service.View, error)
	Calculation(ctx context.Context, a authctx.Principal, year int) (service.Result, error)
	Worksheet(ctx context.Context, a authctx.Principal, year int, format string) ([]byte, string, string, error)
	Handover(ctx context.Context, a authctx.Principal, year int, method string) (*string, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    MyTax
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc MyTax, verify httpx.TokenVerifier) *Handler { return &Handler{svc: svc, verify: verify} }

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/me/tax-return", auth(http.HandlerFunc(h.get)))
	mux.Handle("PUT /api/v1/me/tax-return", auth(http.HandlerFunc(h.put)))
	mux.Handle("GET /api/v1/me/tax-return/calculation", auth(http.HandlerFunc(h.calculation)))
	mux.Handle("GET /api/v1/me/tax-return/worksheet", auth(http.HandlerFunc(h.worksheet)))
	mux.Handle("POST /api/v1/me/tax-return/handover", auth(http.HandlerFunc(h.handover)))
}

func principal(r *http.Request) authctx.Principal {
	a, _ := authctx.From(r.Context())
	return a
}

func invalid(w http.ResponseWriter, fields map[string]string) {
	httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", fields)
}

func fail(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		invalid(w, ve.Fields)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Lembar pajak pribadi hanya tersedia untuk dokter praktik.")
	case errors.Is(err, domain.ErrVersionConflict):
		httpx.Error(w, http.StatusConflict, "version_conflict", "Lembar kerja sudah diubah di tempat lain. Muat ulang, lalu simpan lagi.")
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "worksheet_not_found", "Lembar kerja belum disimpan.")
	case errors.Is(err, domain.ErrNoEncryptionKey):
		httpx.Error(w, http.StatusServiceUnavailable, "encryption_not_configured", "Penyimpanan lembar pajak belum dikonfigurasi di server.")
	default:
		slog.Error("mytax request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}

// year reads the optional ?year=; 0 means the current year.
func year(w http.ResponseWriter, r *http.Request) (int, bool) {
	v := r.URL.Query().Get("year")
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		invalid(w, map[string]string{"year": "a year, YYYY"})
		return 0, false
	}
	return n, true
}

// private marks the answer as personal financial data that no cache may keep.
func private(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

func orEmpty[T any](in []T) []T {
	if in == nil {
		return []T{}
	}
	return in
}

func sheetJSON(v service.View) map[string]any {
	ws := v.Worksheet
	done := map[string]bool{}
	for _, k := range domain.Steps {
		done[k] = ws.Done[k]
	}
	sources := map[string]string{}
	for k, s := range ws.Rules.Sources {
		sources[k] = s
	}
	rules := ws.Rules
	rules.Sources = sources
	rules.Layers = orEmpty(rules.Layers)
	fam := ws.Family
	fam.Dependants = orEmpty(fam.Dependants)
	var updated any
	if v.UpdatedAt != nil {
		updated = v.UpdatedAt.UTC().Format(time.RFC3339)
	}
	docs := ws.Documents
	if docs == nil {
		docs = map[string]string{}
	}
	return map[string]any{"year": v.Year, "version": v.Version, "income": orEmpty(ws.Income), "assets": orEmpty(ws.Assets), "debts": orEmpty(ws.Debts),
		"family": fam, "instalments": ws.Instalments, "last_year_assets": ws.LastYearAssets, "asset_note": ws.AssetNote, "documents": docs, "done": done,
		"rules": rules, "handed_over_at": v.HandedOverAt, "updated_at": updated}
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	y, ok := year(w, r)
	if !ok {
		return
	}
	v, err := h.svc.Get(r.Context(), principal(r), y)
	if err != nil {
		fail(w, err)
		return
	}
	private(w)
	httpx.JSON(w, http.StatusOK, sheetJSON(v))
}

type putBody struct {
	Year           *int                `json:"year"`
	Version        int                 `json:"version"`
	Income         []domain.IncomeItem `json:"income"`
	Assets         []domain.AssetItem  `json:"assets"`
	Debts          []domain.DebtItem   `json:"debts"`
	Family         domain.Family       `json:"family"`
	Instalments    domain.Instalments  `json:"instalments"`
	LastYearAssets *int64              `json:"last_year_assets"`
	AssetNote      string              `json:"asset_note"`
	Documents      map[string]string   `json:"documents"`
	Done           map[string]bool     `json:"done"`
	Rules          domain.Rules        `json:"rules"`
	// Read-only fields a client may send back from a read: ignored.
	HandedOverAt *string `json:"handed_over_at"`
	UpdatedAt    *string `json:"updated_at"`
}

func (h *Handler) put(w http.ResponseWriter, r *http.Request) {
	y, ok := year(w, r)
	if !ok {
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBody))
	dec.DisallowUnknownFields()
	var b putBody
	if err := dec.Decode(&b); err != nil {
		var tooBig *http.MaxBytesError
		var typ *json.UnmarshalTypeError
		switch {
		case errors.As(err, &tooBig):
			httpx.Error(w, http.StatusRequestEntityTooLarge, "payload_too_large", "Lembar kerja terlalu besar (maksimal 256 KB).")
		case errors.As(err, &typ):
			invalid(w, map[string]string{typ.Field: "wrong type, expected " + typ.Type.String()})
		default:
			httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan bukan JSON yang valid.")
		}
		return
	}
	if b.Year != nil && y != 0 && *b.Year != y {
		invalid(w, map[string]string{"year": "does not match the year in the query"})
		return
	}
	if b.Year != nil && y == 0 {
		y = *b.Year
	}
	ws := domain.Worksheet{Income: b.Income, Assets: b.Assets, Debts: b.Debts, Family: b.Family, Instalments: b.Instalments, LastYearAssets: b.LastYearAssets,
		AssetNote: b.AssetNote, Documents: b.Documents, Done: b.Done, Rules: b.Rules}
	v, err := h.svc.Put(r.Context(), principal(r), y, b.Version, ws)
	if err != nil {
		fail(w, err)
		return
	}
	private(w)
	httpx.JSON(w, http.StatusOK, sheetJSON(v))
}

func (h *Handler) calculation(w http.ResponseWriter, r *http.Request) {
	y, ok := year(w, r)
	if !ok {
		return
	}
	res, err := h.svc.Calculation(r.Context(), principal(r), y)
	if err != nil {
		fail(w, err)
		return
	}
	lines := make([]map[string]any, 0, len(res.Calculation.Lines))
	for _, l := range res.Calculation.Lines {
		lines = append(lines, map[string]any{"label": l.Label, "base": l.Base, "rate": l.Rate, "tax": l.Tax})
	}
	review := make([]map[string]any, 0, len(res.Review))
	for _, c := range res.Review {
		var step any
		if c.Step != "" {
			step = c.Step
		}
		review = append(review, map[string]any{"id": c.ID, "title": c.Title, "detail": c.Detail, "ok": c.OK, "step": step})
	}
	missing := make([]map[string]any, 0, len(res.Missing))
	for _, m := range res.Missing {
		missing = append(missing, map[string]any{"item_id": m.ItemID, "label": m.Label, "amount": m.Amount, "need": m.Need})
	}
	keys := make([]string, 0, len(res.Verified))
	for k := range res.Verified {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	c, u := res.Calculation, res.Untaxed
	private(w)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"year":   res.Year,
		"honor":  map[string]any{"fee": res.Honor.Fee, "held": res.Honor.Held, "rate": res.Honor.Rate, "to": res.Honor.To},
		"income": c.Income, "deductions": c.Deductions, "net": c.Net,
		"untaxed": map[string]any{"status": u.Status, "you": u.You, "married": u.Married, "dependants": u.Dependants, "dependant_count": u.DependantCount, "total": u.Total},
		"taxable": c.Taxable, "lines": lines, "tax": c.Tax, "held_by_clinic": c.HeldByClinic, "paid_by_you": c.PaidByYou, "covered": c.Covered, "due": c.Due,
		"review": review, "missing_docs": missing, "verified": res.Verified,
	})
}

func (h *Handler) worksheet(w http.ResponseWriter, r *http.Request) {
	y, ok := year(w, r)
	if !ok {
		return
	}
	body, ctype, name, err := h.svc.Worksheet(r.Context(), principal(r), y, r.URL.Query().Get("format"))
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", `inline; filename="`+name+`"`)
	private(w)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body) //nolint:gosec // the page is built by the service with every user text HTML-escaped; CSV cells are formula-safe
}

func (h *Handler) handover(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Year   int    `json:"year"`
		Method string `json:"method"`
	}
	if err := httpx.DecodeJSON(w, r, &body); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan bukan JSON yang valid.")
		return
	}
	at, err := h.svc.Handover(r.Context(), principal(r), body.Year, body.Method)
	if err != nil {
		fail(w, err)
		return
	}
	private(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"handed_over_at": at})
}
