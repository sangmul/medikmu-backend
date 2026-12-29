package documentshttp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/documents/domain"
	"github.com/sangmul/medikmu-backend/internal/documents/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

// stub answers only Verify; everything else is unused here.
type stub struct{ Documents }

func (stub) Verify(_ context.Context, code, _ string) (service.PublicDocument, error) {
	if code == "HIT1-HIT1" {
		return service.PublicDocument{Valid: true, Verification: domain.Verification{Status: "issued", Number: "SKS/001/XI/2026"}}, nil
	}
	return service.PublicDocument{}, domain.ErrNotFound
}

func (stub) PDF(context.Context, authctx.Principal, string) (pdf.File, error) { return pdf.File{}, nil }

func TestVerifyRateLimits(t *testing.T) {
	mux := http.NewServeMux()
	New(stub{}, func(string) (authctx.Principal, error) { return authctx.Principal{}, domain.ErrForbidden }).Mount(mux)
	get := func(code string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/documents/verify/"+code, nil))
		return rec.Code
	}
	for i := 0; i < 20; i++ {
		if c := get("ZZZZ-ZZZZ"); c != 404 {
			t.Fatalf("miss %d: %d", i, c)
		}
	}
	if c := get("ZZZZ-ZZZZ"); c != 429 {
		t.Errorf("the 21st request inside a minute: %d", c)
	}
}

func TestMissesAreCountedSeparately(t *testing.T) {
	h := New(stub{}, nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	get := func(code string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/documents/verify/"+code, nil))
		return rec.Code
	}
	for i := 0; i < 30; i++ { // refill the per-minute bucket by hand: only the miss limiter is under test
		h.rate = newBigLimiter()
		if c := get("ZZZZ-ZZZZ"); c != 404 {
			t.Fatalf("miss %d: %d", i, c)
		}
	}
	h.rate = newBigLimiter()
	if c := get("ZZZZ-ZZZZ"); c != 429 {
		t.Errorf("the 31st miss in an hour: %d", c)
	}
	if c := get("HIT1-HIT1"); c != 200 {
		t.Errorf("a hit is still answered: %d", c)
	}
}

func newBigLimiter() *httpx.Limiter { return httpx.NewLimiter(6000, 6000) }
