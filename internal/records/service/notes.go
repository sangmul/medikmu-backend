package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// Notes: every method is doctor only (the nurse, the front desk and the admin get ErrForbidden), scoped to the
// caller's facility, and audited with ids only. The text of a note never reaches the audit log.

// RecordInput creates a record. Specialty defaults to the doctor's profile specialty.
type RecordInput struct {
	VisitID   string
	Specialty string
	Sections  map[string]string
}

func (s *Service) noteAccess(who authctx.Principal) error {
	if !who.HasFacility() || !domain.CanUseNotes(who.Role) {
		return domain.ErrForbidden
	}
	return nil
}

// CreateRecord starts a draft note for a patient, optionally for one of their visits (at most one record per visit).
func (s *Service) CreateRecord(ctx context.Context, who authctx.Principal, patientID string, in RecordInput) (domain.Record, error) {
	if err := s.noteAccess(who); err != nil {
		return domain.Record{}, err
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return domain.Record{}, err
	}
	if in.VisitID != "" {
		visit, err := s.visit(ctx, who, in.VisitID)
		if err != nil {
			return domain.Record{}, err
		}
		if visit.PatientID != patientID {
			return domain.Record{}, domain.ErrNotFound // a visit of another patient is not reachable from this chart
		}
	}
	specialty := in.Specialty
	if specialty == "" && s.doctors != nil {
		var err error
		if specialty, err = s.doctors.Specialty(ctx, who.FacilityID, who.UserID); err != nil {
			return domain.Record{}, fmt.Errorf("doctor specialty: %w", err)
		}
	}
	if specialty == "" || !domain.ValidNoteSpecialty(specialty) {
		return domain.Record{}, invalid(map[string]string{"specialty": "unknown specialty"})
	}
	sections := nonBlank(in.Sections)
	if fields := domain.ValidateSections(specialty, sections); fields != nil {
		return domain.Record{}, invalid(fields)
	}
	rec, err := s.store.CreateRecord(ctx, who.FacilityID, domain.NoteInput{
		PatientID: patientID, VisitID: in.VisitID, DoctorID: who.UserID, Specialty: specialty, Sections: sections}, s.now())
	if err != nil {
		return domain.Record{}, err
	}
	if err := s.record(ctx, who, "record.create", "record", rec.ID, patientID, map[string]any{"visit_id": in.VisitID, "specialty": specialty}); err != nil {
		return domain.Record{}, err
	}
	return rec, nil
}

// RecordView is a record with the clinical context of its visit (summary only: the owning modules hold the detail).
type RecordView struct {
	domain.Record
	Vitals    *domain.Vitals
	Diagnoses []domain.Diagnosis
	Links     domain.Links
}

// GetRecord returns a record and the vitals, diagnoses and attachments of its visit. Any doctor of the facility may
// read it (second opinion, cover); the access is audited.
func (s *Service) GetRecord(ctx context.Context, who authctx.Principal, id string) (RecordView, error) {
	rec, err := s.load(ctx, who, id)
	if err != nil {
		return RecordView{}, err
	}
	view := RecordView{Record: rec, Diagnoses: []domain.Diagnosis{}}
	if rec.VisitID != "" {
		v, verr := s.store.VisitVitals(ctx, who.FacilityID, rec.VisitID)
		switch {
		case verr == nil:
			view.Vitals = &v
		case !errors.Is(verr, domain.ErrNotFound):
			return RecordView{}, verr
		}
		dx, derr := s.store.ListDiagnoses(ctx, who.FacilityID, rec.PatientID, domain.DiagnosisFilter{VisitID: rec.VisitID, Limit: domain.ChartDiagnoses})
		if derr != nil {
			return RecordView{}, derr
		}
		view.Diagnoses = append(view.Diagnoses, dx[:min(len(dx), domain.ChartDiagnoses)]...)
		if s.links != nil {
			if view.Links, err = s.links.LinksForVisit(ctx, who.FacilityID, rec.VisitID); err != nil {
				return RecordView{}, fmt.Errorf("visit links: %w", err)
			}
		}
	}
	if err := s.record(ctx, who, "record.read", "record", rec.ID, rec.PatientID, nil); err != nil {
		return RecordView{}, err
	}
	return view, nil
}

// load returns a record of the caller's facility to a doctor, without auditing.
func (s *Service) load(ctx context.Context, who authctx.Principal, id string) (domain.Record, error) {
	if err := s.noteAccess(who); err != nil {
		return domain.Record{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Record{}, domain.ErrNotFound
	}
	return s.store.GetRecord(ctx, who.FacilityID, id)
}

// loadOwn is load for an action only the author may do.
func (s *Service) loadOwn(ctx context.Context, who authctx.Principal, id string) (domain.Record, error) {
	rec, err := s.load(ctx, who, id)
	if err != nil {
		return domain.Record{}, err
	}
	if rec.Doctor.ID != who.UserID {
		return domain.Record{}, domain.ErrNotAuthor
	}
	return rec, nil
}

// PatchRecord autosaves a draft: the sections present change (a nil value or blank text clears one), the others stay.
// version is the optimistic lock; the result carries the incremented version. Only the author may edit.
func (s *Service) PatchRecord(ctx context.Context, who authctx.Principal, id string, version int, sections map[string]*string) (domain.Record, error) {
	rec, err := s.loadOwn(ctx, who, id)
	if err != nil {
		return domain.Record{}, err
	}
	if rec.Signed() {
		return domain.Record{}, domain.ErrRecordSigned
	}
	fields := map[string]string{}
	if version < 1 {
		fields["version"] = "required"
	}
	if len(sections) == 0 {
		fields["sections"] = "at least one section is required"
	}
	set, clear := map[string]string{}, []string{}
	all := map[string]string{}
	for k, v := range sections {
		all[k] = ""
		if v == nil || *v == "" {
			clear = append(clear, k)
			continue
		}
		set[k] = *v
		all[k] = *v
	}
	for k, why := range domain.ValidateSections(rec.Specialty, all) {
		fields[k] = why
	}
	if len(fields) > 0 {
		return domain.Record{}, invalid(fields)
	}
	now := s.now()
	saved, err := s.store.PatchRecord(ctx, who.FacilityID, rec.ID, version, set, clear, who.UserID, now)
	if err != nil {
		return domain.Record{}, err
	}
	due, err := s.store.ClaimUpdateAudit(ctx, who.FacilityID, rec.ID, now)
	if err != nil {
		return domain.Record{}, err
	}
	if due {
		if err := s.record(ctx, who, "record.update", "record", rec.ID, rec.PatientID, map[string]any{"version": saved.Version}); err != nil {
			return domain.Record{}, err
		}
	}
	return saved, nil
}

// SignRecord signs the draft ("Sign and close") and, when completeVisit is set and the record has a visit, moves the
// visit to done. The two live in different modules, so they are two steps: the record is signed first (it is the
// legal act and is never rolled back); if finishing the visit then fails the call returns the signed record with
// domain.ErrVisitNotCompleted, and repeating the same request (same version) retries only the visit. Only the author
// may sign.
func (s *Service) SignRecord(ctx context.Context, who authctx.Principal, id string, version int, completeVisit bool) (domain.Record, error) {
	rec, err := s.loadOwn(ctx, who, id)
	if err != nil {
		return domain.Record{}, err
	}
	if version < 1 {
		return domain.Record{}, invalid(map[string]string{"version": "required"})
	}
	replay := rec.Signed() && version == rec.Version-1 // the same sign request again
	switch {
	case replay:
		// fall through to retry the visit
	case rec.Signed():
		return domain.Record{}, domain.ErrRecordSigned
	case version != rec.Version:
		return domain.Record{}, &domain.VersionConflictError{Current: rec.Version}
	case !domain.HasContent(rec.Sections):
		return domain.Record{}, domain.ErrRecordEmpty
	default:
		signed, serr := s.store.SignRecord(ctx, who.FacilityID, rec.ID, version, who.UserID, s.now())
		if errors.Is(serr, domain.ErrRecordSigned) {
			// Lost a race against the same request sent twice: if the winner signed this version, this is a replay.
			cur, gerr := s.store.GetRecord(ctx, who.FacilityID, rec.ID)
			if gerr != nil || !cur.Signed() || cur.Version != version+1 || cur.SignedBy == nil || cur.SignedBy.ID != who.UserID {
				return domain.Record{}, serr
			}
			rec = cur
			break
		}
		if serr != nil {
			return domain.Record{}, serr
		}
		rec = signed
		if err := s.record(ctx, who, "record.sign", "record", rec.ID, rec.PatientID, map[string]any{"visit_id": rec.VisitID, "version": rec.Version}); err != nil {
			return domain.Record{}, err
		}
	}
	if completeVisit && rec.VisitID != "" {
		if err := s.visits.Complete(ctx, who.FacilityID, who.UserID, rec.VisitID); err != nil {
			return rec, fmt.Errorf("%w: %w", domain.ErrVisitNotCompleted, err)
		}
	}
	return rec, nil
}

// AddAddendum appends a note to a signed record. Any doctor of the facility may.
func (s *Service) AddAddendum(ctx context.Context, who authctx.Principal, id, text string) (domain.Addendum, error) {
	rec, err := s.load(ctx, who, id)
	if err != nil {
		return domain.Addendum{}, err
	}
	if n := len([]rune(text)); n < 1 || n > domain.MaxAddendumRunes || !domain.HasContent(map[string]string{"t": text}) {
		return domain.Addendum{}, invalid(map[string]string{"text": fmt.Sprintf("must be 1 to %d characters", domain.MaxAddendumRunes)})
	}
	if !rec.Signed() {
		return domain.Addendum{}, domain.ErrRecordNotSigned
	}
	a, err := s.store.AddAddendum(ctx, who.FacilityID, rec.ID, text, who.UserID, s.now())
	if err != nil {
		return domain.Addendum{}, err
	}
	if err := s.record(ctx, who, "record.addendum", "record", rec.ID, rec.PatientID, map[string]any{"addendum_id": a.ID}); err != nil {
		return domain.Addendum{}, err
	}
	return a, nil
}

// RecordQuery filters PatientRecords. From and To are facility-local visit days (inclusive).
type RecordQuery struct {
	From, To, Status string
	Limit            int
	Cursor           *domain.Cursor
}

// RecordPage is a page of the visit history, newest first.
type RecordPage struct {
	Rows []domain.RecordSummary
	Next *domain.Cursor
}

// PatientRecords lists a patient's notes (the "Visit history" tab).
func (s *Service) PatientRecords(ctx context.Context, who authctx.Principal, patientID string, q RecordQuery) (RecordPage, error) {
	if err := s.noteAccess(who); err != nil {
		return RecordPage{}, err
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return RecordPage{}, err
	}
	fields := map[string]string{}
	if q.From != "" && !validDate(q.From) {
		fields["from"] = "format YYYY-MM-DD"
	}
	if q.To != "" && !validDate(q.To) {
		fields["to"] = "format YYYY-MM-DD"
	}
	if q.Status != "" && q.Status != domain.RecordDraft && q.Status != domain.RecordSigned {
		fields["status"] = "must be draft or signed"
	}
	limit, lerr := pageLimit(q.Limit, domain.DefaultRecordList, domain.MaxRecordList)
	if lerr != nil {
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxRecordList)
	}
	if len(fields) > 0 {
		return RecordPage{}, invalid(fields)
	}
	rows, err := s.store.ListRecords(ctx, who.FacilityID, patientID, domain.RecordFilter{From: q.From, To: q.To, Status: q.Status, Cursor: q.Cursor, Limit: limit})
	if err != nil {
		return RecordPage{}, err
	}
	page := RecordPage{Rows: rows}
	if len(rows) > limit {
		page.Rows = rows[:limit]
		last := rows[limit-1]
		page.Next = &domain.Cursor{At: last.CreatedAt, ID: last.ID}
	}
	titled(page.Rows)
	if err := s.record(ctx, who, "record.list", "record", "", patientID, nil); err != nil {
		return RecordPage{}, err
	}
	return page, nil
}

// titled fills Title of each row.
func titled(rows []domain.RecordSummary) {
	for i := range rows {
		primary := ""
		if rows[i].PrimaryDiagnosis != nil {
			primary = rows[i].PrimaryDiagnosis.Title
		}
		rows[i].Title = domain.TitleOf(primary, rows[i].Chief)
	}
}

// DraftCount returns the caller's unsigned notes ("Notes to sign" on the dashboard). It reads counts of the caller's
// own work, no patient data, and is not audited (the dashboard polls it).
func (s *Service) DraftCount(ctx context.Context, who authctx.Principal) (domain.DraftCount, error) {
	if err := s.noteAccess(who); err != nil {
		return domain.DraftCount{}, err
	}
	return s.store.CountDrafts(ctx, who.FacilityID, who.UserID, s.now())
}

// nonBlank drops sections without text, so a draft never stores empty sections.
func nonBlank(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		if v != "" {
			out[k] = v
		}
	}
	return out
}
