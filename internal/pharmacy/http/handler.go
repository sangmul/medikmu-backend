// Package pharmacyhttp serves the pharmacy endpoints of the web app.
package pharmacyhttp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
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
	ListBatches(ctx context.Context, who authctx.Principal, in service.BatchList) (service.BatchPage, error)
	ListQuarantine(ctx context.Context, who authctx.Principal) (service.BatchPage, error)
	Witnesses(ctx context.Context, who authctx.Principal) ([]domain.Witness, error)
	ReceiveStock(ctx context.Context, who authctx.Principal, in service.ReceiveInput) (service.StockChange, error)
	AdjustBatch(ctx context.Context, who authctx.Principal, id string, counted int, reason, witnessID string) (service.StockChange, error)
	WriteOffBatch(ctx context.Context, who authctx.Principal, id, reason, witnessID string) (service.StockChange, error)
	HoldBatch(ctx context.Context, who authctx.Principal, id, reason string) (domain.Batch, error)
	ReleaseBatch(ctx context.Context, who authctx.Principal, id string) (domain.Batch, error)
	ListMovements(ctx context.Context, who authctx.Principal, in service.MovementList) (service.MovementPage, error)
	StockSummary(ctx context.Context, who authctx.Principal) (domain.StockSummary, error)
	Reorder(ctx context.Context, who authctx.Principal) (domain.Reorder, error)
	ListOrders(ctx context.Context, who authctx.Principal, in service.POList) (service.POPage, error)
	GetOrder(ctx context.Context, who authctx.Principal, id string) (domain.PurchaseOrder, error)
	CreateOrder(ctx context.Context, who authctx.Principal, supplierID string, lines []service.LineIn) (domain.PurchaseOrder, error)
	UpdateOrderLines(ctx context.Context, who authctx.Principal, id string, lines []service.LineIn) (domain.PurchaseOrder, error)
	DeleteOrder(ctx context.Context, who authctx.Principal, id string) error
	SendOrder(ctx context.Context, who authctx.Principal, id string) (service.SentOrder, error)
	CloseOrder(ctx context.Context, who authctx.Principal, id, reason string) (domain.PurchaseOrder, error)
	DeclineOrder(ctx context.Context, who authctx.Principal, id, text string) (domain.PurchaseOrder, error)
	RecordReply(ctx context.Context, who authctx.Principal, id string, in service.ReplyIn) (domain.PurchaseOrder, error)
	CreateRepOrder(ctx context.Context, who authctx.Principal, in service.RepIn) (domain.PurchaseOrder, error)
	ReviewRepOrder(ctx context.Context, who authctx.Principal, id string) (service.Review, error)
	ConfirmRepOrder(ctx context.Context, who authctx.Principal, id, pin string) (domain.PurchaseOrder, error)
	RejectRepOrder(ctx context.Context, who authctx.Principal, id, reason string) (domain.PurchaseOrder, error)
	SetPin(ctx context.Context, who authctx.Principal, pin, current string) error
	ReceiveOrder(ctx context.Context, who authctx.Principal, poID string, in domain.ReceiptInput) (service.ReceiptResult, error)
	ReportProblem(ctx context.Context, who authctx.Principal, poID string, in domain.ProblemInput) (service.ProblemResult, error)
	ListCredits(ctx context.Context, who authctx.Principal, status, supplierID string, limit int, cursor string) (service.CreditPage, error)
	ReceiveCredit(ctx context.Context, who authctx.Principal, id string) (domain.Credit, error)
	ListInvoices(ctx context.Context, who authctx.Principal, status, supplierID, dueBefore string, limit int, cursor string) (service.InvoicePage, error)
	CreateInvoice(ctx context.Context, who authctx.Principal, in domain.InvoiceInput) (domain.Invoice, error)
	PayInvoice(ctx context.Context, who authctx.Principal, id, paidOn, method, reference string) (domain.Invoice, error)
	ListControlledProducts(ctx context.Context, who authctx.Principal) ([]domain.ControlledProduct, error)
	StockBook(ctx context.Context, who authctx.Principal, productID, from, to string, limit int, cursor string) (service.BookPage, error)
	CreateCount(ctx context.Context, who authctx.Principal, in service.CountIn) (domain.Count, error)
	ListCounts(ctx context.Context, who authctx.Principal, from, to string, limit int, cursor string) (service.CountPage, error)
	CreateControlledOrder(ctx context.Context, who authctx.Principal, supplierID string, lines []service.LineIn) (domain.PurchaseOrder, error)
	SignForm(ctx context.Context, who authctx.Principal, poID, formID string) (domain.Form, error)
	OrderStage(ctx context.Context, who authctx.Principal, poID string) (service.Stage, error)
	FormPrint(ctx context.Context, who authctx.Principal, formID string) (domain.FormPrint, error)
	SipnapReport(ctx context.Context, who authctx.Principal, month string) (service.Sipnap, error)
	CSV(r service.Sipnap) []byte
	Dispense(ctx context.Context, who authctx.Principal, rxID string, in service.DispenseInput) (service.DispenseResult, error)
	DispensePreview(ctx context.Context, who authctx.Principal, rxID string) (service.Preview, error)
	SaleReceipt(ctx context.Context, who authctx.Principal, id string) (service.Receipt, error)
	CreateCounterSale(ctx context.Context, who authctx.Principal, in service.CounterInput) (domain.Sale, error)
	ListSales(ctx context.Context, who authctx.Principal, in service.SaleList) (service.SalePage, error)
	GetSale(ctx context.Context, who authctx.Principal, id string) (domain.Sale, error)
	CreateReturn(ctx context.Context, who authctx.Principal, saleID string, in service.ReturnIn) (service.ReturnResult, error)
	Report(ctx context.Context, who authctx.Principal, in service.ReportRange) (domain.Report, error)
	ExportSalesCSV(ctx context.Context, who authctx.Principal, from, to string, begin func() io.Writer) error
	ExpiryRisk(ctx context.Context, who authctx.Principal, within, limit int, cursor string) (service.ExpiryPage, error)
	StockValuation(ctx context.Context, who authctx.Principal) (domain.Valuation, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Pharmacy
	verify httpx.TokenVerifier
	idem   idempotency.Store
}

// Option customises a Handler.
type Option func(*Handler)

// WithIdempotency stores the Idempotency-Key of the create endpoints (a replay returns the first answer for 24 hours).
func WithIdempotency(s idempotency.Store) Option { return func(h *Handler) { h.idem = s } }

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
	idem := func(fn http.HandlerFunc) http.HandlerFunc { return fn }
	if h.idem != nil {
		mw := idempotency.Middleware(h.idem)
		idem = func(fn http.HandlerFunc) http.HandlerFunc { return mw(fn).ServeHTTP }
	}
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
	route("GET /api/v1/pharmacy/batches", h.listBatches)
	route("GET /api/v1/pharmacy/quarantine", h.listQuarantine)
	route("GET /api/v1/pharmacy/witnesses", h.listWitnesses)
	route("POST /api/v1/pharmacy/stock-receipts", idem(h.receiveStock))
	route("POST /api/v1/pharmacy/batches/{id}/adjust", h.adjustBatch)
	route("POST /api/v1/pharmacy/batches/{id}/write-off", h.writeOffBatch)
	route("POST /api/v1/pharmacy/batches/{id}/hold", h.holdBatch)
	route("POST /api/v1/pharmacy/batches/{id}/release", h.releaseBatch)
	route("GET /api/v1/pharmacy/movements", h.listMovements)
	route("GET /api/v1/pharmacy/stock/summary", h.stockSummary)
	route("GET /api/v1/pharmacy/reorder-suggestions", h.reorderSuggestions)
	route("GET /api/v1/pharmacy/purchase-orders", h.listOrders)
	route("POST /api/v1/pharmacy/purchase-orders", idem(h.createOrder))
	route("GET /api/v1/pharmacy/purchase-orders/{id}", h.getOrder)
	route("PUT /api/v1/pharmacy/purchase-orders/{id}", h.updateOrder)
	route("DELETE /api/v1/pharmacy/purchase-orders/{id}", h.deleteOrder)
	route("POST /api/v1/pharmacy/purchase-orders/{id}/send", h.sendOrder)
	route("POST /api/v1/pharmacy/purchase-orders/{id}/close", h.closeOrder)
	route("POST /api/v1/pharmacy/purchase-orders/{id}/reply", h.replyOrder)
	route("POST /api/v1/pharmacy/purchase-orders/{id}/decline", h.declineOrder)
	route("POST /api/v1/pharmacy/rep-orders", idem(h.createRepOrder))
	route("GET /api/v1/pharmacy/rep-orders/{id}/review", h.reviewRepOrder)
	route("POST /api/v1/pharmacy/rep-orders/{id}/confirm", h.confirmRepOrder)
	route("POST /api/v1/pharmacy/rep-orders/{id}/reject", h.rejectRepOrder)
	route("PUT /api/v1/pharmacy/pin", h.setPin)
	route("POST /api/v1/pharmacy/purchase-orders/{id}/receipts", idem(h.receiveOrder))
	route("POST /api/v1/pharmacy/purchase-orders/{id}/problems", h.reportProblem)
	route("GET /api/v1/pharmacy/credit-notes", h.listCredits)
	route("POST /api/v1/pharmacy/credit-notes/{id}/receive", h.receiveCredit)
	route("GET /api/v1/pharmacy/supplier-invoices", h.listInvoices)
	route("POST /api/v1/pharmacy/supplier-invoices", h.createInvoice)
	route("POST /api/v1/pharmacy/supplier-invoices/{id}/pay", h.payInvoice)
	route("GET /api/v1/pharmacy/controlled/products", h.controlledProducts)
	route("GET /api/v1/pharmacy/controlled/products/{product_id}/stock-book", h.stockBook)
	route("POST /api/v1/pharmacy/controlled/counts", h.createCount)
	route("GET /api/v1/pharmacy/controlled/counts", h.listCounts)
	route("POST /api/v1/pharmacy/controlled/purchase-orders", idem(h.createControlledOrder))
	route("POST /api/v1/pharmacy/controlled/purchase-orders/{po_id}/forms/{form_id}/sign", h.signForm)
	route("GET /api/v1/pharmacy/controlled/purchase-orders/{po_id}/stage", h.orderStage)
	route("GET /api/v1/pharmacy/controlled/forms/{form_id}/print", h.formPrint)
	route("GET /api/v1/pharmacy/controlled/reports/sipnap", h.sipnap)
	route("POST /api/v1/pharmacy/prescriptions/{id}/dispense", idem(h.dispense))
	route("GET /api/v1/pharmacy/prescriptions/{id}/dispense-preview", h.dispensePreview)
	route("GET /api/v1/pharmacy/sales/{id}/receipt", h.saleReceipt)
	route("POST /api/v1/pharmacy/sales", idem(h.createSale))
	route("GET /api/v1/pharmacy/reports/summary", h.reportSummary)
	route("GET /api/v1/pharmacy/reports/sales.csv", h.salesCSV)
	route("GET /api/v1/pharmacy/reports/expiry-risk", h.expiryRisk)
	route("GET /api/v1/pharmacy/reports/stock-valuation", h.stockValuation)
	route("GET /api/v1/pharmacy/sales", h.listSales)
	route("GET /api/v1/pharmacy/sales/{id}", h.getSale)
	route("POST /api/v1/pharmacy/sales/{id}/returns", idem(h.createReturn))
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
	var ite *domain.InvalidTransitionError
	var pin *domain.PinInvalidError
	var locked *domain.PinLockedError
	var fu *domain.FormsUnsignedError
	var du *domain.DifferenceUnexplainedError
	var rxr *domain.RxRequiredError
	var exr *domain.ExceedsReturnableError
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
	case errors.Is(err, domain.ErrBatchNotFound):
		httpx.Error(w, http.StatusNotFound, "batch_not_found", "Batch tidak ditemukan.")
	case errors.Is(err, domain.ErrBatchEmpty):
		httpx.Error(w, http.StatusConflict, "batch_empty", "Batch sudah kosong.")
	case errors.Is(err, domain.ErrBatchAlreadyHeld):
		httpx.Error(w, http.StatusConflict, "batch_already_held", "Batch sudah ditahan.")
	case errors.Is(err, domain.ErrBatchNotHeld):
		httpx.Error(w, http.StatusConflict, "batch_not_held", "Batch tidak sedang ditahan.")
	case errors.Is(err, domain.ErrBatchOnHold):
		httpx.Error(w, http.StatusConflict, "batch_on_hold", "Batch dengan nomor itu sedang ditahan.")
	case errors.Is(err, domain.ErrBatchExpired):
		httpx.Error(w, http.StatusUnprocessableEntity, "batch_expired", "Batch sudah kedaluwarsa.")
	case errors.Is(err, domain.ErrBatchExpiryMismatch):
		httpx.Error(w, http.StatusConflict, "batch_expiry_mismatch", "Nomor batch sudah ada dengan tanggal kedaluwarsa berbeda.")
	case errors.Is(err, domain.ErrNoChange):
		httpx.Error(w, http.StatusConflict, "no_change", "Jumlah hitungan sama dengan stok saat ini.")
	case errors.Is(err, domain.ErrWitnessRequired):
		httpx.Error(w, http.StatusConflict, "controlled_witness_required", "Obat terkontrol memerlukan saksi.")
	case errors.Is(err, domain.ErrInsufficientStock):
		var se *domain.ShortageError
		items := []map[string]any{}
		if errors.As(err, &se) {
			for _, it := range se.Items {
				items = append(items, map[string]any{"product_id": it.ProductID, "name": it.Name, "need": it.Need, "have": it.Have})
			}
		}
		httpx.ErrorDetails(w, http.StatusConflict, "insufficient_stock", "Stok tidak cukup.", map[string]any{"shortages": items})
	case errors.Is(err, domain.ErrPONotFound):
		httpx.Error(w, http.StatusNotFound, "purchase_order_not_found", "Pesanan tidak ditemukan.")
	case errors.As(err, &ite):
		httpx.ErrorDetails(w, http.StatusConflict, "invalid_status_transition", "Status pesanan tidak memungkinkan tindakan ini.", map[string]any{"from": ite.From, "to": ite.To})
	case errors.Is(err, domain.ErrControlledNotAllowed):
		httpx.Error(w, http.StatusUnprocessableEntity, "controlled_product_not_allowed", "Obat terkontrol harus dipesan lewat alur pesanan obat terkontrol.")
	case errors.Is(err, domain.ErrLineProductUnknown):
		httpx.Error(w, http.StatusUnprocessableEntity, "product_not_found", "Ada baris yang tidak ada di katalog.")
	case errors.Is(err, domain.ErrWhatsAppMissing):
		httpx.Error(w, http.StatusUnprocessableEntity, "supplier_whatsapp_missing", "Pemasok belum memiliki nomor WhatsApp.")
	case errors.Is(err, domain.ErrReplyLineNotOnOrder):
		httpx.Error(w, http.StatusUnprocessableEntity, "reply_line_not_on_order", "Ada baris balasan yang tidak ada di pesanan.")
	case errors.Is(err, domain.ErrReplyExceedsOrder):
		httpx.Error(w, http.StatusUnprocessableEntity, "reply_exceeds_order", "Jumlah yang bisa dipenuhi melebihi jumlah pesanan.")
	case errors.Is(err, domain.ErrPinNotSet):
		httpx.Error(w, http.StatusForbidden, "pin_not_set", "PIN apoteker belum dibuat.")
	case errors.As(err, &pin):
		httpx.ErrorDetails(w, http.StatusForbidden, "pin_invalid", "PIN salah.", map[string]any{"tries_left": pin.TriesLeft})
	case errors.As(err, &locked):
		w.Header().Set("Retry-After", retryAfter(locked.RetryAfter))
		httpx.Error(w, http.StatusTooManyRequests, "pin_locked", "PIN terkunci karena terlalu banyak percobaan. Coba lagi nanti.")
	case errors.Is(err, domain.ErrReceiptLineNotOnOrder):
		httpx.Error(w, http.StatusUnprocessableEntity, "receipt_line_not_on_order", "Ada baris penerimaan yang tidak ada di pesanan.")
	case errors.Is(err, domain.ErrNothingReceived):
		httpx.Error(w, http.StatusUnprocessableEntity, "nothing_received", "Belum ada barang yang diterima.")
	case errors.Is(err, domain.ErrOverReceipt):
		httpx.Error(w, http.StatusUnprocessableEntity, "over_receipt", "Jumlah diterima melebihi sisa pesanan.")
	case errors.Is(err, domain.ErrBatchStateMismatch):
		httpx.Error(w, http.StatusConflict, "batch_state_mismatch", "Batch dengan nomor itu sudah ada dengan status karantina berbeda.")
	case errors.Is(err, domain.ErrDeliveryNotBooked):
		httpx.Error(w, http.StatusConflict, "delivery_not_booked", "Catat dulu penerimaan barang sebelum melaporkan masalah.")
	case errors.Is(err, domain.ErrLineNotOnOrder):
		httpx.Error(w, http.StatusUnprocessableEntity, "line_not_on_order", "Produk tidak ada di pesanan.")
	case errors.Is(err, domain.ErrNothingMissing):
		httpx.Error(w, http.StatusUnprocessableEntity, "nothing_missing", "Tidak ada jumlah yang kurang.")
	case errors.Is(err, domain.ErrChoiceRequired):
		httpx.Error(w, http.StatusUnprocessableEntity, "choice_required", "Pilih tindakan untuk jumlah yang kurang.")
	case errors.Is(err, domain.ErrPriceNotHigher):
		httpx.Error(w, http.StatusUnprocessableEntity, "price_not_higher", "Harga tagihan harus lebih tinggi dari harga pesanan.")
	case errors.Is(err, domain.ErrBatchRequired):
		httpx.Error(w, http.StatusUnprocessableEntity, "batch_required", "Pilih batch dari pesanan ini.")
	case errors.Is(err, domain.ErrCreditNotFound):
		httpx.Error(w, http.StatusNotFound, "credit_note_not_found", "Nota kredit tidak ditemukan.")
	case errors.Is(err, domain.ErrCreditReceived):
		httpx.Error(w, http.StatusConflict, "credit_already_received", "Nota kredit sudah diterima.")
	case errors.Is(err, domain.ErrInvoiceNotFound):
		httpx.Error(w, http.StatusNotFound, "invoice_not_found", "Faktur tidak ditemukan.")
	case errors.Is(err, domain.ErrInvoiceExists):
		httpx.Error(w, http.StatusConflict, "invoice_exists", "Nomor faktur itu sudah tercatat untuk pemasok ini.")
	case errors.Is(err, domain.ErrInvoicePaid):
		httpx.Error(w, http.StatusConflict, "invoice_already_paid", "Faktur sudah dibayar.")
	case errors.Is(err, domain.ErrFormNotFound):
		httpx.Error(w, http.StatusNotFound, "form_not_found", "Formulir tidak ditemukan.")
	case errors.Is(err, domain.ErrPOAlreadySent):
		httpx.Error(w, http.StatusConflict, "po_already_sent", "Pesanan sudah dikirim.")
	case errors.Is(err, domain.ErrFormSigned):
		httpx.Error(w, http.StatusConflict, "form_already_signed", "Formulir sudah ditandatangani.")
	case errors.Is(err, domain.ErrSipaMissing):
		httpx.Error(w, http.StatusUnprocessableEntity, "sipa_missing", "Nomor SIPA apoteker belum diisi.")
	case errors.Is(err, domain.ErrNotControlledProduct):
		httpx.Error(w, http.StatusUnprocessableEntity, "not_controlled_product", "Hanya produk terkontrol yang bisa dipesan di sini.")
	case errors.Is(err, domain.ErrControlledOrderLocked):
		httpx.Error(w, http.StatusConflict, "controlled_order_locked", "Pesanan obat terkontrol tidak bisa diubah; buat pesanan baru.")
	case errors.Is(err, domain.ErrCountWitnessRequired):
		httpx.Error(w, http.StatusUnprocessableEntity, "witness_required", "Saksi wajib diisi.")
	case errors.Is(err, domain.ErrWitnessSame):
		httpx.Error(w, http.StatusUnprocessableEntity, "witness_same_as_counter", "Saksi harus orang lain.")
	case errors.Is(err, domain.ErrCountIncomplete):
		httpx.Error(w, http.StatusUnprocessableEntity, "count_incomplete", "Semua produk terkontrol harus dihitung.")
	case errors.Is(err, domain.ErrCountNoBatch):
		httpx.Error(w, http.StatusUnprocessableEntity, "count_no_batch", "Tidak ada batch untuk mencatat selisih.")
	case errors.As(err, &fu):
		httpx.ErrorDetails(w, http.StatusConflict, "controlled_forms_unsigned", "Tanda tangani semua formulir pesanan sebelum mengirim.", map[string]any{"unsigned_forms": fu.Unsigned})
	case errors.As(err, &du):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "difference_unexplained", "Selisih hitungan harus diberi alasan.", map[string]any{"product_id": du.ProductID})
	case errors.Is(err, domain.ErrRangeTooLarge):
		httpx.Error(w, http.StatusUnprocessableEntity, "range_too_large", "Rentang tanggal maksimal 366 hari.")
	case errors.Is(err, domain.ErrCartEmpty):
		httpx.Error(w, http.StatusUnprocessableEntity, "cart_empty", "Keranjang masih kosong.")
	case errors.As(err, &rxr):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "rx_required_product", "Obat ini hanya dengan resep dan tidak dapat dijual di konter.", map[string]any{"product_ids": rxr.ProductIDs})
	case errors.Is(err, domain.ErrNothingToReturn):
		httpx.Error(w, http.StatusUnprocessableEntity, "nothing_to_return", "Tidak ada jumlah yang dikembalikan.")
	case errors.Is(err, domain.ErrItemNotOnSale):
		httpx.Error(w, http.StatusUnprocessableEntity, "item_not_on_sale", "Produk tidak ada pada penjualan ini.")
	case errors.As(err, &exr):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "exceeds_returnable", "Jumlah melebihi yang masih bisa dikembalikan.", map[string]any{"product_id": exr.ProductID, "max": exr.Max})
	case errors.Is(err, domain.ErrNoBatchRecord):
		httpx.Error(w, http.StatusUnprocessableEntity, "no_batch_record", "Tidak ada catatan batch untuk jumlah ini. Kembalikan tanpa menaruhnya di rak.")
	case errors.Is(err, domain.ErrVisitBillSaleReturn):
		httpx.Error(w, http.StatusConflict, "visit_bill_sale_not_returnable", "Obat ini ditagihkan ke kunjungan. Koreksi tagihan di kasir klinik.")
	case errors.Is(err, domain.ErrRxNotFound):
		httpx.Error(w, http.StatusNotFound, "prescription_not_found", "Resep tidak ditemukan.")
	case errors.Is(err, domain.ErrSaleNotFound):
		httpx.Error(w, http.StatusNotFound, "sale_not_found", "Penjualan tidak ditemukan.")
	case errors.Is(err, domain.ErrCollectorIDUnchecked):
		httpx.Error(w, http.StatusUnprocessableEntity, "collector_id_unchecked", "Periksa identitas pengambil obat terlebih dahulu.")
	case errors.Is(err, service.ErrCollectorNoteRequired):
		httpx.Error(w, http.StatusUnprocessableEntity, "collector_note_required", "Tulis siapa yang mengambil obat dan catatan dari orang tua atau wali.")
	case errors.Is(err, domain.ErrCashLessThanTotal):
		httpx.Error(w, http.StatusUnprocessableEntity, "cash_less_than_total", "Uang tunai kurang dari total.")
	case errors.Is(err, domain.ErrVisitNotFound):
		httpx.Error(w, http.StatusConflict, "visit_not_found", "Kunjungan atau tagihan pasien tidak ditemukan.")
	case errors.Is(err, domain.ErrVisitBillPaid):
		httpx.Error(w, http.StatusConflict, "visit_bill_paid", "Obat dibebankan ke tagihan yang sudah dibayar. Bayar di apotek saja.")
	case errors.Is(err, service.ErrDeskDown):
		httpx.Error(w, http.StatusServiceUnavailable, "unavailable", "Layanan serah terima belum tersedia.")
	case errors.Is(err, domain.ErrPharmacistRequired):
		httpx.Error(w, http.StatusForbidden, "pharmacist_required", "Hanya apoteker yang dapat melakukan ini.")
	case errors.Is(err, domain.ErrWitnessInvalid):
		httpx.Error(w, http.StatusUnprocessableEntity, "witness_invalid", "Saksi tidak valid.")
	default:
		slog.Error("pharmacy request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
