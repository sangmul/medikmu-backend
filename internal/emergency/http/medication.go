package emergencyhttp

import (
	"errors"
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/emergency/domain"
	"github.com/sangmul/medikmu-backend/internal/emergency/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

func (h *Handler) mountMedication(mux *http.ServeMux, auth, idem func(http.Handler) http.Handler) {
	key := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(idempotency.Header) == "" {
				httpx.Error(w, http.StatusBadRequest, "idempotency_key_missing", "Header Idempotency-Key wajib diisi.")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	mux.Handle("POST /api/v1/emergency/cases/{id}/medications", auth(key(idem(http.HandlerFunc(h.giveMedication)))))
	mux.Handle("GET /api/v1/emergency/cases/{id}/medications", auth(http.HandlerFunc(h.listMedications)))
	mux.Handle("POST /api/v1/emergency/cases/{id}/medications/{med_id}/void", auth(http.HandlerFunc(h.voidMedication)))
	mux.Handle("GET /api/v1/emergency/stock", auth(http.HandlerFunc(h.stock)))
	mux.Handle("GET /api/v1/emergency/services", auth(http.HandlerFunc(h.services)))
	mux.Handle("POST /api/v1/emergency/cases/{id}/charges", auth(key(idem(http.HandlerFunc(h.charge)))))
	mux.Handle("GET /api/v1/emergency/cases/{id}/bill", auth(http.HandlerFunc(h.bill)))
}

// medicationError maps the errors of medication and charges; it reports whether err was one of them.
func medicationError(w http.ResponseWriter, err error) bool {
	var short *domain.StockError
	switch {
	case errors.As(err, &short):
		httpx.ErrorDetails(w, 409, "insufficient_stock", "Stok tidak cukup. Obat kedaluwarsa atau ditahan tidak dihitung.", map[string]any{"have": short.Have, "unit": short.Unit})
	case errors.Is(err, domain.ErrUnavailable):
		httpx.Error(w, 503, "unavailable", "Fitur ini belum tersedia.")
	case errors.Is(err, domain.ErrNoClinicPharmacy):
		httpx.Error(w, 409, "no_clinic_pharmacy", "Fasilitas ini tidak memiliki apotek klinik.")
	case errors.Is(err, domain.ErrProductNotFound):
		httpx.Error(w, 422, "product_not_found", "Obat tidak ditemukan di apotek klinik.")
	case errors.Is(err, domain.ErrWitnessRequired):
		httpx.Error(w, 409, "controlled_witness_required", "Obat terkontrol harus disaksikan petugas lain.")
	case errors.Is(err, domain.ErrWitnessSame):
		httpx.Error(w, 422, "witness_same_as_giver", "Saksi tidak boleh sama dengan pemberi obat.")
	case errors.Is(err, domain.ErrWitnessInvalid):
		httpx.Error(w, 422, "witness_invalid", "Saksi harus apoteker, perawat, atau dokter di fasilitas ini.")
	case errors.Is(err, domain.ErrNoPrice):
		httpx.Error(w, 422, "no_price", "Obat belum punya harga. Berikan tanpa tagihan atau isi harga dulu.")
	case errors.Is(err, domain.ErrBillClosed):
		httpx.Error(w, 409, "bill_closed", "Tagihan sudah dibayar. Biaya setelah pembayaran masuk ke kunjungan baru.")
	case errors.Is(err, domain.ErrBillPaid):
		httpx.Error(w, 409, "bill_paid", "Tagihan sudah dibayar. Atur pengembalian dana di kasir.")
	case errors.Is(err, domain.ErrMedicationNotFound):
		httpx.Error(w, 404, "medication_not_found", "Pemberian obat tidak ditemukan.")
	case errors.Is(err, domain.ErrAlreadyVoided):
		httpx.Error(w, 409, "already_voided", "Pemberian obat ini sudah dibatalkan.")
	case errors.Is(err, domain.ErrVoidWindow):
		httpx.Error(w, 403, "void_window_passed", "Perawat hanya dapat membatalkan dalam 15 menit. Minta dokter.")
	default:
		return false
	}
	return true
}

func person(p *domain.Person) any {
	if p == nil {
		return nil
	}
	return map[string]any{"user_id": p.UserID, "full_name": p.FullName}
}

func medicationBody(m domain.Medication) map[string]any {
	allocs := make([]map[string]any, len(m.Allocations))
	for i, a := range m.Allocations {
		allocs[i] = map[string]any{"batch_id": a.BatchID, "batch_no": a.BatchNo, "expiry": a.Expiry, "qty": a.Qty, "unit_cost": a.UnitCost}
	}
	var voided any
	if m.Voided != nil {
		voided = map[string]any{"at": ts(m.Voided.At), "by": m.Voided.By, "reason": m.Voided.Reason}
	}
	return map[string]any{"id": m.ID, "product_id": m.ProductID, "name": m.Name, "strength": m.Strength, "unit": m.Unit, "qty": m.Qty, "unit_price": m.UnitPrice,
		"allocations": allocs, "at": ts(m.At), "by": person(&m.By), "witness": person(m.Witness), "note": nz(m.Note), "bill_line_id": nz(m.BillLineID), "voided": voided}
}

func billBody(b *service.BillView) any {
	if b == nil {
		return nil
	}
	return map[string]any{"id": b.ID, "number": b.Number, "status": b.Status, "total": b.Total, "covered": b.Covered, "payable": b.Payable}
}

func lineBody(l domain.BillLine) map[string]any {
	return map[string]any{"id": l.ID, "label": l.Label, "amount": l.Amount, "kind": l.Kind, "covered": l.Covered, "ref": nz(l.Ref)}
}

func (h *Handler) giveMedication(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		ProductID   string  `json:"product_id"`
		Qty         int     `json:"qty"`
		Note        *string `json:"note"`
		WitnessUser *string `json:"witness_user_id"`
		Charge      bool    `json:"charge"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	res, err := h.svc.GiveMedication(r.Context(), who, r.PathValue("id"), service.GiveInput{ProductID: req.ProductID, Qty: req.Qty, Note: str(req.Note), WitnessID: str(req.WitnessUser), Charge: req.Charge})
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, map[string]any{"medication": medicationBody(res.Medication), "bill": billBody(res.Bill)})
}

func (h *Handler) listMedications(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	incl := false
	switch v := r.URL.Query().Get("include_voided"); v {
	case "", "false":
	case "true":
		incl = true
	default:
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"include_voided": "true atau false"})
		return
	}
	list, err := h.svc.ListMedications(r.Context(), who, r.PathValue("id"), incl)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]map[string]any, len(list))
	for i, m := range list {
		out[i] = medicationBody(m)
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) voidMedication(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	res, err := h.svc.VoidMedication(r.Context(), who, r.PathValue("id"), r.PathValue("med_id"), req.Reason)
	if err != nil {
		writeError(w, err)
		return
	}
	restored := make([]map[string]any, len(res.Restored))
	for i, a := range res.Restored {
		restored[i] = map[string]any{"batch_id": a.BatchID, "batch_no": a.BatchNo, "qty": a.Qty}
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"medication": medicationBody(res.Medication), "restored": restored})
}

func (h *Handler) stock(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	rows, err := h.svc.Stock(r.Context(), who)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]map[string]any, len(rows))
	for i, x := range rows {
		out[i] = map[string]any{"product_id": x.ID, "name": x.Name, "strength": x.Strength, "unit": x.Unit, "controlled": x.Controlled, "qty": x.Qty, "status": x.Status,
			"min_stock": x.MinStock, "nearest_expiry": nz(x.NearestExpiry), "expiring_soon": x.ExpiringSoon, "expired_qty": x.ExpiredQty}
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) services(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	l, err := h.svc.Services(r.Context(), who, r.URL.Query().Get("case_id"))
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]map[string]any, len(l.Data))
	for i, x := range l.Data {
		out[i] = map[string]any{"code": x.Code, "label": x.Label, "amount": x.Amount, "kind": x.Kind, "per_hour": x.PerHour}
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": out, "observed_hours": l.ObservedHours})
}

func (h *Handler) charge(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Label  string  `json:"label"`
		Amount int64   `json:"amount"`
		Qty    int     `json:"qty"`
		Kind   *string `json:"kind"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	res, err := h.svc.Charge(r.Context(), who, r.PathValue("id"), service.ChargeInput{Label: req.Label, Amount: req.Amount, Qty: req.Qty, Kind: str(req.Kind)})
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, map[string]any{"bill": billBody(res.Bill), "line": lineBody(res.Line)})
}

func (h *Handler) bill(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	b, err := h.svc.Bill(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	lines := make([]map[string]any, len(b.Lines))
	for i, l := range b.Lines {
		lines[i] = lineBody(l)
	}
	var head any
	if b.Bill != nil {
		head = map[string]any{"id": b.Bill.ID, "number": b.Bill.Number, "status": b.Bill.Status}
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"bill": head, "lines": lines, "total": b.Total, "owed": b.Owed})
}
