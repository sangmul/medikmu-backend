package pharmacyhttp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// stub answers every call with err (or a fixed supplier); the embedded interface covers the methods a test does not use.
type stub struct {
	Pharmacy
	err error
}

func (s stub) CreateSupplier(context.Context, authctx.Principal, service.SupplierInput) (domain.Supplier, error) {
	return domain.Supplier{ID: "id1", Name: "PBF", DiscountPct: 2}, s.err
}
func (s stub) DeleteSupplier(context.Context, authctx.Principal, string) error { return s.err }

func serve(t *testing.T, svc Pharmacy, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	New(svc, func(string) (authctx.Principal, error) {
		return authctx.Principal{UserID: "u", FacilityID: "f", Role: "admin"}, nil
	}).Mount(mux)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer x")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestErrorMapping(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrForbidden, 403, "forbidden"}, {domain.ErrNotEnabled, 404, "pharmacy_not_enabled"},
		{domain.ErrSupplierNotFound, 404, "supplier_not_found"}, {domain.ErrSupplierExists, 409, "supplier_exists"},
		{domain.ErrSupplierInUse, 409, "supplier_in_use"}, {domain.ErrPharmacistRequired, 403, "pharmacist_required"},
		{&domain.ValidationError{Fields: map[string]string{"name": "x"}}, 422, "validation_failed"}, {errors.New("boom"), 500, "internal"},
	} {
		rec := serve(t, stub{err: c.err}, "DELETE", "/api/v1/pharmacy/suppliers/abc", "")
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), `"`+c.code+`"`) {
			t.Errorf("%v: %d %s", c.err, rec.Code, rec.Body.String())
		}
	}
}

func TestCreateSupplierBody(t *testing.T) {
	rec := serve(t, stub{}, "POST", "/api/v1/pharmacy/suppliers", `{"name":"PBF","discount":{"pct":2,"above":5}}`)
	if rec.Code != 201 || !strings.Contains(rec.Body.String(), `"outstanding":0`) || !strings.Contains(rec.Body.String(), `"pct":2`) {
		t.Errorf("%d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(t, stub{}, "POST", "/api/v1/pharmacy/suppliers", `{"name":"PBF","bogus":1}`); rec.Code != 422 {
		t.Errorf("unknown field must be 422, got %d", rec.Code)
	}
	if rec := serve(t, stub{}, "DELETE", "/api/v1/pharmacy/suppliers/abc", ""); rec.Code != 204 {
		t.Errorf("delete: %d", rec.Code)
	}
}

func (s stub) ConfirmRepOrder(context.Context, authctx.Principal, string, string) (domain.PurchaseOrder, error) {
	return domain.PurchaseOrder{}, s.err
}

func TestPinAndTransitionErrors(t *testing.T) {
	rec := serve(t, stub{err: &domain.PinLockedError{RetryAfter: 14*time.Minute + 30*time.Second}}, "POST", "/api/v1/pharmacy/rep-orders/x/confirm", `{"pin":"1"}`)
	if rec.Code != 429 || rec.Header().Get("Retry-After") != "870" || !strings.Contains(rec.Body.String(), `"pin_locked"`) {
		t.Errorf("locked: %d %q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	rec = serve(t, stub{err: &domain.PinInvalidError{TriesLeft: 3}}, "POST", "/api/v1/pharmacy/rep-orders/x/confirm", `{"pin":"1"}`)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), `"tries_left":3`) || strings.Contains(rec.Body.String(), `"pin":"1"`) {
		t.Errorf("invalid: %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(t, stub{err: &domain.InvalidTransitionError{From: "closed", To: "sent"}}, "POST", "/api/v1/pharmacy/rep-orders/x/confirm", `{"pin":"1"}`)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), `"from":"closed"`) || !strings.Contains(rec.Body.String(), `"invalid_status_transition"`) {
		t.Errorf("transition: %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(t, stub{err: domain.ErrPinNotSet}, "POST", "/api/v1/pharmacy/rep-orders/x/confirm", `{"pin":"1"}`)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), `"pin_not_set"`) {
		t.Errorf("not set: %d %s", rec.Code, rec.Body.String())
	}
}

// The order body names who received, reported and replied, not only their ids.
func TestPOBodyCarriesNames(t *testing.T) {
	o := domain.PurchaseOrder{
		Reply:    &domain.Reply{ByUserID: "u1", ByName: "Apt. Sari", At: time.Now()},
		Receipts: []domain.POReceipt{{ID: "r1", At: time.Now(), ByUserID: "u1", ByName: "Apt. Sari", WitnessID: "u2", WitnessName: "Ns. Dewi"}},
		Problems: []domain.POProblem{{ID: "p1", At: time.Now(), ByUserID: "u1", ByName: "Apt. Sari"}},
	}
	b := poBody(o)
	reply := b["reply"].(map[string]any)
	rc := b["receipts"].([]map[string]any)[0]
	pr := b["problems"].([]map[string]any)[0]
	if reply["replied_by_name"] != "Apt. Sari" || reply["replied_by_user_id"] != "u1" || rc["received_by_name"] != "Apt. Sari" || rc["witness_name"] != "Ns. Dewi" || pr["reported_by_name"] != "Apt. Sari" {
		t.Errorf("names missing: %v %v %v", reply, rc, pr)
	}
}
