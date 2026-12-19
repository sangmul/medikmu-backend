// Package pharmacyhttp serves the pharmacy endpoints of the web app.
package pharmacyhttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Pharmacy is the subset of the service the HTTP layer needs.
type Pharmacy interface {
	GetSettings(ctx context.Context, who authctx.Principal) (domain.Settings, error)
	UpdateSettings(ctx context.Context, who authctx.Principal, in service.SettingsInput) (domain.Settings, error)
	ListSuppliers(ctx context.Context, who authctx.Principal, in service.SupplierList) (service.SupplierPage, error)
	CreateSupplier(ctx context.Context, who authctx.Principal, in service.SupplierInput) (domain.Supplier, error)
	UpdateSupplier(ctx context.Context, who authctx.Principal, id string, in service.SupplierInput) (domain.Supplier, error)
	DeleteSupplier(ctx context.Context, who authctx.Principal, id string) error
	ListProducts(ctx context.Context, who authctx.Principal, in service.ProductList) (service.ProductPage, error)
	GetProduct(ctx context.Context, who authctx.Principal, id string) (service.ProductDetail, error)
	CreateProduct(ctx context.Context, who authctx.Principal, in service.ProductInput) (domain.Product, error)
	UpdateProduct(ctx context.Context, who authctx.Principal, id string, in service.ProductInput) (domain.Product, error)
	DeleteProduct(ctx context.Context, who authctx.Principal, id string) error
}

// Handler serves the endpoints.
type Handler struct {
	svc    Pharmacy
	verify httpx.TokenVerifier
}

// Option customises a Handler.
type Option func(*Handler)

// New returns a Handler.
func New(svc Pharmacy, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(pattern string, fn http.HandlerFunc) { mux.Handle(pattern, auth(fn)) }
	route("GET /api/v1/pharmacy/settings", h.getSettings)
	route("PUT /api/v1/pharmacy/settings", h.putSettings)
	route("GET /api/v1/pharmacy/suppliers", h.listSuppliers)
	route("POST /api/v1/pharmacy/suppliers", h.createSupplier)
	route("PUT /api/v1/pharmacy/suppliers/{id}", h.updateSupplier)
	route("DELETE /api/v1/pharmacy/suppliers/{id}", h.deleteSupplier)
	route("GET /api/v1/pharmacy/products", h.listProducts)
	route("POST /api/v1/pharmacy/products", h.createProduct)
	route("GET /api/v1/pharmacy/products/{id}", h.getProduct)
	route("PUT /api/v1/pharmacy/products/{id}", h.updateProduct)
	route("DELETE /api/v1/pharmacy/products/{id}", h.deleteProduct)
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func tsp(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return ts(t)
}

func nilIf(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func page(next string) any { return nilIf(next) }

// invalid answers 422 for a body that cannot be decoded.
func invalid(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, &domain.ValidationError{Fields: map[string]string{"body": "permintaan tidak valid"}})
}

// intParam reads an optional integer query parameter; ok=false when present and not a number (422 written).
func intParam(w http.ResponseWriter, r *http.Request, name string) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		writeError(w, r, &domain.ValidationError{Fields: map[string]string{name: "harus berupa angka"}})
		return 0, false
	}
	return n, true
}

// writeError maps the domain errors to the error envelope.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrNotEnabled):
		httpx.Error(w, http.StatusNotFound, "pharmacy_not_enabled", "Fasilitas ini tidak memiliki apotek.")
	case errors.Is(err, domain.ErrSupplierNotFound):
		httpx.Error(w, http.StatusNotFound, "supplier_not_found", "Pemasok tidak ditemukan.")
	case errors.Is(err, domain.ErrSupplierExists):
		httpx.Error(w, http.StatusConflict, "supplier_exists", "Pemasok dengan nama itu sudah ada.")
	case errors.Is(err, domain.ErrSupplierInUse):
		httpx.Error(w, http.StatusConflict, "supplier_in_use", "Pemasok masih dipakai oleh pesanan, faktur, atau produk.")
	case errors.Is(err, domain.ErrProductNotFound):
		httpx.Error(w, http.StatusNotFound, "product_not_found", "Produk tidak ditemukan.")
	case errors.Is(err, domain.ErrProductExists):
		httpx.Error(w, http.StatusConflict, "product_exists", "Produk dengan nama dan kekuatan itu sudah ada.")
	case errors.Is(err, domain.ErrProductInUse):
		httpx.Error(w, http.StatusConflict, "product_in_use", "Produk sudah dipakai; nonaktifkan saja.")
	case errors.Is(err, domain.ErrControlledHasStock):
		httpx.Error(w, http.StatusConflict, "controlled_has_stock", "Status obat terkontrol tidak dapat diubah selama masih ada stok.")
	case errors.Is(err, domain.ErrPharmacistRequired):
		httpx.Error(w, http.StatusForbidden, "pharmacist_required", "Hanya apoteker yang dapat melakukan ini.")
	case errors.Is(err, domain.ErrWitnessInvalid):
		httpx.Error(w, http.StatusUnprocessableEntity, "witness_invalid", "Saksi tidak valid.")
	default:
		slog.Error("pharmacy request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
