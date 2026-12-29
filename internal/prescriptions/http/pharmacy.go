package rxhttp

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/service"
)

// --- GET /pharmacies ---

type pharmacyListingBody struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Address   string `json:"address"`
	Phone     string `json:"phone"`
	IsDefault bool   `json:"is_default"`
}

func (h *Handler) pharmacies(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := domain.PharmacyQuery{Q: r.URL.Query().Get("q")}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"limit": "must be a number"})
			return
		}
		if n == 0 {
			n = -1
		}
		q.Limit = n
	}
	list, err := h.svc.Pharmacies(r.Context(), who, q)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := struct {
		Data []pharmacyListingBody `json:"data"`
	}{Data: make([]pharmacyListingBody, 0, len(list))}
	for _, l := range list {
		out.Data = append(out.Data, pharmacyListingBody{ID: l.ID, Name: l.Name, Kind: l.Kind, Address: l.Address, Phone: l.Phone, IsDefault: l.IsDefault})
	}
	httpx.JSON(w, http.StatusOK, out)
}

// --- the pharmacy's prescriptions ---

type pharmacyPatientBody struct {
	FullName    string   `json:"full_name"`
	BirthDate   string   `json:"birth_date"`
	Sex         string   `json:"sex"`
	Allergies   []string `json:"allergies"`
	PaymentType string   `json:"payment_type"`
}

// pharmacyItemBody is a line as the pharmacy sees it: what dispensing needs and nothing else.
type pharmacyItemBody struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	Strength     *string       `json:"strength"`
	Dose         string        `json:"dose"`
	Frequency    string        `json:"frequency"`
	Duration     string        `json:"duration"`
	Quantity     *string       `json:"quantity"`
	Instructions *string       `json:"instructions"`
	Compound     *compoundBody `json:"compound"`
}

type pharmacyRxBody struct {
	ID         string              `json:"id"`
	Number     string              `json:"number"`
	Status     string              `json:"status"`
	Patient    pharmacyPatientBody `json:"patient"`
	WeightKg   *float64            `json:"weight_kg"`
	Prescriber struct {
		FullName     string `json:"full_name"`
		FacilityName string `json:"facility_name"`
	} `json:"prescriber"`
	Items          []pharmacyItemBody `json:"items"`
	SentAt         string             `json:"sent_at"`
	VerifiedByName *string            `json:"verified_by_name"`
	ReadyAt        *string            `json:"ready_at"`
}

type pharmacyDetailBody struct {
	pharmacyRxBody
	VerifiedAt      *string       `json:"verified_at"`
	PharmacyNote    *string       `json:"pharmacy_note"`
	ReturnReason    *string       `json:"return_reason"`
	CollectedAt     *string       `json:"collected_at"`
	CollectedByName *string       `json:"collected_by_name"`
	StatusHistory   []historyBody `json:"status_history"`
}

func toPharmacyRx(p domain.PharmacyRx) pharmacyRxBody {
	b := pharmacyRxBody{ID: p.ID, Number: p.Number, Status: p.Status, WeightKg: p.WeightKg, Items: make([]pharmacyItemBody, 0, len(p.Items)),
		SentAt: rfc3339(p.SentAt), VerifiedByName: optional(p.VerifiedByName), ReadyAt: optTime(p.ReadyAt)}
	b.Patient = pharmacyPatientBody{FullName: p.Patient.FullName, BirthDate: p.Patient.BirthDate, Sex: p.Patient.Sex, Allergies: p.Patient.Allergies, PaymentType: p.Patient.PaymentType}
	if b.Patient.Allergies == nil {
		b.Patient.Allergies = []string{}
	}
	b.Prescriber.FullName, b.Prescriber.FacilityName = p.PrescriberName, p.PrescriberFacility
	for _, it := range p.Items {
		ib := pharmacyItemBody{ID: it.ID, Name: it.Name, Strength: optional(it.Strength), Dose: it.Dose, Frequency: it.Frequency, Duration: it.Duration,
			Quantity: optional(it.Quantity), Instructions: optional(it.Instructions)}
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

func toPharmacyDetail(p domain.PharmacyRx) pharmacyDetailBody {
	d := pharmacyDetailBody{pharmacyRxBody: toPharmacyRx(p), VerifiedAt: optTime(p.VerifiedAt), PharmacyNote: optional(p.PharmacyNote),
		ReturnReason: optional(p.ReturnReason), CollectedAt: optTime(p.CollectedAt), CollectedByName: optional(p.CollectedByName),
		StatusHistory: make([]historyBody, 0, len(p.History))}
	for _, e := range p.History {
		d.StatusHistory = append(d.StatusHistory, historyBody{Status: e.Status, At: rfc3339(e.At)})
	}
	return d
}

func (h *Handler) pharmacyList(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	req := service.PharmacyQueue{Statuses: q.Get("status"), Q: q.Get("q"), From: q.Get("from"), To: q.Get("to")}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"limit": "must be a number"})
			return
		}
		if n == 0 {
			n = -1
		}
		req.Limit = n
	}
	if raw := q.Get("cursor"); raw != "" {
		c, err := decodeCursor(raw)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"cursor": "is not valid"})
			return
		}
		req.Cursor = &c
	}
	page, err := h.svc.PharmacyList(r.Context(), who, req)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := struct {
		Data       []pharmacyRxBody `json:"data"`
		NextCursor *string          `json:"next_cursor"`
		Counts     struct {
			SentToPharmacy int `json:"sent_to_pharmacy"`
			Preparing      int `json:"preparing"`
			ReadyForPickup int `json:"ready_for_pickup"`
			CollectedToday int `json:"collected_today"`
		} `json:"counts"`
	}{Data: make([]pharmacyRxBody, 0, len(page.Rows))}
	for _, p := range page.Rows {
		out.Data = append(out.Data, toPharmacyRx(p))
	}
	if page.Next != nil {
		c := encodeCursor(*page.Next)
		out.NextCursor = &c
	}
	out.Counts.SentToPharmacy, out.Counts.Preparing = page.Counts.SentToPharmacy, page.Counts.Preparing
	out.Counts.ReadyForPickup, out.Counts.CollectedToday = page.Counts.ReadyForPickup, page.Counts.CollectedToday
	writePHI(w, http.StatusOK, out)
}

func (h *Handler) pharmacyGet(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	p, err := h.svc.PharmacyGet(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toPharmacyDetail(p))
}

// --- actions ---

type actionRequest struct {
	Note          string `json:"note"`
	Reason        string `json:"reason"`
	CollectedBy   string `json:"collected_by"`
	CollectorName string `json:"collector_name"`
	IDChecked     bool   `json:"id_checked"`
	ForceReason   string `json:"force_reason"`
}

// decodeAction reads an optional body: verify and ready work with none.
func decodeAction(w http.ResponseWriter, r *http.Request) (actionRequest, bool) {
	var req actionRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
		badBody(w)
		return req, false
	}
	return req, true
}

func (a actionRequest) service() service.ActionRequest {
	return service.ActionRequest{Note: a.Note, Reason: a.Reason, CollectedBy: a.CollectedBy, CollectorName: a.CollectorName, IDChecked: a.IDChecked, ForceReason: a.ForceReason}
}

func (h *Handler) verifyRx(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	req, ok := decodeAction(w, r)
	if !ok {
		return
	}
	p, err := h.svc.Verify(r.Context(), who, r.PathValue("id"), req.service())
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, struct {
		ID             string  `json:"id"`
		Status         string  `json:"status"`
		VerifiedByName *string `json:"verified_by_name"`
		VerifiedAt     *string `json:"verified_at"`
		PharmacyNote   *string `json:"pharmacy_note"`
	}{p.ID, p.Status, optional(p.VerifiedByName), optTime(p.VerifiedAt), optional(p.PharmacyNote)})
}

func (h *Handler) returnToDoctor(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	req, ok := decodeAction(w, r)
	if !ok {
		return
	}
	p, err := h.svc.Return(r.Context(), who, r.PathValue("id"), req.service())
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, struct {
		ID           string  `json:"id"`
		Status       string  `json:"status"`
		ReturnReason *string `json:"return_reason"`
		PharmacyNote *string `json:"pharmacy_note"`
	}{p.ID, p.Status, optional(p.ReturnReason), optional(p.PharmacyNote)})
}

func (h *Handler) ready(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	req, ok := decodeAction(w, r)
	if !ok {
		return
	}
	p, err := h.svc.Ready(r.Context(), who, r.PathValue("id"), req.service())
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, struct {
		ID           string  `json:"id"`
		Status       string  `json:"status"`
		ReadyAt      *string `json:"ready_at"`
		PharmacyNote *string `json:"pharmacy_note"`
	}{p.ID, p.Status, optTime(p.ReadyAt), optional(p.PharmacyNote)})
}

func (h *Handler) collect(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	req, ok := decodeAction(w, r)
	if !ok {
		return
	}
	p, err := h.svc.Collect(r.Context(), who, r.PathValue("id"), req.service())
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, struct {
		ID              string  `json:"id"`
		Status          string  `json:"status"`
		CollectedAt     *string `json:"collected_at"`
		CollectedByName *string `json:"collected_by_name"`
	}{p.ID, p.Status, optTime(p.CollectedAt), optional(p.CollectedByName)})
}

func (h *Handler) resend(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Destination struct {
			Kind       string `json:"kind"`
			PharmacyID string `json:"pharmacy_id"`
		} `json:"destination"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		badBody(w)
		return
	}
	p, err := h.svc.Resend(r.Context(), who, r.PathValue("id"), service.ResendRequest{DestinationKind: req.Destination.Kind, PharmacyID: req.Destination.PharmacyID})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toDetail(p))
}

type rxCheckBody struct {
	ID    string `json:"id"`
	Level string `json:"level"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

func toChecks(cs []domain.RxCheck) []rxCheckBody {
	out := make([]rxCheckBody, len(cs))
	for i, c := range cs {
		out[i] = rxCheckBody{c.ID, c.Level, c.Title, c.Text}
	}
	return out
}

func shortagesBody(ss []domain.PlanShortage) []map[string]any {
	out := make([]map[string]any, len(ss))
	for i, s := range ss {
		out[i] = map[string]any{"product_id": s.ProductID, "name": s.Name, "need": s.Need, "have": s.Have}
	}
	return out
}

// pharmacyChecks is GET /pharmacy/prescriptions/{id}/checks.
func (h *Handler) pharmacyChecks(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	res, err := h.svc.PharmacyChecks(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	lines := make([]map[string]any, len(res.Plan.Lines))
	for i, l := range res.Plan.Lines {
		lines[i] = map[string]any{"product_id": l.ProductID, "name": l.Name, "strength": optional(l.Strength), "unit": l.Unit, "qty": l.Qty, "unit_price": l.UnitPrice}
	}
	unmatched := res.Plan.Unmatched
	if unmatched == nil {
		unmatched = []string{}
	}
	writePHI(w, http.StatusOK, map[string]any{"checks": toChecks(res.Checks), "has_stop": res.HasStop,
		"plan": map[string]any{"lines": lines, "shortages": shortagesBody(res.Plan.Shortages), "unmatched": unmatched, "value": res.Plan.Value}})
}

// pharmacyLookup is GET /pharmacy/prescriptions/lookup?number=&ready=.
func (h *Handler) pharmacyLookup(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	p, err := h.svc.PharmacyLookup(r.Context(), who, r.URL.Query().Get("number"), r.URL.Query().Get("ready") == "true")
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toPharmacyRx(p))
}
