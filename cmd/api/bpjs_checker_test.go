package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/platform/bpjs"
)

// A number BPJS does not know reaches the family module as an inactive card, not as an error; an outage stays an error.
func TestBPJSCheckerAdapter(t *testing.T) {
	mode := "notfound"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if mode == "down" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"metaData":{"code":"201","message":"Peserta tidak ditemukan"},"response":null}`))
	}))
	defer srv.Close()
	vc, err := bpjs.New(bpjs.Config{BaseURL: srv.URL, ConsID: "1", SecretKey: "2", UserKey: "3"})
	if err != nil {
		t.Fatal(err)
	}
	c := bpjsChecker{vc}
	if r, err := c.Check(context.Background(), "0001234567890"); err != nil || r.Active || r.Text != "Tidak ditemukan" {
		t.Errorf("not found: %+v %v", r, err)
	}
	mode = "down"
	if _, err := c.Check(context.Background(), "0001234567890"); err == nil {
		t.Error("an outage must be an error so the cache keeps the last answer")
	}
}
