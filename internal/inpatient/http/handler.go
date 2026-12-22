// Package inpatienthttp serves the inpatient capacity endpoints (#64).
package inpatienthttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

// Inpatient is the subset of the service the HTTP layer needs.
type Inpatient interface {
	Settings(ctx context.Context, a authctx.Principal) (domain.Settings, error)
	UpdateSettings(ctx context.Context, a authctx.Principal, in domain.SettingsInput) (domain.Settings, error)
	Wards(ctx context.Context, a authctx.Principal) ([]service.Ward, error)
	Beds(ctx context.Context, a authctx.Principal, f domain.BedFilter) ([]service.BedView, error)
	Summary(ctx context.Context, a authctx.Principal) (domain.Counts, error)
	MarkCleaned(ctx context.Context, a authctx.Principal, id string) (service.BedView, error)
	SetOutOfService(ctx context.Context, a authctx.Principal, id string, out bool, reason string) (service.BedView, error)
}

type ctx = context.Context

// Option customises a Handler.
type Option func(*Handler)

// Handler serves the endpoints.
type Handler struct {
	svc    Inpatient
	verify httpx.TokenVerifier
	adm    Admissions
	dis    Discharging
	sur    Surgeries
	ref    Referrals
	med    Medication
	idem   idempotency.Store
}

// New returns a Handler.
func New(svc Inpatient, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/inpatient/settings", auth(http.HandlerFunc(h.getSettings)))
	mux.Handle("PUT /api/v1/inpatient/settings", auth(http.HandlerFunc(h.putSettings)))
	mux.Handle("GET /api/v1/inpatient/wards", auth(http.HandlerFunc(h.wards)))
	mux.Handle("GET /api/v1/inpatient/beds", auth(http.HandlerFunc(h.beds)))
	mux.Handle("GET /api/v1/inpatient/bed-board/summary", auth(http.HandlerFunc(h.summary)))
	mux.Handle("POST /api/v1/inpatient/beds/{id}/cleaned", auth(http.HandlerFunc(h.cleaned)))
	mux.Handle("PUT /api/v1/inpatient/beds/{id}/out-of-service", auth(http.HandlerFunc(h.outOfService)))
	h.mountAdmissions(mux, auth)
}

func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

func settingsBody(s domain.Settings) map[string]any {
	var at any
	if s.UpdatedAt != nil {
		at = s.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"facility_id": s.FacilityID, "inpatient_enabled": s.Enabled, "on_duty_doctor_confirmed": s.OnDutyConfirmed, "bed_count": s.BedCount,
		"max_beds": domain.MaxBeds, "max_stay_days": domain.MaxStayDays, "major_surgery_enabled": s.MajorSurgery, "updated_at": at,
	}
}

func bedBody(b service.BedView) map[string]any {
	var reason, adm any
	if b.Reason != "" {
		reason = b.Reason
	}
	if b.Stay != nil {
		adm = map[string]any{
			"id": b.Stay.ID, "number": b.Stay.Number, "patient_name": b.Stay.PatientName, "age": b.Stay.Age, "sex": b.Stay.Sex,
			"diagnosis": b.Stay.Diagnosis, "doctor_name": b.Stay.DoctorName, "stay_day": b.StayDay, "near_limit": b.NearLimit, "over_stay": b.OverStay,
		}
	}
	return map[string]any{"id": b.ID, "name": b.Name, "ward": b.Ward, "status": b.Status, "reason": reason, "admission": adm}
}

func (h *Handler) getSettings(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	s, err := h.svc.Settings(r.Context(), who)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, settingsBody(s))
}

func (h *Handler) putSettings(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Enabled         *bool `json:"inpatient_enabled"`
		OnDutyConfirmed *bool `json:"on_duty_doctor_confirmed"`
		BedCount        *int  `json:"bed_count"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan tidak valid.")
		return
	}
	if req.Enabled == nil || req.OnDutyConfirmed == nil || req.BedCount == nil {
		writeError(w, &domain.ValidationError{Fields: map[string]string{"body": "inpatient_enabled, on_duty_doctor_confirmed dan bed_count wajib diisi"}})
		return
	}
	s, err := h.svc.UpdateSettings(r.Context(), who, domain.SettingsInput{Enabled: *req.Enabled, OnDutyConfirmed: *req.OnDutyConfirmed, BedCount: *req.BedCount})
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, settingsBody(s))
}

func (h *Handler) wards(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	ws, err := h.svc.Wards(r.Context(), who)
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(ws))
	for i, x := range ws {
		items[i] = map[string]any{"id": x.ID, "label": x.Label, "bed_count": x.BedCount}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": items})
}

func (h *Handler) beds(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	beds, err := h.svc.Beds(r.Context(), who, domain.BedFilter{Ward: q.Get("ward"), Status: q.Get("status")})
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(beds))
	for i, b := range beds {
		items[i] = bedBody(b)
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": items})
}

func (h *Handler) summary(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	c, err := h.svc.Summary(r.Context(), who)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"total": c.Total, "occupied": c.Occupied, "free": c.Free, "cleaning": c.Cleaning,
		"out_of_service": c.OutOfService, "over_stay": c.OverStay, "due_today": c.DueToday, "admitted_today": c.AdmittedToday})
}

func (h *Handler) cleaned(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	b, err := h.svc.MarkCleaned(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, bedBody(b))
}

func (h *Handler) outOfService(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Out    *bool  `json:"out_of_service"`
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || req.Out == nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan tidak valid.")
		return
	}
	b, err := h.svc.SetOutOfService(r.Context(), who, r.PathValue("id"), *req.Out, req.Reason)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, bedBody(b))
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	var biu *domain.BedsInUseError
	var occ *domain.BedOccupiedError
	var inc *domain.RoundIncompleteError
	var dinc *domain.DischargeIncompleteError
	var blocked *domain.DischargeBlockedError
	var busy *domain.RoomBusyError
	var chk *domain.ChecklistIncompleteError
	var allergy *domain.AllergyConflictError
	var held *domain.OrderHeldError
	var stock *domain.InsufficientStockError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.As(err, &biu):
		httpx.ErrorDetails(w, http.StatusConflict, "beds_in_use", "Tempat tidur masih dipakai, jumlah tidak bisa dikurangi.", map[string]int{"min": biu.Min})
	case errors.As(err, &occ):
		httpx.ErrorDetails(w, http.StatusConflict, "bed_occupied", "Tempat tidur sedang dipakai pasien.", map[string]string{"admission": occ.Admission})
	case errors.As(err, &inc):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "round_incomplete", "Lengkapi S, O, A dan P sebelum menandatangani.", map[string]string{"field": inc.Field})
	case errors.As(err, &dinc):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "discharge_incomplete", "Lengkapi ringkasan pulang sebelum menandatangani.", map[string]string{"field": dinc.Field})
	case errors.As(err, &blocked):
		httpx.ErrorDetails(w, http.StatusConflict, "discharge_blocked", "Pasien belum dapat pulang.", map[string]any{"blockers": blocked.Blockers})
	case errors.As(err, &busy):
		httpx.ErrorDetails(w, http.StatusConflict, "room_busy", "Kamar operasi sudah dipakai pada jam itu.", map[string]any{"room": busy.Room, "patient_name": busy.PatientName, "from": ts(busy.From), "to": ts(busy.To)})
	case errors.As(err, &chk):
		httpx.ErrorDetails(w, http.StatusConflict, "checklist_incomplete", "Daftar periksa pra-operasi belum lengkap.", map[string]int{"done": chk.Done, "total": chk.Total})
	case errors.Is(err, domain.ErrReferralNotFound):
		httpx.Error(w, 404, "referral_not_found", "Rujukan tidak ditemukan.")
	case errors.Is(err, domain.ErrReferralOpen):
		httpx.Error(w, 409, "referral_open", "Rawat inap ini sudah punya rujukan keluar yang berjalan.")
	case errors.Is(err, domain.ErrChecksNotConfirmed):
		httpx.Error(w, 409, "checks_not_confirmed", "Pastikan tempat tidur siap dan dokter setuju.")
	case errors.As(err, &allergy):
		httpx.ErrorDetails(w, http.StatusConflict, "allergy_conflict", "Obat cocok dengan alergi pasien. Jangan diberikan.", map[string]string{"allergy": allergy.Allergy})
	case errors.As(err, &held):
		httpx.ErrorDetails(w, http.StatusConflict, "order_held", "Obat ini sedang ditahan dokter.", map[string]string{"reason": held.Reason})
	case errors.As(err, &stock):
		httpx.ErrorDetails(w, http.StatusConflict, "insufficient_stock", "Stok tidak cukup. Hubungi farmasi.", map[string]any{"have": stock.Have, "unit": stock.Unit})
	case errors.Is(err, domain.ErrMedProductNotFound):
		httpx.Error(w, 422, "product_not_found", "Pilih obat dari stok.")
	case errors.Is(err, domain.ErrDuplicateOrder):
		httpx.Error(w, 409, "duplicate_order", "Obat ini sudah diresepkan. Hentikan instruksi lama dulu.")
	case errors.Is(err, domain.ErrOrderAlreadyStop):
		httpx.Error(w, 409, "order_already_stopped", "Instruksi obat sudah dihentikan.")
	case errors.Is(err, domain.ErrOrderStopped):
		httpx.Error(w, 409, "order_stopped", "Instruksi obat sudah dihentikan.")
	case errors.Is(err, domain.ErrCourseFinished):
		httpx.Error(w, 409, "course_finished", "Lama terapi sudah selesai.")
	case errors.Is(err, domain.ErrSlotRequired):
		httpx.Error(w, 422, "slot_required", "Pilih jam pemberian obat.")
	case errors.Is(err, domain.ErrSlotNotPlanned):
		httpx.Error(w, 422, "slot_not_planned", "Jam pemberian tidak ada dalam jadwal obat ini.")
	case errors.Is(err, domain.ErrDoseRecorded):
		httpx.Error(w, 409, "dose_already_recorded", "Dosis pada jam ini sudah dicatat.")
	case errors.Is(err, domain.ErrIDCheckRequired):
		httpx.Error(w, 422, "id_check_required", "Periksa gelang pasien dulu: nama dan tanggal lahir.")
	case errors.Is(err, domain.ErrAllergyCheckReq):
		httpx.Error(w, 422, "allergy_check_required", "Periksa alergi pasien dulu.")
	case errors.Is(err, domain.ErrProductUnavailable):
		httpx.Error(w, 422, "product_unavailable", "Obat tidak lagi ada di katalog farmasi.")
	case errors.Is(err, domain.ErrSecondCheckReq):
		httpx.Error(w, 422, "second_check_required", "Obat ini perlu pemeriksa kedua.")
	case errors.Is(err, domain.ErrCheckerSame):
		httpx.Error(w, 422, "checker_same_as_giver", "Pemeriksa kedua harus orang lain.")
	case errors.Is(err, domain.ErrWitnessInvalid):
		httpx.Error(w, 422, "witness_invalid", "Pemeriksa kedua harus perawat atau dokter di fasilitas ini.")
	case errors.Is(err, domain.ErrSurgeryNotFound):
		httpx.Error(w, 404, "surgery_not_found", "Jadwal operasi tidak ditemukan.")
	case errors.Is(err, domain.ErrChecklistClosed):
		httpx.Error(w, 409, "checklist_closed", "Daftar periksa sudah ditutup.")
	case errors.Is(err, domain.ErrBadTransition):
		httpx.Error(w, 409, "invalid_status_transition", "Status tidak dapat diubah dari kondisi saat ini.")
	case errors.Is(err, domain.ErrAnaesthetistReq):
		httpx.Error(w, 422, "anaesthetist_required", "Anestesi umum atau spinal membutuhkan dokter anestesi.")
	case errors.Is(err, domain.ErrRoomInUse):
		httpx.Error(w, 409, "room_in_use", "Kamar operasi masih dipakai operasi lain.")
	case errors.Is(err, domain.ErrNoReadings):
		httpx.Error(w, http.StatusUnprocessableEntity, "no_readings", "Isi minimal satu hasil pengukuran.")
	case errors.Is(err, domain.ErrInvalidCursor):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"cursor": "tidak valid"})
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrNotAvailable):
		httpx.Error(w, http.StatusNotFound, "inpatient_not_available", "Fasilitas ini tidak menyediakan rawat inap.")
	case errors.Is(err, domain.ErrBedNotFound):
		httpx.Error(w, http.StatusNotFound, "bed_not_found", "Tempat tidur tidak ditemukan.")
	case errors.Is(err, domain.ErrBedNotCleaning):
		httpx.Error(w, http.StatusConflict, "bed_not_cleaning", "Tempat tidur tidak sedang dibersihkan.")
	case errors.Is(err, domain.ErrBedOccupied):
		httpx.Error(w, http.StatusConflict, "bed_occupied", "Tempat tidur sedang dipakai pasien.")
	case errors.Is(err, domain.ErrBedNotOutOfSvc):
		httpx.Error(w, http.StatusConflict, "bed_not_out_of_service", "Tempat tidur tidak sedang di luar layanan.")
	case errors.Is(err, domain.ErrAdmissionNotFound):
		httpx.Error(w, 404, "admission_not_found", "Rawat inap tidak ditemukan.")
	case errors.Is(err, domain.ErrPatientNotFound):
		httpx.Error(w, 404, "patient_not_found", "Pasien tidak ditemukan.")
	case errors.Is(err, domain.ErrOrderNotFound):
		httpx.Error(w, 404, "order_not_found", "Instruksi tidak ditemukan.")
	case errors.Is(err, domain.ErrRoundNotFound):
		httpx.Error(w, 404, "round_not_found", "Visite tidak ditemukan.")
	case errors.Is(err, domain.ErrNotAdmitted):
		httpx.Error(w, 409, "not_admitted", "Pasien tidak sedang dirawat.")
	case errors.Is(err, domain.ErrNotEnabled):
		httpx.Error(w, 409, "inpatient_not_enabled", "Rawat inap belum diaktifkan.")
	case errors.Is(err, domain.ErrNoBeds):
		httpx.Error(w, 409, "no_beds_configured", "Belum ada tempat tidur yang diatur.")
	case errors.Is(err, domain.ErrNoDutyDoctor):
		httpx.Error(w, 409, "no_duty_doctor", "Dokter jaga belum dikonfirmasi.")
	case errors.Is(err, domain.ErrBedCleaning):
		httpx.Error(w, 409, "bed_cleaning", "Tempat tidur sedang dibersihkan.")
	case errors.Is(err, domain.ErrBedOutOfService):
		httpx.Error(w, 409, "bed_out_of_service", "Tempat tidur sedang di luar layanan.")
	case errors.Is(err, domain.ErrAllBedsInUse):
		httpx.Error(w, 409, "all_beds_in_use", "Semua tempat tidur sedang dipakai.")
	case errors.Is(err, domain.ErrAlreadyAdmitted):
		httpx.Error(w, 409, "already_admitted", "Pasien sudah dirawat inap.")
	case errors.Is(err, domain.ErrSameBed):
		httpx.Error(w, 409, "same_bed", "Pasien sudah berada di tempat tidur itu.")
	case errors.Is(err, domain.ErrOrderClosed):
		httpx.Error(w, 409, "order_closed", "Instruksi sudah selesai atau dihentikan.")
	case errors.Is(err, domain.ErrRoundSigned):
		httpx.Error(w, 409, "round_signed", "Visite hari ini sudah ditandatangani. Tambahkan addendum.")
	case errors.Is(err, domain.ErrRoundNotSigned):
		httpx.Error(w, 409, "round_not_signed", "Addendum hanya untuk visite yang sudah ditandatangani.")
	case errors.Is(err, domain.ErrSummarySigned):
		httpx.Error(w, 409, "summary_signed", "Ringkasan sudah ditandatangani dokter. Tidak dapat diubah.")
	case errors.Is(err, domain.ErrAlreadySigned):
		httpx.Error(w, 409, "already_signed", "Ringkasan sudah ditandatangani.")
	case errors.Is(err, domain.ErrSummaryNotSigned):
		httpx.Error(w, 409, "summary_not_signed", "Dokter belum menandatangani ringkasan.")
	case errors.Is(err, domain.ErrMedsNotPrepared):
		httpx.Error(w, 409, "meds_not_prepared", "Obat pulang belum disiapkan.")
	case errors.Is(err, domain.ErrFollowUpNotFuture):
		httpx.Error(w, 422, "follow_up_not_future", "Kontrol harus setelah hari ini.")
	case errors.Is(err, domain.ErrDischargeNotSigned):
		httpx.Error(w, 409, "discharge_not_signed", "Ringkasan pulang belum ditandatangani.")
	case errors.Is(err, domain.ErrBillClosed):
		httpx.Error(w, 409, "bill_closed", "Tagihan sudah dibayar. Tagihan baru diperlukan untuk biaya berikutnya.")
	default:
		slog.Error("inpatient request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
