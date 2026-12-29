package rxhttp

import (
	"net/http"
	"strconv"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/service"
)

// --- POST /prescriptions/check ---

type checkRequest struct {
	PatientID string      `json:"patient_id"`
	WeightKg  *float64    `json:"weight_kg"`
	Items     []itemInput `json:"items"`
}

type checkIssueBody struct {
	Severity   string  `json:"severity"` // stop | warn
	Code       string  `json:"code"`
	ItemID     *string `json:"item_id"`
	Ingredient *string `json:"ingredient,omitempty"`
	Message    string  `json:"message"`
}

type checkBody struct {
	OK         bool             `json:"ok"`
	Issues     []checkIssueBody `json:"issues"`
	Passed     []string         `json:"passed"`
	NotChecked []string         `json:"not_checked"`
}

func (h *Handler) check(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req checkRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		badBody(w)
		return
	}
	in := draftInput{Items: req.Items}.toDomain()
	res, err := h.svc.Check(r.Context(), who, domain.CheckInput{PatientID: req.PatientID, WeightKg: req.WeightKg, Items: in.Items})
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := checkBody{OK: res.OK, Issues: make([]checkIssueBody, 0, len(res.Issues)), Passed: res.Passed, NotChecked: res.NotChecked}
	for _, i := range res.Issues {
		b := checkIssueBody{Severity: "stop", Code: i.Code, ItemID: optional(i.ItemID), Ingredient: optional(i.Ingredient), Message: i.Message}
		if i.Level != domain.LevelStop {
			b.Severity = "warn"
		}
		out.Issues = append(out.Issues, b)
	}
	writePHI(w, http.StatusOK, out)
}

// --- GET /formulary ---

type annotationBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type formularyBody struct {
	Code               string          `json:"code"`
	Name               string          `json:"name"`
	Strength           *string         `json:"strength"`
	Group              string          `json:"group"`
	Form               string          `json:"form"`
	DefaultDose        string          `json:"default_dose"`
	DefaultFrequency   string          `json:"default_frequency"`
	DefaultDosesPerDay *int            `json:"default_doses_per_day"`
	DefaultDuration    string          `json:"default_duration"`
	DefaultQuantity    string          `json:"default_quantity"`
	DefaultInstruction string          `json:"default_instructions"`
	Penicillin         bool            `json:"penicillin"`
	MinAgeYears        *int            `json:"min_age_years"`
	Stock              *string         `json:"stock"`
	Blocked            *annotationBody `json:"blocked"`
	Unsuitable         *annotationBody `json:"unsuitable"`
}

func annotation(a *domain.Annotation) *annotationBody {
	if a == nil {
		return nil
	}
	return &annotationBody{Code: a.Code, Message: a.Message}
}

func queryInt(r *http.Request, name string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(name))
	return n
}

func (h *Handler) formulary(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	items, err := h.svc.Formulary(r.Context(), who, service.FormularyFilter{Q: q.Get("q"), Group: q.Get("group"), PatientID: q.Get("patient_id"), Limit: queryInt(r, "limit")})
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := struct {
		Data []formularyBody `json:"data"`
	}{Data: make([]formularyBody, 0, len(items))}
	for _, m := range items {
		out.Data = append(out.Data, formularyBody{Code: m.Code, Name: m.Name, Strength: optional(m.Strength), Group: m.Group, Form: m.Form,
			DefaultDose: m.DefaultDose, DefaultFrequency: m.DefaultFrequency, DefaultDosesPerDay: m.DefaultDosesPerDay, DefaultDuration: m.DefaultDuration,
			DefaultQuantity: m.DefaultQuantity, DefaultInstruction: m.DefaultInstruction, Penicillin: m.Penicillin, MinAgeYears: m.MinAgeYears,
			Stock: optional(m.Stock), Blocked: annotation(m.Blocked), Unsuitable: annotation(m.Unsuitable)})
	}
	writePHI(w, http.StatusOK, out)
}

// --- GET /compound-agents ---

type compoundFormBody struct {
	Code     string `json:"code"`
	Label    string `json:"label"`
	Unit     string `json:"unit"`
	Counted  bool   `json:"counted"`
	Topical  bool   `json:"topical"`
	Defaults struct {
		Dose         string `json:"dose"`
		Frequency    string `json:"frequency"`
		Duration     string `json:"duration"`
		Quantity     string `json:"quantity"`
		Instructions string `json:"instructions"`
	} `json:"defaults"`
}

type compoundAgentBody struct {
	Code          string   `json:"code"`
	Name          string   `json:"name"`
	Group         string   `json:"group"`
	Topical       bool     `json:"topical"`
	MaxMgPerKgDay *float64 `json:"max_mg_per_kg_day"`
	TypicalAmount string   `json:"typical_amount"`
	MinAgeYears   *int     `json:"min_age_years"`
	Penicillin    bool     `json:"penicillin"`
}

func (h *Handler) compoundAgents(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	ref, err := h.svc.CompoundAgents(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := struct {
		Forms  []compoundFormBody  `json:"forms"`
		Agents []compoundAgentBody `json:"agents"`
	}{Forms: make([]compoundFormBody, 0, len(ref.Forms)), Agents: make([]compoundAgentBody, 0, len(ref.Agents))}
	for _, f := range ref.Forms {
		b := compoundFormBody{Code: f.Code, Label: f.Label, Unit: f.Unit, Counted: f.Counted, Topical: f.Topical}
		b.Defaults.Dose, b.Defaults.Frequency, b.Defaults.Duration = f.Defaults.Dose, f.Defaults.Frequency, f.Defaults.Duration
		b.Defaults.Quantity, b.Defaults.Instructions = f.Defaults.Quantity, f.Defaults.Instructions
		out.Forms = append(out.Forms, b)
	}
	for _, a := range ref.Agents {
		out.Agents = append(out.Agents, compoundAgentBody{Code: a.Code, Name: a.Name, Group: a.Group, Topical: a.Topical, MaxMgPerKgDay: a.MaxMgPerKgDay,
			TypicalAmount: a.TypicalAmount, MinAgeYears: a.MinAgeYears, Penicillin: a.Penicillin})
	}
	// Global reference data: safe to cache briefly.
	w.Header().Set("Cache-Control", "private, max-age=300")
	httpx.JSON(w, http.StatusOK, out)
}

// --- GET /prescription-templates ---

func (h *Handler) templates(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	ts, err := h.svc.Templates(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	type body struct {
		ID            string   `json:"id"`
		Name          string   `json:"name"`
		Description   string   `json:"description"`
		MedicineCodes []string `json:"medicine_codes"`
		Scope         string   `json:"scope"`
	}
	out := struct {
		Data []body `json:"data"`
	}{Data: make([]body, 0, len(ts))}
	for _, t := range ts {
		codes := t.MedicineCodes
		if codes == nil {
			codes = []string{}
		}
		out.Data = append(out.Data, body{ID: t.ID, Name: t.Name, Description: t.Description, MedicineCodes: codes, Scope: t.Scope})
	}
	writePHI(w, http.StatusOK, out)
}

// --- GET /prescriptions/frequent ---

func (h *Handler) frequent(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	list, err := h.svc.Frequent(r.Context(), who, r.URL.Query().Get("period"), queryInt(r, "limit"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	type body struct {
		Name         string  `json:"name"`
		MedicineCode *string `json:"medicine_code"`
		Count        int     `json:"count"`
	}
	out := struct {
		Data []body `json:"data"`
	}{Data: make([]body, 0, len(list))}
	for _, f := range list {
		out.Data = append(out.Data, body{Name: f.Name, MedicineCode: optional(f.MedicineCode), Count: f.Count})
	}
	writePHI(w, http.StatusOK, out)
}
