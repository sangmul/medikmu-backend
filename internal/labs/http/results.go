package labshttp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
	"github.com/sangmul/medikmu-backend/internal/labs/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// --- bodies (mirror api/openapi.yaml) ---

type resultPatientBody struct {
	ID        string `json:"id"`
	FullName  string `json:"full_name"`
	MRN       string `json:"mrn"`
	BirthDate string `json:"birth_date"`
}

type resultSummaryBody struct {
	ID              string            `json:"id"`
	Accession       string            `json:"accession"`
	OrderID         string            `json:"order_id"`
	OrderNumber     string            `json:"order_number"`
	Patient         resultPatientBody `json:"patient"`
	TestCode        string            `json:"test_code"`
	TestName        string            `json:"test_name"`
	Status          string            `json:"status"`
	Flag            *string           `json:"flag"`
	Reviewed        bool              `json:"reviewed"`
	Priority        string            `json:"priority"`
	Destination     string            `json:"destination"`
	ExternalLabName *string           `json:"external_lab_name"`
	WaitForVisit    bool              `json:"wait_for_visit"`
	CollectedAt     *string           `json:"collected_at"`
	ResultedAt      *string           `json:"resulted_at"`
}

func optTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := rfc3339(*t)
	return &s
}

func toResultSummary(r domain.Result) resultSummaryBody {
	return resultSummaryBody{ID: r.ID, Accession: r.Accession, OrderID: r.OrderID, OrderNumber: r.OrderNumber,
		Patient:  resultPatientBody{ID: r.Patient.ID, FullName: r.Patient.FullName, MRN: r.Patient.MRN, BirthDate: r.Patient.BirthDate},
		TestCode: r.TestCode, TestName: r.TestName, Status: r.Status, Flag: optional(r.Flag), Reviewed: r.Reviewed(), Priority: r.Priority,
		Destination: r.Destination, ExternalLabName: optional(r.ExternalLabName), WaitForVisit: r.WaitForVisit,
		CollectedAt: optTime(r.CollectedAt), ResultedAt: optTime(r.ResultedAt)}
}

type labValueBody struct {
	AnalyteCode string  `json:"analyte_code"`
	Name        string  `json:"name"`
	Value       float64 `json:"value"`
	Unit        string  `json:"unit"`
	RefLow      float64 `json:"ref_low"`
	RefHigh     float64 `json:"ref_high"`
	Flag        string  `json:"flag"`
}

type labFileBody struct {
	FileID               string `json:"file_id"`
	Name                 string `json:"name"`
	Size                 int64  `json:"size"`
	DownloadURL          string `json:"download_url"`
	DownloadURLExpiresAt string `json:"download_url_expires_at"`
}

type resultPatient struct {
	resultPatientBody
	Sex string `json:"sex"`
}

type resultBody struct {
	ID              string         `json:"id"`
	Accession       string         `json:"accession"`
	OrderID         string         `json:"order_id"`
	OrderNumber     string         `json:"order_number"`
	Patient         resultPatient  `json:"patient"`
	TestCode        string         `json:"test_code"`
	TestName        string         `json:"test_name"`
	Status          string         `json:"status"`
	Flag            *string        `json:"flag"`
	Priority        string         `json:"priority"`
	Destination     string         `json:"destination"`
	ExternalLabName *string        `json:"external_lab_name"`
	Reason          string         `json:"reason"`
	Values          []labValueBody `json:"values"`
	LabComment      string         `json:"lab_comment"`
	ResultFile      *labFileBody   `json:"result_file"`
	EnteredBy       *personBody    `json:"entered_by"`
	EnteredAt       *string        `json:"entered_at"`
	Reviewed        bool           `json:"reviewed"`
	ReviewedBy      *personBody    `json:"reviewed_by"`
	ReviewedAt      *string        `json:"reviewed_at"`
	Interpretation  string         `json:"interpretation"`
	CollectedAt     *string        `json:"collected_at"`
	ResultedAt      *string        `json:"resulted_at"`
}

func person(p *domain.Person) *personBody {
	if p == nil {
		return nil
	}
	return &personBody{ID: p.ID, FullName: p.FullName}
}

func toResult(v service.ResultView) resultBody {
	r := v.Result
	b := resultBody{ID: r.ID, Accession: r.Accession, OrderID: r.OrderID, OrderNumber: r.OrderNumber,
		Patient:  resultPatient{resultPatientBody{ID: r.Patient.ID, FullName: r.Patient.FullName, MRN: r.Patient.MRN, BirthDate: r.Patient.BirthDate}, r.Patient.Sex},
		TestCode: r.TestCode, TestName: r.TestName, Status: r.Status, Flag: optional(r.Flag), Priority: r.Priority, Destination: r.Destination,
		ExternalLabName: optional(r.ExternalLabName), Reason: r.Reason, Values: make([]labValueBody, 0, len(r.Values)), LabComment: r.Comment,
		EnteredBy: person(r.EnteredBy), EnteredAt: optTime(r.EnteredAt), Reviewed: r.Reviewed(), ReviewedBy: person(r.ReviewedBy),
		ReviewedAt: optTime(r.ReviewedAt), Interpretation: r.Interpretation, CollectedAt: optTime(r.CollectedAt), ResultedAt: optTime(r.ResultedAt)}
	for _, x := range r.Values {
		b.Values = append(b.Values, labValueBody(x))
	}
	if v.File != nil {
		b.ResultFile = &labFileBody{FileID: v.File.FileID, Name: v.File.Name, Size: v.File.Size, DownloadURL: v.File.URL, DownloadURLExpiresAt: rfc3339(v.File.ExpiresAt)}
	}
	return b
}

// --- handlers ---

func (h *Handler) listResults(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, ok := intParam(w, "limit", q.Get("limit"))
	if !ok {
		return
	}
	f := domain.ResultFilter{Status: q.Get("status"), PatientID: q.Get("patient_id"), OrderID: q.Get("order_id"), Destination: q.Get("destination"),
		TestCode: q.Get("test_code"), From: q.Get("from"), To: q.Get("to"), Limit: limit}
	if c := q.Get("cursor"); c != "" {
		dc, err := decodeCursor(c)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"cursor": "malformed"})
			return
		}
		f.Cursor = &dc
	}
	page, err := h.svc.ListResults(r.Context(), who, f)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := struct {
		Data       []resultSummaryBody `json:"data"`
		NextCursor *string             `json:"next_cursor"`
		Counts     map[string]int      `json:"counts"`
	}{Data: make([]resultSummaryBody, 0, len(page.Results)), Counts: map[string]int{"all": page.Counts.All, "pending": page.Counts.Pending,
		"to_review": page.Counts.ToReview, "abnormal": page.Counts.Abnormal, "reviewed": page.Counts.Reviewed}}
	for _, x := range page.Results {
		out.Data = append(out.Data, toResultSummary(x))
	}
	if page.Next != nil {
		c := encodeCursor(*page.Next)
		out.NextCursor = &c
	}
	writePHI(w, http.StatusOK, out)
}

func (h *Handler) getResult(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.svc.GetResult(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toResult(v))
}

func (h *Handler) enterResult(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Values []struct {
			AnalyteCode string          `json:"analyte_code"`
			Value       json.RawMessage `json:"value"`
		} `json:"values"`
		Assessment   *string `json:"assessment"`
		Comment      *string `json:"comment"`
		ResultFileID *string `json:"result_file_id"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	in := service.EntryInput{}
	bad := map[string]string{}
	for i, v := range req.Values {
		var n float64
		if len(v.Value) == 0 || string(v.Value) == "null" || json.Unmarshal(v.Value, &n) != nil {
			bad[fmt.Sprintf("values[%d].value", i)] = "must be a number"
			continue
		}
		in.Values = append(in.Values, service.ValueInput{AnalyteCode: v.AnalyteCode, Value: n})
	}
	if len(bad) > 0 {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", bad)
		return
	}
	if req.Assessment != nil {
		in.Assessment = *req.Assessment
	}
	if req.Comment != nil {
		in.Comment = *req.Comment
	}
	if req.ResultFileID != nil {
		in.FileID = *req.ResultFileID
	}
	v, err := h.svc.EnterResult(r.Context(), who, r.PathValue("id"), in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toResult(v))
}

func (h *Handler) reviewResult(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Interpretation string `json:"interpretation"`
	}
	if r.ContentLength != 0 {
		if err := httpx.DecodeJSON(w, r, &req); err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
			return
		}
	}
	v, err := h.svc.ReviewResult(r.Context(), who, r.PathValue("id"), req.Interpretation)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toResult(v))
}

func (h *Handler) patientLabValues(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, ok := intParam(w, "limit", q.Get("limit"))
	if !ok {
		return
	}
	latest := false
	switch q.Get("latest") {
	case "", "false":
	case "true":
		latest = true
	default:
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"latest": "must be true or false"})
		return
	}
	pts, err := h.svc.PatientValues(r.Context(), who, r.PathValue("id"), domain.ValueQuery{Code: q.Get("analyte_code"), Latest: latest,
		From: q.Get("from"), To: q.Get("to"), Limit: limit})
	if err != nil {
		writeError(w, r, err)
		return
	}
	type point struct {
		Date        string  `json:"date"`
		AnalyteCode string  `json:"analyte_code"`
		Name        string  `json:"name"`
		Value       float64 `json:"value"`
		Unit        string  `json:"unit"`
		RefLow      float64 `json:"ref_low"`
		RefHigh     float64 `json:"ref_high"`
		Flag        string  `json:"flag"`
		ResultID    string  `json:"result_id"`
	}
	out := struct {
		Data []point `json:"data"`
	}{Data: make([]point, 0, len(pts))}
	for _, p := range pts {
		out.Data = append(out.Data, point{p.Date, p.AnalyteCode, p.Name, p.Value, p.Unit, p.RefLow, p.RefHigh, p.Flag, p.ResultID})
	}
	writePHI(w, http.StatusOK, out)
}
