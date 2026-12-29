package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Results and review (Phase 2 #21). Every read and write of a result is audited with ids only: no values, comments,
// interpretations or names reach the audit log.

var analyteRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,39}$`)

// WithFiles connects the files module: the document of an outside lab. Without it an upload is refused
// (domain.ErrFilesUnavailable) and results never show a file.
func WithFiles(f domain.Files) Option { return func(s *Service) { s.files = f } }

// ResultView is a result with the signed link of its outside-lab document, when it has one.
type ResultView struct {
	domain.Result
	File *domain.FileLink
}

// view adds the file link. No store call is open here.
func (s *Service) view(ctx context.Context, who authctx.Principal, r domain.Result) (ResultView, error) {
	v := ResultView{Result: r}
	if r.FileID != "" && s.files != nil {
		link, err := s.files.Link(ctx, who.FacilityID, who.UserID, who.Role, r.FileID)
		if err != nil {
			return ResultView{}, fmt.Errorf("sign result file: %w", err)
		}
		v.File = &link
	}
	return v, nil
}

// ResultPage is a page of results with the tab counters.
type ResultPage struct {
	Results []domain.Result
	Next    *domain.Cursor
	Counts  domain.ResultCounts
}

// ListResults lists results of the facility, newest first (doctor, nurse, admin). The audit row holds the filters.
func (s *Service) ListResults(ctx context.Context, who authctx.Principal, f domain.ResultFilter) (ResultPage, error) {
	if !who.HasFacility() || !domain.CanReadResults(who.Role) {
		return ResultPage{}, domain.ErrForbidden
	}
	fields := map[string]string{}
	for name, id := range map[string]string{"patient_id": f.PatientID, "order_id": f.OrderID} {
		if id != "" && !uuidRe.MatchString(id) {
			fields[name] = "must be a valid id"
		}
	}
	if f.Status == "" {
		f.Status = domain.FilterAll
	}
	if !contains(domain.ResultFilters, f.Status) {
		fields["status"] = "must be all, pending, to_review, abnormal or reviewed"
	}
	if f.Destination != "" && !contains(domain.Destinations, f.Destination) {
		fields["destination"] = "must be internal or external"
	}
	f.TestCode = strings.ToUpper(strings.TrimSpace(f.TestCode))
	if runes(f.TestCode) > 40 {
		fields["test_code"] = "must be at most 40 characters"
	}
	for name, d := range map[string]string{"from": f.From, "to": f.To} {
		if d != "" && !validDate(d) {
			fields[name] = "must be a date (YYYY-MM-DD)"
		}
	}
	if f.From != "" && f.To != "" && f.From > f.To && fields["from"] == "" && fields["to"] == "" {
		fields["to"] = "must not be before from"
	}
	if len(fields) > 0 {
		return ResultPage{}, invalid(fields)
	}
	limit, err := pageLimit(f.Limit, domain.DefaultResultLimit, domain.MaxResultLimit)
	if err != nil {
		return ResultPage{}, err
	}
	f.Limit = limit
	rows, err := s.store.ListResults(ctx, who.FacilityID, f)
	if err != nil {
		return ResultPage{}, fmt.Errorf("list results: %w", err)
	}
	counts, err := s.store.ResultCounts(ctx, who.FacilityID, f)
	if err != nil {
		return ResultPage{}, fmt.Errorf("count results: %w", err)
	}
	page := ResultPage{Results: rows, Counts: counts}
	if len(rows) > limit {
		page.Results = rows[:limit]
		last := page.Results[limit-1]
		page.Next = &domain.Cursor{At: last.SortAt(), ID: last.ID}
	}
	meta := map[string]any{"filters": resultFilterMeta(f), "count": len(page.Results)}
	if err := s.record(ctx, who, "lab.result.list", "lab_result", "", f.PatientID, meta); err != nil {
		return ResultPage{}, err
	}
	return page, nil
}

func resultFilterMeta(f domain.ResultFilter) map[string]string {
	m := map[string]string{}
	for k, v := range map[string]string{"status": f.Status, "patient_id": f.PatientID, "order_id": f.OrderID, "destination": f.Destination,
		"test_code": f.TestCode, "from": f.From, "to": f.To} {
		if v != "" {
			m[k] = v
		}
	}
	return m
}

// GetResult returns one result with the values and the signed link of its document.
func (s *Service) GetResult(ctx context.Context, who authctx.Principal, id string) (ResultView, error) {
	if !who.HasFacility() || !domain.CanReadResults(who.Role) {
		return ResultView{}, domain.ErrForbidden
	}
	r, err := s.store.GetResult(ctx, who.FacilityID, id)
	if err != nil {
		return ResultView{}, err
	}
	if err := s.record(ctx, who, "lab.result.read", "lab_result", r.ID, r.Patient.ID, nil); err != nil {
		return ResultView{}, err
	}
	return s.view(ctx, who, r)
}

// ValueInput is one typed number of an entry.
type ValueInput struct {
	AnalyteCode string
	Value       float64
}

// EntryInput is the request to enter a result: typed values and/or an assessment, a comment, and the outside lab's
// document. There is no flag: the server computes it.
type EntryInput struct {
	Values     []ValueInput
	Assessment string
	Comment    string
	FileID     string
}

// EnterResult stores the result of a test (nurse or admin; for an outside lab's upload also the front desk). Saving
// again is allowed until a doctor reviews it. When the result was the last held one of its visit, the visit moves
// at_lab to back_from_lab. A failure of that move is returned after the result is stored: saving the same entry again
// repeats the move.
func (s *Service) EnterResult(ctx context.Context, who authctx.Principal, id string, in EntryInput) (ResultView, error) {
	if !who.HasFacility() || !domain.CanUploadExternal(who.Role) {
		return ResultView{}, domain.ErrForbidden
	}
	res, err := s.store.GetResult(ctx, who.FacilityID, id)
	if err != nil {
		return ResultView{}, err
	}
	if res.External() && !domain.CanUploadExternal(who.Role) || !res.External() && !domain.CanEnterResult(who.Role) {
		return ResultView{}, domain.ErrForbidden
	}
	switch {
	case res.Status == domain.ItemCancelled:
		return ResultView{}, domain.ErrResultCancelled
	case res.Reviewed():
		return ResultView{}, domain.ErrAlreadyReviewed
	}
	values, fileID, err := s.validateEntry(ctx, who, res, &in)
	if err != nil {
		return ResultView{}, err
	}
	if fileID != "" && fileID != res.FileID {
		// Claim the document before the result points at it. A save that fails afterwards (a race with a review)
		// leaves the file claimed by this result id but unreferenced: the uploader has to upload it again.
		if err := s.files.Attach(ctx, who.UserID, fileID, res.ID); err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return ResultView{}, invalid(map[string]string{"result_file_id": badFile})
			}
			return ResultView{}, fmt.Errorf("attach result file: %w", err)
		}
	}
	now := s.now()
	saved, err := s.store.SaveResult(ctx, who.FacilityID, res.ID, domain.ResultSave{Values: values, Flag: domain.ResultFlag(values, in.Assessment),
		Comment: in.Comment, FileID: fileID, EnteredBy: who.UserID, At: now, SetCollect: !res.External()})
	if err != nil {
		return ResultView{}, err
	}
	r := saved.Result
	if err := s.record(ctx, who, "lab.result.enter", "lab_result", r.ID, r.Patient.ID, map[string]any{"test_code": r.TestCode, "destination": r.Destination}); err != nil {
		return ResultView{}, err
	}
	if saved.LastHeld && r.VisitID != "" {
		if err := s.visits.BackFromLab(ctx, who.FacilityID, who.UserID, who.Role, r.VisitID); err != nil {
			return ResultView{}, fmt.Errorf("return visit from the lab: %w", err)
		}
	}
	alreadyAbnormal := saved.WasResulted && saved.PrevFlag == domain.FlagAbnormal
	if r.Flag == domain.FlagAbnormal && !alreadyAbnormal && s.notifier != nil {
		if err := s.notifier.AbnormalResult(ctx, who.FacilityID, r.OrderedBy.ID, r.ID); err != nil {
			slog.Error("abnormal lab result notification failed", "error", err, "result_id", r.ID) // delivery is best effort
		}
	}
	return s.view(ctx, who, r)
}

const badFile = "must be a PDF, JPEG or PNG up to 5 MB"

// validateEntry checks the entry against the test and returns the values with their snapshot and flags and the file
// the result will point at ("" for none). A numeric internal test needs every analyte; a test read by eye needs an
// assessment; an outside lab needs a document (an earlier one is kept when the new entry sends none).
func (s *Service) validateEntry(ctx context.Context, who authctx.Principal, res domain.Result, in *EntryInput) ([]domain.Value, string, error) {
	in.Comment = strings.TrimSpace(in.Comment)
	in.Assessment = strings.TrimSpace(in.Assessment)
	in.FileID = strings.TrimSpace(in.FileID)
	f := map[string]string{}
	if runes(in.Comment) > domain.MaxCommentRunes {
		f["comment"] = fmt.Sprintf("must be at most %d characters", domain.MaxCommentRunes)
	}
	if in.Assessment != "" && !contains(domain.Assessments, in.Assessment) {
		f["assessment"] = "must be normal or abnormal"
	}
	byCode := make(map[string]domain.Analyte, len(res.Analytes))
	for _, a := range res.Analytes {
		byCode[a.Code] = a
	}
	values := make([]domain.Value, 0, len(in.Values))
	seen := map[string]bool{}
	for i, v := range in.Values {
		code := strings.ToUpper(strings.TrimSpace(v.AnalyteCode))
		key := fmt.Sprintf("values[%d]", i)
		a, known := byCode[code]
		switch {
		case !analyteRe.MatchString(code) || !known:
			f[key+".analyte_code"] = "unknown analyte"
			continue
		case seen[code]:
			f[key+".analyte_code"] = "duplicate analyte"
			continue
		}
		seen[code] = true
		if !domain.ValidNumber(v.Value) {
			f[key+".value"] = "must be a number of at least 0"
			continue
		}
		values = append(values, domain.Value{AnalyteCode: a.Code, Name: a.Name, Value: v.Value, Unit: a.Unit, RefLow: a.RefLow, RefHigh: a.RefHigh,
			Flag: domain.ValueFlag(v.Value, a.RefLow, a.RefHigh)})
	}

	fileID := ""
	if res.External() {
		fileID = in.FileID
		if fileID == "" {
			fileID = res.FileID
		}
		if fileID == "" && len(f) == 0 {
			return nil, "", &domain.InputError{Code: domain.CodeFileRequired, Fields: map[string]string{"result_file_id": "required"}}
		}
	} else {
		if in.FileID != "" {
			f["result_file_id"] = "only for an outside lab"
		}
		switch {
		case len(res.Analytes) > 0 && len(f) == 0:
			missing := map[string]string{}
			for _, a := range res.Analytes {
				if !seen[a.Code] {
					missing[a.Code] = "required"
				}
			}
			if len(missing) > 0 {
				return nil, "", &domain.InputError{Code: domain.CodeValuesIncomplete, Fields: missing}
			}
		case len(res.Analytes) == 0 && in.Assessment == "" && len(f) == 0:
			return nil, "", &domain.InputError{Code: domain.CodeAssessmentRequired, Fields: map[string]string{"assessment": "required"}}
		}
	}
	if fileID != "" && fileID != res.FileID && len(f) == 0 {
		switch {
		case s.files == nil:
			return nil, "", domain.ErrFilesUnavailable
		case !uuidRe.MatchString(fileID):
			f["result_file_id"] = "must be a valid id"
		default:
			info, err := s.files.Uploaded(ctx, who.UserID, fileID)
			switch {
			case errors.Is(err, domain.ErrNotFound):
				f["result_file_id"] = badFile
			case err != nil:
				return nil, "", fmt.Errorf("check result file: %w", err)
			case info.Purpose != domain.ResultFilePurpose || info.SizeBytes > domain.MaxResultFileBytes || !slices.Contains(domain.ResultFileTypes, mediaType(info.ContentType)):
				f["result_file_id"] = badFile
			}
		}
	}
	if len(f) > 0 {
		return nil, "", invalid(f)
	}
	return values, fileID, nil
}

// mediaType drops the parameters of a media type ("application/pdf; charset=binary").
func mediaType(ct string) string {
	t, _, _ := strings.Cut(ct, ";")
	return strings.ToLower(strings.TrimSpace(t))
}

// ReviewResult marks a result reviewed with an optional interpretation (any doctor of the facility).
func (s *Service) ReviewResult(ctx context.Context, who authctx.Principal, id, interpretation string) (ResultView, error) {
	if !who.HasFacility() || !domain.CanReview(who.Role) {
		return ResultView{}, domain.ErrForbidden
	}
	interpretation = strings.TrimSpace(interpretation)
	if runes(interpretation) > domain.MaxInterpretationRunes {
		return ResultView{}, invalid(map[string]string{"interpretation": fmt.Sprintf("must be at most %d characters", domain.MaxInterpretationRunes)})
	}
	r, err := s.store.ReviewResult(ctx, who.FacilityID, id, who.UserID, interpretation, s.now())
	if err != nil {
		return ResultView{}, err
	}
	if err := s.record(ctx, who, "lab.result.review", "lab_result", r.ID, r.Patient.ID, map[string]any{"test_code": r.TestCode}); err != nil {
		return ResultView{}, err
	}
	return s.view(ctx, who, r)
}

// PatientValues lists the analyte values of a patient for trend charts and the latest-labs panel (doctor, nurse).
func (s *Service) PatientValues(ctx context.Context, who authctx.Principal, patientID string, q domain.ValueQuery) ([]domain.ValuePoint, error) {
	if !who.HasFacility() || !domain.CanReadValues(who.Role) {
		return nil, domain.ErrForbidden
	}
	if !uuidRe.MatchString(patientID) {
		return nil, domain.ErrNotFound
	}
	if _, err := s.patients.Profile(ctx, who.FacilityID, patientID); err != nil {
		return nil, err
	}
	f := map[string]string{}
	q.Code = strings.ToUpper(strings.TrimSpace(q.Code))
	switch {
	case q.Code == "" && !q.Latest:
		f["analyte_code"] = "required unless latest is true"
	case q.Code != "" && !analyteRe.MatchString(q.Code):
		f["analyte_code"] = "must be an analyte code such as HBA1C"
	}
	for name, d := range map[string]string{"from": q.From, "to": q.To} {
		if d != "" && !validDate(d) {
			f[name] = "must be a date (YYYY-MM-DD)"
		}
	}
	if q.From != "" && q.To != "" && q.From > q.To && f["from"] == "" && f["to"] == "" {
		f["to"] = "must not be before from"
	}
	limit, err := pageLimit(q.Limit, domain.DefaultValuesLimit, domain.MaxValuesLimit)
	if err != nil {
		f["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxValuesLimit)
	}
	if len(f) > 0 {
		return nil, invalid(f)
	}
	q.Limit = limit
	pts, err := s.store.PatientValues(ctx, who.FacilityID, patientID, q)
	if err != nil {
		return nil, fmt.Errorf("patient values: %w", err)
	}
	meta := map[string]any{"analyte_code": q.Code, "latest": q.Latest, "count": len(pts)}
	if err := s.record(ctx, who, "lab.value.read", "patient", patientID, patientID, meta); err != nil {
		return nil, err
	}
	return pts, nil
}

// CanReadResultFile answers the files module: who may download the document attached to a result (the staff roles that
// may read results, of the result's facility).
func (s *Service) CanReadResultFile(ctx context.Context, who authctx.Principal, resultID string) (bool, error) {
	if !who.HasFacility() || !domain.CanReadResults(who.Role) {
		return false, nil
	}
	if _, err := s.store.GetResult(ctx, who.FacilityID, resultID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// --- ports for other modules (no audit and no role rule: the calling module authorizes and audits its own access) ---

// AnalyteSeries lists the stored values of one analyte of a patient, oldest first, for the records trend port.
func (s *Service) AnalyteSeries(ctx context.Context, facilityID, patientID, code, from, to string, limit int) ([]domain.ValuePoint, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if !analyteRe.MatchString(code) {
		return nil, nil
	}
	return s.store.PatientValues(ctx, facilityID, patientID, domain.ValueQuery{Code: code, From: from, To: to, Limit: limit})
}

// RecentResults lists the newest resulted tests of a patient for the chart summary.
func (s *Service) RecentResults(ctx context.Context, facilityID, patientID string, limit int) ([]domain.Result, error) {
	rows, err := s.store.ListResults(ctx, facilityID, domain.ResultFilter{PatientID: patientID, ResultedOnly: true, Limit: limit})
	if err != nil {
		return nil, err
	}
	return rows[:min(len(rows), limit)], nil
}

// PendingResults counts the tests of a patient still waiting for a result.
func (s *Service) PendingResults(ctx context.Context, facilityID, patientID string) (int, error) {
	return s.store.PendingForPatient(ctx, facilityID, patientID)
}

// PatientResults lists a patient's reviewed results at the facility, newest first, for the patient app. Only results a
// doctor has reviewed are released to the patient. Like RecentResults it neither authorizes nor audits: the patientview
// module resolves the account's link and audits the read. From and To are facility-local days.
func (s *Service) PatientResults(ctx context.Context, facilityID, patientID, from, to string, limit int) ([]domain.Result, error) {
	rows, err := s.store.ListResults(ctx, facilityID, domain.ResultFilter{PatientID: patientID, Status: domain.FilterReviewed, ResultedOnly: true, From: from, To: to, Limit: limit})
	if err != nil {
		return nil, err
	}
	return rows[:min(len(rows), limit)], nil
}

// PatientResult returns one result with its analytes if it belongs to the patient (ErrNotFound otherwise, also for a
// result of another patient). It does not check release: the caller decides what an unreviewed result means.
func (s *Service) PatientResult(ctx context.Context, facilityID, patientID, id string) (domain.Result, error) {
	r, err := s.store.GetResult(ctx, facilityID, id)
	if err != nil {
		return domain.Result{}, err
	}
	if !strings.EqualFold(r.Patient.ID, patientID) {
		return domain.Result{}, domain.ErrNotFound
	}
	return r, nil
}
