package pharmacyhttp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

func TestReceivingErrorMapping(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrReceiptLineNotOnOrder, 422, "receipt_line_not_on_order"}, {domain.ErrNothingReceived, 422, "nothing_received"}, {domain.ErrOverReceipt, 422, "over_receipt"},
		{domain.ErrBatchStateMismatch, 409, "batch_state_mismatch"}, {domain.ErrDeliveryNotBooked, 409, "delivery_not_booked"}, {domain.ErrLineNotOnOrder, 422, "line_not_on_order"},
		{domain.ErrNothingMissing, 422, "nothing_missing"}, {domain.ErrChoiceRequired, 422, "choice_required"}, {domain.ErrPriceNotHigher, 422, "price_not_higher"},
		{domain.ErrBatchRequired, 422, "batch_required"}, {domain.ErrCreditNotFound, 404, "credit_note_not_found"}, {domain.ErrCreditReceived, 409, "credit_already_received"},
		{domain.ErrInvoiceNotFound, 404, "invoice_not_found"}, {domain.ErrInvoiceExists, 409, "invoice_exists"}, {domain.ErrInvoicePaid, 409, "invoice_already_paid"},
	} {
		rec := serve(t, stub{err: c.err}, "POST", "/api/v1/pharmacy/supplier-invoices/x/pay", `{}`)
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), `"`+c.code+`"`) {
			t.Errorf("%v: %d %s", c.err, rec.Code, rec.Body.String())
		}
	}
}

// receiptStub counts how often the service is really called.
type receiptStub struct {
	Pharmacy
	calls int
}

func (s *receiptStub) ReceiveOrder(context.Context, authctx.Principal, string, domain.ReceiptInput) (service.ReceiptResult, error) {
	s.calls++
	return service.ReceiptResult{Order: domain.PurchaseOrder{ID: "po1", Number: "PO-1001", Status: domain.POPartly}}, nil
}

func TestReceiptIdempotencyReplay(t *testing.T) {
	svc := &receiptStub{}
	mux := http.NewServeMux()
	New(svc, func(string) (authctx.Principal, error) {
		return authctx.Principal{UserID: "u", FacilityID: "f", Role: "pharmacist"}, nil
	}, WithIdempotency(idempotency.NewMemory())).Mount(mux)
	send := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/v1/pharmacy/purchase-orders/po1/receipts", strings.NewReader(`{"lines":[]}`))
		req.Header.Set("Authorization", "Bearer x")
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	first, second := send("k-1"), send("k-1")
	if first.Code != 201 || second.Code != 201 || first.Body.String() != second.Body.String() || svc.calls != 1 {
		t.Errorf("replay: %d %d calls=%d", first.Code, second.Code, svc.calls)
	}
	if send("k-2"); svc.calls != 2 {
		t.Errorf("a new key must run again: %d", svc.calls)
	}
}

func (s stub) PayInvoice(context.Context, authctx.Principal, string, string, string, string) (domain.Invoice, error) {
	return domain.Invoice{}, s.err
}

func TestControlledErrorMapping(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
		detail string
	}{
		{domain.ErrFormNotFound, 404, "form_not_found", ""}, {domain.ErrPOAlreadySent, 409, "po_already_sent", ""}, {domain.ErrFormSigned, 409, "form_already_signed", ""},
		{domain.ErrSipaMissing, 422, "sipa_missing", ""}, {domain.ErrNotControlledProduct, 422, "not_controlled_product", ""}, {domain.ErrCountWitnessRequired, 422, "witness_required", ""},
		{domain.ErrWitnessSame, 422, "witness_same_as_counter", ""}, {domain.ErrCountIncomplete, 422, "count_incomplete", ""},
		{&domain.FormsUnsignedError{Unsigned: 2}, 409, "controlled_forms_unsigned", `"unsigned_forms":2`},
		{&domain.DifferenceUnexplainedError{ProductID: "p1"}, 422, "difference_unexplained", `"product_id":"p1"`},
	} {
		rec := serve(t, stub{err: c.err}, "POST", "/api/v1/pharmacy/supplier-invoices/x/pay", `{}`)
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), `"`+c.code+`"`) || !strings.Contains(rec.Body.String(), c.detail) {
			t.Errorf("%v: %d %s", c.err, rec.Code, rec.Body.String())
		}
	}
}
