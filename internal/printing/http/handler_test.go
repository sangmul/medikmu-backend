package printinghttp_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
	"github.com/sangmul/medikmu-backend/internal/printing/domain"
	printinghttp "github.com/sangmul/medikmu-backend/internal/printing/http"
)

type fake struct {
	err    error
	strict bool
	called string
}

func (f *fake) file(name string) (pdf.File, error) {
	f.called = name
	if f.err != nil {
		return pdf.File{}, f.err
	}
	d := pdf.New("t", "v")
	d.NewWriter().Text("hello", pdf.Style{}, 0)
	return pdf.File{Name: name + ".pdf", Data: d.Bytes()}, nil
}
func (f *fake) Prescription(_ context.Context, _ authctx.Principal, _ string, strict bool) (pdf.File, error) {
	f.strict = strict
	return f.file("rx")
}
func (f *fake) PharmacyPrescription(context.Context, authctx.Principal, string, bool) (pdf.File, error) {
	return f.file("pharmacy-rx")
}
func (f *fake) LabResult(context.Context, authctx.Principal, string) (pdf.File, error) {
	return f.file("lab")
}
func (f *fake) Requisition(context.Context, authctx.Principal, string) (pdf.File, error) {
	return f.file("req")
}
func (f *fake) Summary(context.Context, authctx.Principal, string) (pdf.File, error) {
	return f.file("summary")
}
func (f *fake) Ecg(context.Context, authctx.Principal, string) (pdf.File, error) {
	return f.file("ecg")
}

func serve(t *testing.T, f *fake, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	verify := func(tok string) (authctx.Principal, error) {
		if tok == "ok" {
			return authctx.Principal{UserID: "u", FacilityID: "f", Role: "doctor"}, nil
		}
		return authctx.Principal{}, context.Canceled
	}
	h := printinghttp.New(f, verify)
	srv := httpx.NewRouter(config.Config{}, h.Mount)
	req := httptest.NewRequest("GET", path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestRoutesHeadersAndDownload(t *testing.T) {
	routes := map[string]string{
		"/api/v1/prescriptions/x/pdf":          "rx",
		"/api/v1/pharmacy/prescriptions/x/pdf": "pharmacy-rx",
		"/api/v1/lab-results/x/pdf":            "lab",
		"/api/v1/lab-orders/x/requisition.pdf": "req",
		"/api/v1/patients/x/summary.pdf":       "summary",
		"/api/v1/ecg/x/pdf":                    "ecg",
	}
	for path, want := range routes {
		f := &fake{}
		rec := serve(t, f, path, "ok")
		if rec.Code != 200 || f.called != want {
			t.Fatalf("%s: %d called %q", path, rec.Code, f.called)
		}
		h := rec.Header()
		if h.Get("Content-Type") != "application/pdf" || h.Get("Cache-Control") != "no-store" || !strings.HasPrefix(h.Get("Content-Disposition"), `inline; filename="`+want) {
			t.Errorf("%s headers: %v", path, h)
		}
		if !strings.HasPrefix(rec.Body.String(), "%PDF-") {
			t.Errorf("%s body is not a pdf", path)
		}
		if got := serve(t, &fake{}, path+"?download=1", "ok").Header().Get("Content-Disposition"); !strings.HasPrefix(got, "attachment;") {
			t.Errorf("%s download: %q", path, got)
		}
		if rec := serve(t, &fake{}, path, ""); rec.Code != 401 {
			t.Errorf("%s anonymous: %d", path, rec.Code)
		}
	}
	f := &fake{}
	serve(t, f, "/api/v1/prescriptions/x/pdf?strict=1", "ok")
	if !f.strict {
		t.Error("strict=1 not passed")
	}
}

func TestErrorsAreJSONAndNotCached(t *testing.T) {
	cases := map[error]struct {
		status int
		code   string
	}{
		domain.ErrNotFound:       {404, "not_found"},
		domain.ErrForbidden:      {403, "forbidden"},
		domain.ErrRxVoid:         {409, "rx_void"},
		domain.ErrResultPending:  {409, "result_pending"},
		domain.ErrNoValues:       {409, "no_values"},
		domain.ErrNotExternal:    {409, "not_external"},
		context.DeadlineExceeded: {500, "internal"},
	}
	for err, want := range cases {
		rec := serve(t, &fake{err: err}, "/api/v1/lab-results/x/pdf", "ok")
		if rec.Code != want.status || !strings.Contains(rec.Body.String(), `"`+want.code+`"`) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%v: %d %s %v", err, rec.Code, rec.Body, rec.Header())
		}
		if strings.Contains(rec.Body.String(), "deadline") {
			t.Error("internal error text leaked")
		}
	}
}
