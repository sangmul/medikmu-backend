// Package rxhttp exposes the prescriptions module over HTTP. Role and facility checks live in the service.
package rxhttp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/service"
)

// Prescriptions is the subset of the prescriptions service the HTTP layer needs.
type Prescriptions interface {
	Create(ctx context.Context, who authctx.Principal, in domain.DraftInput) (domain.Prescription, error)
	Update(ctx context.Context, who authctx.Principal, id string, in domain.DraftInput) (domain.Prescription, error)
	Delete(ctx context.Context, who authctx.Principal, id string) error
	Sign(ctx context.Context, who authctx.Principal, id string, req service.SignRequest) (service.Signed, error)
	Void(ctx context.Context, who authctx.Principal, id, reason string) (domain.Prescription, error)
	Get(ctx context.Context, who authctx.Principal, id string) (domain.Prescription, error)
	List(ctx context.Context, who authctx.Principal, f domain.ListFilter, statuses string) (service.Page, error)
	Medications(ctx context.Context, who authctx.Principal, patientID string) ([]domain.Medicine, error)
	Check(ctx context.Context, who authctx.Principal, in domain.CheckInput) (domain.CheckResult, error)
	Formulary(ctx context.Context, who authctx.Principal, f service.FormularyFilter) ([]domain.FormularyItem, error)
	CompoundAgents(ctx context.Context, who authctx.Principal) (service.CompoundReference, error)
	Templates(ctx context.Context, who authctx.Principal) ([]domain.Template, error)
	Frequent(ctx context.Context, who authctx.Principal, period string, limit int) ([]domain.FrequentMedicine, error)
	Pharmacies(ctx context.Context, who authctx.Principal, q domain.PharmacyQuery) ([]domain.PharmacyListing, error)
	Resend(ctx context.Context, who authctx.Principal, id string, req service.ResendRequest) (domain.Prescription, error)
	PharmacyList(ctx context.Context, who authctx.Principal, req service.PharmacyQueue) (service.PharmacyPage, error)
	PharmacyGet(ctx context.Context, who authctx.Principal, id string) (domain.PharmacyRx, error)
	PharmacyChecks(ctx context.Context, who authctx.Principal, id string) (domain.RxChecks, error)
	PharmacyLookup(ctx context.Context, who authctx.Principal, number string, ready bool) (domain.PharmacyRx, error)
	Verify(ctx context.Context, who authctx.Principal, id string, req service.ActionRequest) (domain.PharmacyRx, error)
	Return(ctx context.Context, who authctx.Principal, id string, req service.ActionRequest) (domain.PharmacyRx, error)
	Ready(ctx context.Context, who authctx.Principal, id string, req service.ActionRequest) (domain.PharmacyRx, error)
	Collect(ctx context.Context, who authctx.Principal, id string, req service.ActionRequest) (domain.PharmacyRx, error)
}

// Handler serves the prescription endpoints.
type Handler struct {
	svc    Prescriptions
	verify httpx.TokenVerifier
	idem   idempotency.Store
}

// Option customises a Handler.
type Option func(*Handler)

// WithIdempotency enables the Idempotency-Key header on POST /prescriptions and POST /prescriptions/{id}/sign.
func WithIdempotency(s idempotency.Store) Option { return func(h *Handler) { h.idem = s } }

// New returns a Handler. verify authenticates access tokens (the auth service's VerifyAccessToken).
func New(svc Prescriptions, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the prescription routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	idem := func(next http.Handler) http.Handler { return next }
	if h.idem != nil {
		idem = idempotency.Middleware(h.idem)
	}
	mux.Handle("POST /api/v1/prescriptions", auth(idem(http.HandlerFunc(h.create))))
	mux.Handle("GET /api/v1/prescriptions", auth(http.HandlerFunc(h.list)))
	mux.Handle("GET /api/v1/prescriptions/{id}", auth(http.HandlerFunc(h.get)))
	mux.Handle("PUT /api/v1/prescriptions/{id}", auth(http.HandlerFunc(h.update)))
	mux.Handle("DELETE /api/v1/prescriptions/{id}", auth(http.HandlerFunc(h.delete)))
	mux.Handle("POST /api/v1/prescriptions/{id}/sign", auth(idem(http.HandlerFunc(h.sign))))
	mux.Handle("POST /api/v1/prescriptions/{id}/void", auth(http.HandlerFunc(h.void)))
	mux.Handle("GET /api/v1/patients/{id}/medications", auth(http.HandlerFunc(h.medications)))
	// Prescribing reference and safety (#23). "check" and "frequent" are literal paths and win over {id}.
	mux.Handle("POST /api/v1/prescriptions/check", auth(http.HandlerFunc(h.check)))
	mux.Handle("GET /api/v1/prescriptions/frequent", auth(http.HandlerFunc(h.frequent)))
	mux.Handle("GET /api/v1/formulary", auth(http.HandlerFunc(h.formulary)))
	mux.Handle("GET /api/v1/compound-agents", auth(http.HandlerFunc(h.compoundAgents)))
	mux.Handle("GET /api/v1/prescription-templates", auth(http.HandlerFunc(h.templates)))
	// Pharmacy hand-off (#24). The /pharmacy/ routes are for the pharmacy facility's staff.
	mux.Handle("GET /api/v1/pharmacies", auth(http.HandlerFunc(h.pharmacies)))
	mux.Handle("POST /api/v1/prescriptions/{id}/resend", auth(http.HandlerFunc(h.resend)))
	mux.Handle("GET /api/v1/pharmacy/prescriptions", auth(http.HandlerFunc(h.pharmacyList)))
	mux.Handle("GET /api/v1/pharmacy/prescriptions/lookup", auth(http.HandlerFunc(h.pharmacyLookup)))
	mux.Handle("GET /api/v1/pharmacy/prescriptions/{id}", auth(http.HandlerFunc(h.pharmacyGet)))
	mux.Handle("GET /api/v1/pharmacy/prescriptions/{id}/checks", auth(http.HandlerFunc(h.pharmacyChecks)))
	mux.Handle("POST /api/v1/pharmacy/prescriptions/{id}/verify", auth(http.HandlerFunc(h.verifyRx)))
	mux.Handle("POST /api/v1/pharmacy/prescriptions/{id}/return", auth(http.HandlerFunc(h.returnToDoctor)))
	mux.Handle("POST /api/v1/pharmacy/prescriptions/{id}/ready", auth(http.HandlerFunc(h.ready)))
	mux.Handle("POST /api/v1/pharmacy/prescriptions/{id}/collect", auth(idem(http.HandlerFunc(h.collect)))) // a double tap hands over once
}

// --- bodies (mirror api/openapi.yaml) ---

type ingredientBody struct {
	AgentCode string `json:"agent_code,omitempty"`
	Name      string `json:"name"`
	Amount    string `json:"amount"`
}

type compoundBody struct {
	Form        string           `json:"form"`
	Ingredients []ingredientBody `json:"ingredients"`
}

type itemInput struct {
	ID            string        `json:"id"` // live check only: the client's own line id
	MedicineCode  string        `json:"medicine_code"`
	Name          string        `json:"name"`
	Strength      string        `json:"strength"`
	Dose          string        `json:"dose"`
	Frequency     string        `json:"frequency"`
	DosesPerDay   *int          `json:"doses_per_day"`
	Duration      string        `json:"duration"`
	Quantity      string        `json:"quantity"`
	QuantityCount *int          `json:"quantity_count"`
	Instructions  string        `json:"instructions"`
	Compound      *compoundBody `json:"compound"`
}

type draftInput struct {
	PatientID    string      `json:"patient_id"`
	VisitID      *string     `json:"visit_id"`
	WeightKg     *float64    `json:"weight_kg"`
	WeightSource string      `json:"weight_source"`
	Items        []itemInput `json:"items"`
}

func (b draftInput) toDomain() domain.DraftInput {
	in := domain.DraftInput{PatientID: b.PatientID, WeightKg: b.WeightKg, WeightSource: b.WeightSource, Items: make([]domain.Item, 0, len(b.Items))}
	if b.VisitID != nil {
		in.VisitID = *b.VisitID
	}
	for _, it := range b.Items {
		d := domain.Item{ID: it.ID, MedicineCode: it.MedicineCode, Name: it.Name, Strength: it.Strength, Dose: it.Dose, Frequency: it.Frequency, DosesPerDay: it.DosesPerDay,
			Duration: it.Duration, Quantity: it.Quantity, QuantityCount: it.QuantityCount, Instructions: it.Instructions}
		if it.Compound != nil {
			c := &domain.Compound{Form: it.Compound.Form, Ingredients: make([]domain.Ingredient, 0, len(it.Compound.Ingredients))}
			for _, ing := range it.Compound.Ingredients {
				c.Ingredients = append(c.Ingredients, domain.Ingredient{AgentCode: ing.AgentCode, Name: ing.Name, Amount: ing.Amount})
			}
			d.Compound = c
		}
		in.Items = append(in.Items, d)
	}
	return in
}

type itemBody struct {
	ID            string        `json:"id"`
	MedicineCode  *string       `json:"medicine_code"`
	Name          string        `json:"name"`
	Strength      *string       `json:"strength"`
	Dose          string        `json:"dose"`
	Frequency     string        `json:"frequency"`
	DosesPerDay   *int          `json:"doses_per_day"`
	Duration      string        `json:"duration"`
	Quantity      *string       `json:"quantity"`
	QuantityCount *int          `json:"quantity_count"`
	Instructions  *string       `json:"instructions"`
	Compound      *compoundBody `json:"compound"`
}

type destinationBody struct {
	Kind         string  `json:"kind"`
	PharmacyID   *string `json:"pharmacy_id"`
	PharmacyName *string `json:"pharmacy_name"`
}

type prescriptionBody struct {
	ID      string  `json:"id"`
	Number  *string `json:"number"`
	Status  string  `json:"status"`
	Patient struct {
		ID        string `json:"id"`
		FullName  string `json:"full_name"`
		MRN       string `json:"mrn"`
		BirthDate string `json:"birth_date"`
	} `json:"patient"`
	VisitID *string `json:"visit_id"`
	Doctor  struct {
		ID       string `json:"id"`
		FullName string `json:"full_name"`
	} `json:"doctor"`
	WeightKg     *float64         `json:"weight_kg"`
	WeightSource *string          `json:"weight_source"`
	Items        []itemBody       `json:"items"`
	Destination  *destinationBody `json:"destination"`
	CreatedAt    string           `json:"created_at"`
	UpdatedAt    string           `json:"updated_at"`
	SignedAt     *string          `json:"signed_at"`
}

type historyBody struct {
	Status string `json:"status"`
	At     string `json:"at"`
}

type detailBody struct {
	prescriptionBody
	StatusHistory []historyBody `json:"status_history"`
	VoidedAt      *string       `json:"voided_at"`
	VoidReason    *string       `json:"void_reason"`
	// The pharmacy hand-off (#24), as the prescriber sees it.
	VerifiedByName *string `json:"verified_by_name"`
	VerifiedAt     *string `json:"verified_at"`
	ReadyAt        *string `json:"ready_at"`
	ReturnReason   *string `json:"return_reason"`
	PharmacyNote   *string `json:"pharmacy_note"`
	CollectedBy    *string `json:"collected_by"`
}

func toDestination(d *domain.Destination) *destinationBody {
	if d == nil {
		return nil
	}
	return &destinationBody{Kind: d.Kind, PharmacyID: optional(d.PharmacyID), PharmacyName: optional(d.PharmacyName)}
}

func toPrescription(p domain.Prescription) prescriptionBody {
	b := prescriptionBody{ID: p.ID, Number: optional(p.Number), Status: p.Status, VisitID: optional(p.VisitID), WeightKg: p.WeightKg,
		WeightSource: optional(p.WeightSource), Items: make([]itemBody, 0, len(p.Items)), Destination: toDestination(p.Destination),
		CreatedAt: rfc3339(p.CreatedAt), UpdatedAt: rfc3339(p.UpdatedAt), SignedAt: optTime(p.SignedAt)}
	b.Patient.ID, b.Patient.FullName, b.Patient.MRN, b.Patient.BirthDate = p.Patient.ID, p.Patient.FullName, p.Patient.MRN, p.Patient.BirthDate
	b.Doctor.ID, b.Doctor.FullName = p.Doctor.ID, p.Doctor.FullName
	for _, it := range p.Items {
		ib := itemBody{ID: it.ID, MedicineCode: optional(it.MedicineCode), Name: it.Name, Strength: optional(it.Strength), Dose: it.Dose, Frequency: it.Frequency,
			DosesPerDay: it.DosesPerDay, Duration: it.Duration, Quantity: optional(it.Quantity), QuantityCount: it.QuantityCount, Instructions: optional(it.Instructions)}
		if it.Compound != nil {
			c := &compoundBody{Form: it.Compound.Form, Ingredients: make([]ingredientBody, 0, len(it.Compound.Ingredients))}
			for _, ing := range it.Compound.Ingredients {
				c.Ingredients = append(c.Ingredients, ingredientBody{AgentCode: ing.AgentCode, Name: ing.Name, Amount: ing.Amount})
			}
			ib.Compound = c
		}
		b.Items = append(b.Items, ib)
	}
	return b
}

func toDetail(p domain.Prescription) detailBody {
	d := detailBody{prescriptionBody: toPrescription(p), StatusHistory: make([]historyBody, 0, len(p.History)), VoidedAt: optTime(p.VoidedAt), VoidReason: optional(p.VoidReason),
		VerifiedByName: optional(p.VerifiedByName), VerifiedAt: optTime(p.VerifiedAt), ReadyAt: optTime(p.ReadyAt), ReturnReason: optional(p.ReturnReason),
		PharmacyNote: optional(p.PharmacyNote), CollectedBy: optional(p.CollectedByName)}
	for _, e := range p.History {
		d.StatusHistory = append(d.StatusHistory, historyBody{Status: e.Status, At: rfc3339(e.At)})
	}
	return d
}

// --- handlers ---

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req draftInput
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		badBody(w)
		return
	}
	p, err := h.svc.Create(r.Context(), who, req.toDomain())
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/prescriptions/"+p.ID)
	writePHI(w, http.StatusCreated, toPrescription(p))
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req draftInput
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		badBody(w)
		return
	}
	p, err := h.svc.Update(r.Context(), who, r.PathValue("id"), req.toDomain())
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toPrescription(p))
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.Delete(r.Context(), who, r.PathValue("id")); err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	p, err := h.svc.Get(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toDetail(p))
}

type signRequest struct {
	Destination struct {
		Kind       string `json:"kind"`
		PharmacyID string `json:"pharmacy_id"`
	} `json:"destination"`
	CompleteVisit bool   `json:"complete_visit"`
	SigningToken  string `json:"signing_token"`
	SigningPin    string `json:"signing_pin"`
}

type signedBody struct {
	ID          string          `json:"id"`
	Number      string          `json:"number"`
	Status      string          `json:"status"`
	SignedAt    string          `json:"signed_at"`
	Destination destinationBody `json:"destination"`
	Safety      struct {
		OK     bool                 `json:"ok"`
		Issues []domain.SafetyIssue `json:"issues"`
	} `json:"safety"`
}

func (h *Handler) sign(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req signRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		badBody(w)
		return
	}
	res, err := h.svc.Sign(r.Context(), who, r.PathValue("id"), service.SignRequest{DestinationKind: req.Destination.Kind, PharmacyID: req.Destination.PharmacyID,
		CompleteVisit: req.CompleteVisit, SigningToken: req.SigningToken, SigningPin: req.SigningPin})
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := signedBody{ID: res.ID, Number: res.Number, Status: res.Status, SignedAt: rfc3339(res.SignedAt), Destination: *toDestination(&res.Destination)}
	out.Safety.OK = len(domain.Blocking(res.Issues)) == 0
	out.Safety.Issues = res.Issues
	if out.Safety.Issues == nil {
		out.Safety.Issues = []domain.SafetyIssue{}
	}
	writePHI(w, http.StatusOK, out)
}

func (h *Handler) void(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		badBody(w)
		return
	}
	p, err := h.svc.Void(r.Context(), who, r.PathValue("id"), req.Reason)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toDetail(p))
}

type summaryBody struct {
	ID      string  `json:"id"`
	Number  *string `json:"number"`
	Status  string  `json:"status"`
	Patient struct {
		ID       string `json:"id"`
		FullName string `json:"full_name"`
	} `json:"patient"`
	ItemsSummary string  `json:"items_summary"`
	SignedAt     *string `json:"signed_at"`
	Destination  *string `json:"destination"`
	CreatedAt    string  `json:"created_at"`
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	f := domain.ListFilter{PatientID: q.Get("patient_id"), VisitID: q.Get("visit_id"), From: q.Get("from"), To: q.Get("to")}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"limit": "must be a number"})
			return
		}
		if n == 0 {
			n = -1 // an explicit 0 is out of range, not "default"
		}
		f.Limit = n
	}
	if raw := q.Get("cursor"); raw != "" {
		c, err := decodeCursor(raw)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"cursor": "is not valid"})
			return
		}
		f.Cursor = &c
	}
	page, err := h.svc.List(r.Context(), who, f, q.Get("status"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := struct {
		Data       []summaryBody `json:"data"`
		NextCursor *string       `json:"next_cursor"`
	}{Data: make([]summaryBody, 0, len(page.Rows))}
	for _, s := range page.Rows {
		b := summaryBody{ID: s.ID, Number: optional(s.Number), Status: s.Status, ItemsSummary: s.ItemsSummary, SignedAt: optTime(s.SignedAt),
			Destination: optional(s.DestinationName), CreatedAt: rfc3339(s.CreatedAt)}
		b.Patient.ID, b.Patient.FullName = s.PatientID, s.PatientName
		out.Data = append(out.Data, b)
	}
	if page.Next != nil {
		c := encodeCursor(*page.Next)
		out.NextCursor = &c
	}
	writePHI(w, http.StatusOK, out)
}

type medicationBody struct {
	Name           string  `json:"name"`
	Strength       *string `json:"strength"`
	Detail         string  `json:"detail"`
	Since          string  `json:"since"`
	EndsOn         *string `json:"ends_on"`
	Badge          string  `json:"badge"`
	PrescriptionID string  `json:"prescription_id"`
}

func (h *Handler) medications(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	meds, err := h.svc.Medications(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := struct {
		Data []medicationBody `json:"data"`
	}{Data: make([]medicationBody, 0, len(meds))}
	for _, m := range meds {
		out.Data = append(out.Data, medicationBody{Name: m.Name, Strength: optional(m.Strength), Detail: m.Detail, Since: m.Since, EndsOn: optional(m.EndsOn),
			Badge: m.Badge, PrescriptionID: m.PrescriptionID})
	}
	writePHI(w, http.StatusOK, out)
}

// --- helpers ---

func writePHI(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func optTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := rfc3339(*t)
	return &s
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func badBody(w http.ResponseWriter) {
	httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
}

func encodeCursor(c domain.Cursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d|%s", c.At.UnixNano(), c.ID)))
}

func decodeCursor(s string) (domain.Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return domain.Cursor{}, err
	}
	nanos, id, ok := strings.Cut(string(raw), "|")
	n, perr := strconv.ParseInt(nanos, 10, 64)
	if !ok || perr != nil || len(id) != 36 {
		return domain.Cursor{}, errors.New("malformed cursor")
	}
	return domain.Cursor{At: time.Unix(0, n).UTC(), ID: id}, nil
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	var sf *domain.SafetyFailedError
	var locked *domain.SigningLockedError
	var it *domain.InvalidTransitionError
	var stop *domain.ChecksStopError
	var changed *domain.StockChangedError
	var notReady *domain.NotReadyError
	switch {
	case errors.As(err, &stop):
		cs := make([]map[string]string, len(stop.Checks))
		for i, c := range stop.Checks {
			cs[i] = map[string]string{"id": c.ID, "level": c.Level, "title": c.Title, "text": c.Text}
		}
		httpx.ErrorDetails(w, http.StatusConflict, "checks_stop", "Ada pemeriksaan yang menghentikan resep. Selesaikan atau beri alasan untuk melanjutkan.", map[string]any{"checks": cs})
	case errors.As(err, &changed):
		httpx.ErrorDetails(w, http.StatusConflict, "stock_changed", "Stok berubah sejak verifikasi. Resep belum bisa ditandai siap.", map[string]any{"shortages": shortagesBody(changed.Shortages)})
	case errors.As(err, &notReady):
		httpx.ErrorDetails(w, http.StatusConflict, "not_ready_for_pickup", "Resep belum siap diambil.", map[string]string{"status": notReady.Status})
	case errors.Is(err, domain.ErrNumberRequired):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"number": "wajib diisi"})
	case errors.As(err, &sf):
		details := map[string]string{}
		for _, i := range sf.Issues {
			key := "prescription"
			if i.ItemIndex >= 0 {
				key = fmt.Sprintf("items[%d]", i.ItemIndex)
			}
			if prev, ok := details[key]; ok {
				details[key] = prev + " " + i.Message
			} else {
				details[key] = i.Message
			}
		}
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "safety_check_failed", "Pemeriksaan keamanan obat gagal. Perbaiki resep sebelum menandatangani.", details)
	case errors.As(err, &locked):
		secs := int(math.Ceil(locked.RetryAfter.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		httpx.ErrorDetails(w, http.StatusLocked, "signing_locked", "Penandatanganan dikunci sementara karena terlalu banyak PIN salah.",
			map[string]string{"retry_after_seconds": strconv.Itoa(secs)})
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", ve.Fields)
	case errors.As(err, &it):
		httpx.ErrorDetails(w, http.StatusConflict, "invalid_transition", "Status resep tidak memungkinkan tindakan ini.", map[string]string{"status": it.From})
	case errors.Is(err, domain.ErrPharmacistRequired):
		httpx.Error(w, http.StatusForbidden, "pharmacist_required", "Tindakan ini hanya dapat dilakukan oleh apoteker.")
	case errors.Is(err, domain.ErrIDNotChecked):
		httpx.Error(w, http.StatusUnprocessableEntity, "id_not_checked", "Periksa identitas pengambil obat terlebih dahulu.")
	case errors.Is(err, service.ErrPharmacyDown):
		httpx.Error(w, http.StatusServiceUnavailable, "unavailable", "Layanan apotek belum tersedia.")
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "not_found", "Data tidak ditemukan.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrSigned):
		httpx.Error(w, http.StatusConflict, "rx_signed", "Resep sudah ditandatangani dan tidak dapat diubah.")
	case errors.Is(err, domain.ErrNotSigned):
		httpx.Error(w, http.StatusConflict, "rx_not_signed", "Resep masih berupa draf. Hapus draf, bukan membatalkannya.")
	case errors.Is(err, domain.ErrCollected):
		httpx.Error(w, http.StatusConflict, "rx_collected", "Obat sudah diambil pasien, resep tidak dapat dibatalkan.")
	case errors.Is(err, domain.ErrInPreparation):
		httpx.Error(w, http.StatusConflict, "rx_in_preparation", "Apotek sudah menyiapkan resep ini. Minta apotek mengembalikannya terlebih dahulu.")
	case errors.Is(err, domain.ErrChanged):
		httpx.Error(w, http.StatusConflict, "rx_changed", "Resep diubah saat ditandatangani. Periksa kembali lalu tandatangani lagi.")
	case errors.Is(err, domain.ErrVisitClosed):
		httpx.Error(w, http.StatusConflict, "visit_closed", "Kunjungan sudah dibatalkan, resep tidak dapat dibuat.")
	case errors.Is(err, domain.ErrVisitNotComplete):
		httpx.Error(w, http.StatusConflict, "visit_not_completed", "Resep sudah ditandatangani, tetapi kunjungan belum dapat diselesaikan. Selesaikan kunjungan secara terpisah.")
	case errors.Is(err, domain.ErrPharmacyNotFound):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "pharmacy_not_found", "Apotek tidak ditemukan.", map[string]string{"destination.pharmacy_id": "unknown pharmacy"})
	case errors.Is(err, domain.ErrInvalidPin):
		httpx.Error(w, http.StatusForbidden, "invalid_pin", "PIN salah.")
	case errors.Is(err, domain.ErrPinNotSet):
		httpx.Error(w, http.StatusConflict, "signing_pin_not_set", "PIN penandatanganan belum diatur.")
	case errors.Is(err, domain.ErrReferenceDown):
		httpx.Error(w, http.StatusServiceUnavailable, "unavailable", "Data obat belum tersedia.")
	case errors.Is(err, domain.ErrSigningDown):
		httpx.Error(w, http.StatusServiceUnavailable, "signing_unavailable", "Penandatanganan belum tersedia.")
	default:
		slog.Error("prescriptions request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}
