// Package service implements the digital Buku KIA use cases (#34). Everything here is patient-owned: the caller must be a
// patient (no facility) and the family member must be theirs, else 404. Reads of a patient's own entries are not audited;
// the book export is.
package service

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/kiabook/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// DefaultZone is used when a request has no valid X-Timezone.
var DefaultZone = time.FixedZone("WIB", 7*3600)

// Service holds the use cases.
type Service struct {
	store   domain.Store
	members domain.Members
	preg    domain.Pregnancies
	grants  domain.Grants
	book    domain.Book
	audit   audit.Recorder
	now     func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds a Service.
func New(store domain.Store, members domain.Members, preg domain.Pregnancies, grants domain.Grants, book domain.Book, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, members: members, preg: preg, grants: grants, book: book, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Service) member(ctx context.Context, a authctx.Principal, memberID string) (domain.Member, error) {
	if a.UserID == "" || a.HasFacility() {
		return domain.Member{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(memberID) {
		return domain.Member{}, domain.ErrFamilyMemberNotFound
	}
	return s.members.Member(ctx, a.UserID, memberID)
}

func (s *Service) woman(ctx context.Context, a authctx.Principal, memberID string) (domain.Member, error) {
	m, err := s.member(ctx, a, memberID)
	if err != nil {
		return domain.Member{}, err
	}
	if m.Sex != "F" {
		return domain.Member{}, domain.ErrMemberSexNotFemale
	}
	return m, nil
}

func ageMonths(birth, on time.Time) int {
	if birth.IsZero() {
		return -1
	}
	m := (on.Year()-birth.Year())*12 + int(on.Month()) - int(birth.Month())
	if on.Day() < birth.Day() {
		m--
	}
	return max(0, m)
}

// ---- birth plan ----

// PlanLine is one checklist line as shown.
type PlanLine struct {
	ID, Title string
	Detail    *string
	Done      bool
}

// BirthPlan is GET /kia/birth-plan.
type BirthPlan struct {
	MemberID  string
	DueDate   *string
	Note      string
	Items     []PlanLine
	DoneCount int
	UpdatedAt *time.Time
}

func (s *Service) plan(ctx context.Context, a authctx.Principal, m domain.Member) (BirthPlan, error) {
	states, err := s.store.PlanStates(ctx, m.ID)
	if err != nil {
		return BirthPlan{}, err
	}
	due, hasDue, err := s.preg.Active(ctx, a.UserID, m.ID)
	if err != nil {
		return BirthPlan{}, err
	}
	out := BirthPlan{MemberID: m.ID, Note: domain.BirthPlaceNote, Items: make([]PlanLine, 0, len(domain.PlanItems))}
	if hasDue {
		out.DueDate = &due
	}
	for _, it := range domain.PlanItems {
		line := PlanLine{ID: it.ID, Title: it.Title}
		if st, ok := states[it.ID]; ok {
			line.Done = st.Done
			if out.UpdatedAt == nil || st.UpdatedAt.After(*out.UpdatedAt) {
				t := st.UpdatedAt
				out.UpdatedAt = &t
			}
		}
		switch {
		case it.ID == "due" && hasDue:
			if d, err := time.Parse(time.DateOnly, due); err == nil {
				line.Detail = ptr(d.Format("2 Jan 2006"))
			}
		case it.ID == "jkn" && m.BPJSNumber != "":
			line.Detail = ptr("BPJS Kesehatan card added")
		}
		if line.Done {
			out.DoneCount++
		}
		out.Items = append(out.Items, line)
	}
	return out, nil
}

func ptr[T any](v T) *T { return &v }

// BirthPlan returns the checklist of a woman's family member.
func (s *Service) BirthPlan(ctx context.Context, a authctx.Principal, memberID string) (BirthPlan, error) {
	m, err := s.woman(ctx, a, memberID)
	if err != nil {
		return BirthPlan{}, err
	}
	return s.plan(ctx, a, m)
}

// SetPlanItem ticks or unticks a line and returns the whole plan.
func (s *Service) SetPlanItem(ctx context.Context, a authctx.Principal, memberID, itemID string, done bool) (BirthPlan, error) {
	m, err := s.woman(ctx, a, memberID)
	if err != nil {
		return BirthPlan{}, err
	}
	if !slices.ContainsFunc(domain.PlanItems, func(p domain.PlanItem) bool { return p.ID == itemID }) {
		return BirthPlan{}, domain.ErrItemNotFound
	}
	if err := s.store.SetPlanItem(ctx, m.ID, itemID, done, s.now().UTC()); err != nil {
		return BirthPlan{}, err
	}
	return s.plan(ctx, a, m)
}

// ---- movement counter ----

// MovementView is a day's count.
type MovementView struct {
	Date           string
	Count          int
	Goal           int
	Since          *time.Time
	ElapsedMinutes *int
	CompletedAt    *time.Time
}

func (s *Service) movementView(day string, m *domain.Movement, today string) MovementView {
	v := MovementView{Date: day, Goal: domain.MovementGoal}
	if m == nil {
		return v
	}
	v.Count, v.CompletedAt = m.Count, m.CompletedAt
	since := m.FirstAt.UTC()
	v.Since = &since
	end := m.LastAt
	if m.CompletedAt != nil {
		end = *m.CompletedAt
	} else if day == today {
		end = s.now()
	}
	mins := int(end.Sub(m.FirstAt).Minutes())
	v.ElapsedMinutes = &mins
	return v
}

// Movements returns a day's count (today in the member's zone by default).
func (s *Service) Movements(ctx context.Context, a authctx.Principal, memberID, date string, loc *time.Location) (MovementView, error) {
	m, err := s.woman(ctx, a, memberID)
	if err != nil {
		return MovementView{}, err
	}
	today := s.now().In(loc).Format(time.DateOnly)
	if date == "" {
		date = today
	} else if _, err := time.Parse(time.DateOnly, date); err != nil || date > today {
		return MovementView{}, &domain.ValidationError{Fields: map[string]string{"date": "format YYYY-MM-DD, not in the future"}}
	}
	row, err := s.store.Movement(ctx, m.ID, date)
	if err != nil {
		return MovementView{}, err
	}
	return s.movementView(date, row, today), nil
}

// AddMovement counts one baby movement today. At the goal the count stays and the response says when it was completed.
func (s *Service) AddMovement(ctx context.Context, a authctx.Principal, memberID string, loc *time.Location) (MovementView, error) {
	m, err := s.woman(ctx, a, memberID)
	if err != nil {
		return MovementView{}, err
	}
	if _, ok, err := s.preg.Active(ctx, a.UserID, m.ID); err != nil {
		return MovementView{}, err
	} else if !ok {
		return MovementView{}, domain.ErrNoActivePregnancy
	}
	now := s.now()
	today := now.In(loc).Format(time.DateOnly)
	row, err := s.store.AddMovement(ctx, m.ID, today, now.UTC())
	if err != nil {
		return MovementView{}, err
	}
	return s.movementView(today, &row, today), nil
}

// ---- milestones ----

// MilestoneQuestion is a question with the mother's answer (nil when unanswered).
type MilestoneQuestion struct {
	ID, Text string
	Answer   *bool
}

// Milestones is GET /kia/milestones.
type Milestones struct {
	MemberID         string
	AgeBand          *string
	AgeBandLabel     *string
	ContentAvailable bool
	Version          string
	Questions        []MilestoneQuestion
	YesCount         int
	Answered         int
	Total            int
}

func (s *Service) milestones(ctx context.Context, m domain.Member) (Milestones, error) {
	out := Milestones{MemberID: m.ID, Version: domain.BankVersion, Questions: []MilestoneQuestion{}}
	band := domain.BandFor(ageMonths(m.BirthDate, s.now()))
	if band == 0 {
		return out, nil
	}
	out.AgeBand, out.AgeBandLabel = ptr(domain.BandCode(band)), ptr(domain.BandLabel(band))
	qs := domain.QuestionsFor(band)
	out.ContentAvailable = len(qs) > 0
	answers, err := s.store.Answers(ctx, m.ID)
	if err != nil {
		return Milestones{}, err
	}
	for _, q := range qs {
		mq := MilestoneQuestion{ID: q.ID, Text: q.Text}
		if v, ok := answers[q.ID]; ok {
			mq.Answer = ptr(v)
			out.Answered++
			if v {
				out.YesCount++
			}
		}
		out.Questions = append(out.Questions, mq)
	}
	out.Total = len(qs)
	return out, nil
}

// Milestones returns the child's questions for their age band with the answers so far.
func (s *Service) Milestones(ctx context.Context, a authctx.Principal, memberID string) (Milestones, error) {
	m, err := s.member(ctx, a, memberID)
	if err != nil {
		return Milestones{}, err
	}
	if m.BirthDate.IsZero() {
		return Milestones{}, &domain.ValidationError{Fields: map[string]string{"family_member_id": "birth date is missing"}}
	}
	return s.milestones(ctx, m)
}

// Answer stores an answer (nil clears it) for a question of the child's current age band, and returns the whole body.
func (s *Service) Answer(ctx context.Context, a authctx.Principal, memberID, questionID string, answer *bool) (Milestones, error) {
	m, err := s.member(ctx, a, memberID)
	if err != nil {
		return Milestones{}, err
	}
	if m.BirthDate.IsZero() {
		return Milestones{}, &domain.ValidationError{Fields: map[string]string{"family_member_id": "birth date is missing"}}
	}
	_, qband, ok := domain.FindQuestion(questionID)
	if !ok || qband != domain.BandFor(ageMonths(m.BirthDate, s.now())) {
		return Milestones{}, domain.ErrQuestionNotFound
	}
	if err := s.store.SetAnswer(ctx, m.ID, questionID, qband, answer, s.now().UTC()); err != nil {
		return Milestones{}, err
	}
	return s.milestones(ctx, m)
}

// ---- sharing ----

// Share is GET /kia/share.
type Share struct {
	Grants      []domain.Grant
	LastUpdated *domain.Update
}

// Share lists who may open the book and when a clinic last wrote in it. The code to show comes from the privacy endpoints.
func (s *Service) Share(ctx context.Context, a authctx.Principal, memberID string) (Share, error) {
	m, err := s.member(ctx, a, memberID)
	if err != nil {
		return Share{}, err
	}
	gs, err := s.grants.KIAGrants(ctx, a.UserID, m.ID)
	if err != nil {
		return Share{}, err
	}
	upd, err := s.book.LastUpdated(ctx, a.UserID, m)
	if err != nil {
		return Share{}, err
	}
	return Share{Grants: gs, LastUpdated: upd}, nil
}

// ---- the book as a PDF ----

// Parts of the book.
const (
	PartMother = "mother"
	PartChild  = "child"
)

// Book renders the whole book as a PDF over the member's linked records only. parts is "mother", "child" or both; empty picks
// what applies (mother: a woman of 12 or older; child: up to 6 years). The export is audited per linked facility.
func (s *Service) Book(ctx context.Context, a authctx.Principal, memberID string, parts []string) (pdf.File, error) {
	m, err := s.member(ctx, a, memberID)
	if err != nil {
		return pdf.File{}, err
	}
	months := ageMonths(m.BirthDate, s.now())
	applies := map[string]bool{PartMother: m.Sex == "F" && months >= 12*12, PartChild: months >= 0 && months <= 83}
	if len(parts) == 0 {
		for _, p := range []string{PartMother, PartChild} {
			if applies[p] {
				parts = append(parts, p)
			}
		}
	}
	for _, p := range parts {
		if p != PartMother && p != PartChild {
			return pdf.File{}, &domain.ValidationError{Fields: map[string]string{"parts": "mother, child or both"}}
		}
		if !applies[p] {
			return pdf.File{}, &domain.ValidationError{Fields: map[string]string{"parts": "the " + p + " part does not apply to this family member"}}
		}
	}
	var sections []domain.Section
	for _, p := range parts {
		var got []domain.Section
		if p == PartMother {
			got, err = s.book.Mother(ctx, a.UserID, m)
		} else {
			got, err = s.book.Child(ctx, a.UserID, m)
			if err == nil {
				ms, merr := s.milestones(ctx, m)
				if merr != nil {
					return pdf.File{}, merr
				}
				if sec, ok := milestoneSection(ms); ok {
					got = append(got, sec)
				}
			}
		}
		if err != nil {
			return pdf.File{}, err
		}
		sections = append(sections, got...)
	}
	if len(sections) == 0 {
		return pdf.File{}, domain.ErrPDFNotReady
	}
	for _, l := range m.Links {
		e := audit.Entry{FacilityID: l.FacilityID, ActorID: a.UserID, ActorRole: "patient", Action: "kia.export", Resource: "kia_book", PatientID: l.PatientID}
		if err := s.audit.Record(ctx, e); err != nil {
			return pdf.File{}, fmt.Errorf("audit kia.export: %w", err)
		}
	}
	return render(m, sections, s.now()), nil
}

func milestoneSection(ms Milestones) (domain.Section, bool) {
	if ms.Total == 0 {
		return domain.Section{}, false
	}
	rows := make([][]string, len(ms.Questions))
	for i, q := range ms.Questions {
		ans := "Not answered"
		if q.Answer != nil {
			ans = map[bool]string{true: "Yes", false: "No"}[*q.Answer]
		}
		rows[i] = []string{q.Text, ans}
	}
	return domain.Section{Title: "Development milestones, " + *ms.AgeBandLabel, Cols: []string{"Question", "Answer"}, Rows: rows}, true
}

func render(m domain.Member, sections []domain.Section, now time.Time) pdf.File {
	doc := pdf.New("Buku KIA", "kia-book-1")
	doc.Footer = "Buku KIA digital"
	w := doc.NewWriter()
	pdf.Header(w, pdf.Letterhead{Name: "Medikmu"}, "Buku KIA")
	w.Pair("Nama:", m.Name, pdf.Style{Bold: true})
	if !m.BirthDate.IsZero() {
		w.Pair("Tanggal lahir:", m.BirthDate.Format(time.DateOnly), pdf.Style{})
	}
	for _, sec := range sections {
		w.Gap(8)
		w.Rule()
		w.Text(sec.Title, pdf.Style{Bold: true}, 0)
		for _, l := range sec.Lines {
			w.Text(l, pdf.Style{}, 0)
		}
		if len(sec.Cols) > 0 && len(sec.Rows) > 0 {
			cols := make([]pdf.Col, len(sec.Cols))
			for i, c := range sec.Cols {
				cols[i] = pdf.Col{Title: c, Width: 427 / float64(len(sec.Cols))}
			}
			w.Table(cols, sec.Rows)
		}
	}
	return pdf.File{Name: pdf.FileName("buku-kia-"+now.Format(time.DateOnly), strings.TrimSpace(m.Name)), Data: doc.Bytes()}
}
