package billinghttp

import (
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/billing/domain"
	"github.com/sangmul/medikmu-backend/internal/billing/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

func (h *Handler) mountTariffs(route func(string, http.Handler)) {
	route("GET /api/v1/doctors/{userId}/consultation-fees", http.HandlerFunc(h.getFees))
	route("PUT /api/v1/doctors/{userId}/consultation-fees", http.HandlerFunc(h.putFees))
	route("GET /api/v1/consultation-fees", http.HandlerFunc(h.allFees))
	route("GET /api/v1/tariffs", http.HandlerFunc(h.getTariffs))
	route("PUT /api/v1/tariffs", http.HandlerFunc(h.putTariffs))
	route("GET /api/v1/billing/recap", http.HandlerFunc(h.recap))
}

func feeRows(fs []domain.Fee) []map[string]any {
	out := make([]map[string]any, len(fs))
	for i, f := range fs {
		out[i] = map[string]any{"id": f.ID, "code": f.Code, "name": f.Name, "length_minutes": f.LengthMinutes, "amount": f.Amount}
	}
	return out
}

func feesBody(d domain.DoctorFees) map[string]any {
	m := map[string]any{"user_id": d.UserID, "is_default": d.IsDefault, "fees": feeRows(d.Fees), "updated_at": tsp(d.UpdatedAt)}
	return m
}

func (h *Handler) getFees(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	d, err := h.tariff.DoctorFees(r.Context(), a, r.PathValue("userId"))
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, feesBody(d))
}

func (h *Handler) putFees(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Fees []struct {
			Code          string `json:"code"`
			Name          string `json:"name"`
			LengthMinutes int    `json:"length_minutes"`
			Amount        int64  `json:"amount"`
		} `json:"fees"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		writeError(w, &domain.ValidationError{Fields: map[string]string{"fees": "must be a list of fee rows with whole-rupiah amounts"}})
		return
	}
	rows := make([]service.FeeInput, len(in.Fees))
	for i, f := range in.Fees {
		rows[i] = service.FeeInput{Code: f.Code, Name: f.Name, LengthMinutes: f.LengthMinutes, Amount: f.Amount}
	}
	d, err := h.tariff.SaveDoctorFees(r.Context(), a, r.PathValue("userId"), rows)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, feesBody(d))
}

func (h *Handler) allFees(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	ds, err := h.tariff.AllDoctorFees(r.Context(), a)
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(ds))
	for i, d := range ds {
		items[i] = map[string]any{"user_id": d.UserID, "doctor_name": d.DoctorName, "is_default": d.IsDefault, "fees": feeRows(d.Fees)}
	}
	respond(w, http.StatusOK, map[string]any{"data": items})
}

func tariffsBody(t domain.Tariffs) map[string]any {
	labs := make([]map[string]any, len(t.Labs))
	for i, l := range t.Labs {
		labs[i] = map[string]any{"test_code": l.Code, "test_name": l.Name, "amount": l.Amount, "standard_amount": l.StandardAmount, "bpjs_covered": l.BPJSCovered}
	}
	return map[string]any{"lab_prices": labs, "document_fees": t.DocumentFees, "updated_at": tsp(t.UpdatedAt)}
}

func (h *Handler) getTariffs(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	t, err := h.tariff.Tariffs(r.Context(), a)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, tariffsBody(t))
}

func (h *Handler) putTariffs(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		LabPrices []struct {
			TestCode string `json:"test_code"`
			Amount   int64  `json:"amount"`
		} `json:"lab_prices"`
		DocumentFees map[string]int64 `json:"document_fees"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		writeError(w, &domain.ValidationError{Fields: map[string]string{"body": "amounts must be whole rupiah"}})
		return
	}
	labs := make([]domain.LabPrice, len(in.LabPrices))
	for i, l := range in.LabPrices {
		labs[i] = domain.LabPrice{Code: l.TestCode, Amount: l.Amount}
	}
	t, err := h.tariff.SaveTariffs(r.Context(), a, labs, in.DocumentFees)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, tariffsBody(t))
}

func recapRow(r domain.RecapRow) map[string]any {
	var id any
	if r.DoctorID != "" {
		id = r.DoctorID
	}
	return map[string]any{"doctor_id": id, "doctor_name": r.DoctorName, "visits": r.Visits, "consultation": r.Consultation, "lab": r.Lab, "medicines": r.Medicines,
		"other": r.Other, "collected": r.Collected, "covered": r.Covered, "open": r.Open}
}

func (h *Handler) recap(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.RecapInput{From: q.Get("from"), To: q.Get("to"), DoctorID: q.Get("doctor_id")}
	switch q.Get("format") {
	case "", "json":
	case "csv":
		raw, err := h.tariff.RecapCSV(r.Context(), a, in)
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="recap-`+in.From+`-`+in.To+`.csv"`)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(raw)
		return
	default:
		writeError(w, &domain.ValidationError{Fields: map[string]string{"format": "must be json or csv"}})
		return
	}
	rc, err := h.tariff.Recap(r.Context(), a, in)
	if err != nil {
		writeError(w, err)
		return
	}
	rows := make([]map[string]any, len(rc.Rows))
	for i, row := range rc.Rows {
		rows[i] = recapRow(row)
	}
	total := recapRow(rc.Total)
	delete(total, "doctor_id")
	delete(total, "doctor_name")
	respond(w, http.StatusOK, map[string]any{"from": rc.From, "to": rc.To, "rows": rows, "total": total})
}
