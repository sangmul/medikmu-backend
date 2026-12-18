package service

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/patientview/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

// LabTemplate is stamped in the PDF metadata. Bump it when the layout changes.
const LabTemplate = "patient-lab-1"

// ItemView is one analyte value with the server's flag.
type ItemView struct {
	Code, Name, Unit, Flag string
	Value, RefMin, RefMax  float64
	Decimals               int
}

// LabSummary is a row of the lab result list.
type LabSummary struct {
	ID             string
	Title          string
	FamilyMemberID string
	MemberName     string
	CollectedOn    string
	Laboratory     string
	FacilityName   string
	Reviewed       bool
	IsNew          bool
	AbnormalCount  int
	at             time.Time
}

// LabDetail is GET /me/lab-results/{id}.
type LabDetail struct {
	LabSummary
	ReportedAt   *time.Time
	ReviewedAt   *time.Time
	Meaning      *string
	DoctorName   string
	DoctorTone   string
	DoctorNote   *string
	Items        []ItemView
	PDFAvailable bool
}

func itemsOf(r domain.LabResult) []ItemView {
	out := make([]ItemView, len(r.Items))
	for i, it := range r.Items {
		out[i] = ItemView{Code: it.Code, Name: it.Name, Unit: it.Unit, Value: it.Value, RefMin: it.RefMin, RefMax: it.RefMax, Decimals: it.Decimal, Flag: Flag(it.Value, it.RefMin, it.RefMax)}
	}
	return out
}

func summaryOf(r domain.LabResult, m domain.Member, l domain.Link, isNew bool) LabSummary {
	collected := ""
	switch {
	case r.CollectedAt != nil:
		collected = day(*r.CollectedAt, l)
	case r.ReportedAt != nil:
		collected = day(*r.ReportedAt, l)
	}
	lab := r.Laboratory
	if lab == "" {
		lab = l.FacilityName
	}
	return LabSummary{ID: r.ID, Title: r.Title, FamilyMemberID: m.ID, MemberName: m.Name, CollectedOn: collected, Laboratory: lab, FacilityName: l.FacilityName,
		Reviewed: r.Reviewed, IsNew: isNew, AbnormalCount: abnormalCount(r.Items), at: resultAt(r)}
}

// LabQuery is GET /me/lab-results.
type LabQuery struct {
	FamilyMemberID string
	Status         string // all | new
	From, To       string
	Limit          int
	Cursor         string
}

// LabPage is a page of results.
type LabPage struct {
	Results []LabSummary
	Next    string
}

// LabResults pages the reviewed lab results of a family member across their facilities, newest first. A result a
// doctor has not reviewed is not released to the patient.
func (s *Service) LabResults(ctx context.Context, who authctx.Principal, q LabQuery) (LabPage, error) {
	m, err := s.member(ctx, who, q.FamilyMemberID)
	if err != nil {
		return LabPage{}, err
	}
	fields := map[string]string{}
	limit, offset := paging(fields, q.Limit, domain.DefaultListLimit, q.Cursor)
	dateField(fields, "from", q.From)
	dateField(fields, "to", q.To)
	if q.Status != "" && q.Status != "all" && q.Status != "new" {
		fields["status"] = "must be all or new"
	}
	if err := invalid(fields); err != nil {
		return LabPage{}, err
	}
	type row struct {
		r domain.LabResult
		l domain.Link
	}
	var rows []row
	for _, l := range m.Links {
		// "new" filters after the fetch, so ask for the cap then.
		ask := offset + limit + 1
		if q.Status == "new" {
			ask = domain.FeedCap
		}
		rs, err := s.labs.Results(ctx, l.FacilityID, l.PatientID, q.From, q.To, ask)
		if err != nil {
			return LabPage{}, err
		}
		for _, r := range rs {
			if !r.Cancelled && r.Reviewed {
				rows = append(rows, row{r, l})
			}
		}
		if err := s.read(ctx, who, l, "lab_result.list", "lab_result", l.PatientID); err != nil {
			return LabPage{}, err
		}
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.r.ID
	}
	viewed, err := s.views.Viewed(ctx, who.UserID, ids)
	if err != nil {
		return LabPage{}, err
	}
	var all []LabSummary
	for _, r := range rows {
		isNew := !viewed[r.r.ID]
		if q.Status == "new" && !isNew {
			continue
		}
		all = append(all, summaryOf(r.r, m, r.l, isNew))
	}
	sortedBy(all, func(a, b LabSummary) bool { return a.at.After(b.at) })
	page, next := window(all, offset, limit)
	return LabPage{Results: page, Next: next}, nil
}

// find locates a result of any of the caller's members: the link whose facility and patient own it.
func (s *Service) find(ctx context.Context, who authctx.Principal, id string) (domain.LabResult, domain.Member, domain.Link, error) {
	if !patientCaller(who) {
		return domain.LabResult{}, domain.Member{}, domain.Link{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return domain.LabResult{}, domain.Member{}, domain.Link{}, domain.ErrLabResultNotFound
	}
	members, err := s.members.All(ctx, who.UserID)
	if err != nil {
		return domain.LabResult{}, domain.Member{}, domain.Link{}, err
	}
	for _, m := range members {
		for _, l := range m.Links {
			r, err := s.labs.Result(ctx, l.FacilityID, l.PatientID, id)
			if errors.Is(err, domain.ErrLabResultNotFound) {
				continue
			}
			if err != nil {
				return domain.LabResult{}, domain.Member{}, domain.Link{}, err
			}
			if r.Cancelled {
				return domain.LabResult{}, domain.Member{}, domain.Link{}, domain.ErrLabResultNotFound
			}
			return r, m, l, nil
		}
	}
	return domain.LabResult{}, domain.Member{}, domain.Link{}, domain.ErrLabResultNotFound
}

// LabResult returns one result of the caller's family members. The first successful read clears "new". Errors:
// ErrLabResultNotFound (also for another account's result), ErrLabResultNotReleased (not reviewed yet).
func (s *Service) LabResult(ctx context.Context, who authctx.Principal, id string) (LabDetail, error) {
	r, m, l, err := s.find(ctx, who, id)
	if err != nil {
		return LabDetail{}, err
	}
	if !r.Reviewed {
		return LabDetail{}, domain.ErrLabResultNotReleased
	}
	viewed, err := s.views.Viewed(ctx, who.UserID, []string{r.ID})
	if err != nil {
		return LabDetail{}, err
	}
	d := LabDetail{LabSummary: summaryOf(r, m, l, !viewed[r.ID]), ReportedAt: r.ReportedAt, ReviewedAt: r.ReviewedAt, Items: itemsOf(r), PDFAvailable: len(r.Items) > 0}
	mean := meaning(r.Items)
	d.Meaning = &mean
	if r.ReviewerName != "" {
		d.DoctorName, d.DoctorTone = r.ReviewerName, toneOf(firstNonEmpty(r.ReviewerID, r.ReviewerName))
	}
	if n := strings.TrimSpace(r.Interpretation); n != "" {
		d.DoctorNote = &n
	}
	if err := s.read(ctx, who, l, "lab_result.view", "lab_result", r.ID); err != nil {
		return LabDetail{}, err
	}
	if err := s.views.MarkViewed(ctx, who.UserID, r.ID, s.now()); err != nil {
		return LabDetail{}, err
	}
	return d, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// LabResultPDF renders the result for the patient. A result without values (an outside lab's document) has no PDF
// here (ErrPDFNotReady). Audited as an export.
func (s *Service) LabResultPDF(ctx context.Context, who authctx.Principal, id string) (pdf.File, error) {
	r, m, l, err := s.find(ctx, who, id)
	if err != nil {
		return pdf.File{}, err
	}
	if !r.Reviewed {
		return pdf.File{}, domain.ErrLabResultNotReleased
	}
	if len(r.Items) == 0 {
		return pdf.File{}, domain.ErrPDFNotReady
	}
	if err := s.read(ctx, who, l, "lab_result.export", "lab_result", r.ID); err != nil {
		return pdf.File{}, err
	}
	sum := summaryOf(r, m, l, false)
	doc := pdf.New("Hasil laboratorium", LabTemplate)
	doc.Footer = l.FacilityName
	w := doc.NewWriter()
	pdf.Header(w, pdf.Letterhead{Name: l.FacilityName}, "Hasil laboratorium")
	w.Pair("Pemeriksaan:", r.Title, pdf.Style{Bold: true})
	w.Pair("Nama:", m.Name, pdf.Style{})
	w.Pair("Tanggal pengambilan:", dmy(sum.CollectedOn), pdf.Style{})
	w.Pair("Laboratorium:", sum.Laboratory, pdf.Style{})
	if r.ReviewerName != "" {
		w.Pair("Ditinjau oleh:", r.ReviewerName, pdf.Style{})
	}
	w.Rule()
	rows := make([][]string, len(r.Items))
	for i, it := range r.Items {
		flag := ""
		switch Flag(it.Value, it.RefMin, it.RefMax) {
		case "low":
			flag = "RENDAH"
		case "high":
			flag = "TINGGI"
		}
		rows[i] = []string{it.Name, num(it.Value, it.Decimal), it.Unit, num(it.RefMin, it.Decimal) + " - " + num(it.RefMax, it.Decimal), flag}
	}
	w.Table([]pdf.Col{{Title: "Pemeriksaan", Width: 170}, {Title: "Hasil", Width: 70, Align: pdf.Right}, {Title: "Satuan", Width: 80},
		{Title: "Rentang normal", Width: 110}, {Title: "Penanda", Width: 67}}, rows)
	w.Gap(6)
	w.Text(meaning(r.Items), pdf.Style{Size: 10}, 0)
	if n := strings.TrimSpace(r.Interpretation); n != "" {
		w.Gap(4)
		w.Pair("Catatan dokter:", n, pdf.Style{})
	}
	return pdf.File{Name: pdf.FileName("hasil-lab", sum.CollectedOn), Data: doc.Bytes()}, nil
}

func num(v float64, decimals int) string { return strconv.FormatFloat(v, 'f', decimals, 64) }
