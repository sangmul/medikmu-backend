package service

import (
	"context"
	"sort"

	"github.com/sangmul/medikmu-backend/internal/immunization/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

func patientCaller(a authctx.Principal) bool { return a.UserID != "" && !a.HasFacility() }

func (s *Service) member(ctx context.Context, a authctx.Principal, memberID string) (domain.Member, error) {
	if !patientCaller(a) || s.members == nil {
		return domain.Member{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(memberID) {
		return domain.Member{}, domain.ErrFamilyMemberNotFound
	}
	return s.members.Member(ctx, a.UserID, memberID)
}

// records reads the member's non-voided doses of every active link, audited per facility before they are used. A dose
// recorded at one clinic counts everywhere the member is linked.
func (s *Service) records(ctx context.Context, a authctx.Principal, m domain.Member, action string) ([]domain.Record, error) {
	var out []domain.Record
	for _, l := range m.Links {
		recs, err := s.store.List(ctx, l.FacilityID, l.PatientID, false)
		if err != nil {
			return nil, err
		}
		if err := s.record(ctx, l.FacilityID, a.UserID, "patient", action, "", l.PatientID, nil); err != nil {
			return nil, err
		}
		for _, r := range recs {
			r.FacilityName = l.FacilityName
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out, nil
}

// Summary counts the schedule.
type Summary struct{ Given, Total, Overdue, Due int }

// MemberOverview is GET /kia/immunizations.
type MemberOverview struct {
	Overview
	MemberID, BirthDate string
	Summary             Summary
}

func summarize(doses []domain.Status) Summary {
	sum := Summary{Total: len(doses)}
	for _, d := range doses {
		switch d.State {
		case domain.StateGiven:
			sum.Given++
		case domain.StateOverdue:
			sum.Overdue++
		case domain.StateDue:
			sum.Due++
		}
	}
	return sum
}

// Immunizations returns the schedule of a family member over every linked record. A member without links has no data: the
// schedule is empty rather than all overdue.
func (s *Service) Immunizations(ctx context.Context, a authctx.Principal, memberID string) (MemberOverview, error) {
	m, err := s.member(ctx, a, memberID)
	if err != nil {
		return MemberOverview{}, err
	}
	if !validDate(m.BirthDate) {
		return MemberOverview{}, domain.ErrBirthDateMissing
	}
	out := MemberOverview{MemberID: m.ID, BirthDate: m.BirthDate}
	if len(m.Links) == 0 {
		out.Overview = Overview{AgeMonths: domain.AgeMonths(m.BirthDate, s.today()), Custom: []domain.Record{}}
		return out, nil
	}
	recs, err := s.records(ctx, a, m, "immunization.view")
	if err != nil {
		return MemberOverview{}, err
	}
	out.Overview = overview(m.BirthDate, s.today(), recs)
	out.Summary = summarize(out.Doses)
	return out, nil
}

// DueItem is a dose that is due or overdue for a member.
type DueItem struct {
	MemberID, MemberName string
	domain.Status
}

// Due lists the due and overdue doses of one member, or of all the caller's members up to 24 months old.
func (s *Service) Due(ctx context.Context, a authctx.Principal, memberID string) ([]DueItem, error) {
	if !patientCaller(a) || s.members == nil {
		return nil, domain.ErrForbidden
	}
	var members []domain.Member
	if memberID != "" {
		m, err := s.member(ctx, a, memberID)
		if err != nil {
			return nil, err
		}
		if !validDate(m.BirthDate) {
			return nil, domain.ErrBirthDateMissing
		}
		members = []domain.Member{m}
	} else {
		all, err := s.members.All(ctx, a.UserID)
		if err != nil {
			return nil, err
		}
		for _, m := range all {
			if validDate(m.BirthDate) && domain.AgeMonths(m.BirthDate, s.today()) <= 24 {
				members = append(members, m)
			}
		}
	}
	out := []DueItem{}
	for _, m := range members {
		if len(m.Links) == 0 {
			continue
		}
		recs, err := s.records(ctx, a, m, "immunization.view")
		if err != nil {
			return nil, err
		}
		for _, d := range domain.ScheduleFor(m.BirthDate, recs, s.today()) {
			if d.State == domain.StateDue || d.State == domain.StateOverdue {
				out = append(out, DueItem{MemberID: m.ID, MemberName: m.Name, Status: d})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].State == domain.StateOverdue && out[j].State != domain.StateOverdue })
	return out, nil
}

// Card renders the immunization card from the non-voided doses. ErrPDFNotReady when none were given. Audited as an export.
func (s *Service) Card(ctx context.Context, a authctx.Principal, memberID string) (pdf.File, error) {
	m, err := s.member(ctx, a, memberID)
	if err != nil {
		return pdf.File{}, err
	}
	recs, err := s.records(ctx, a, m, "immunization.export")
	if err != nil {
		return pdf.File{}, err
	}
	if len(recs) == 0 {
		return pdf.File{}, domain.ErrPDFNotReady
	}
	doc := pdf.New("Kartu imunisasi", "immunization-card-1")
	doc.Footer = "Kartu imunisasi"
	w := doc.NewWriter()
	pdf.Header(w, pdf.Letterhead{Name: "Medikmu"}, "Kartu imunisasi")
	w.Pair("Nama:", m.Name, pdf.Style{Bold: true})
	w.Pair("Tanggal lahir:", m.BirthDate, pdf.Style{})
	w.Rule()
	rows := make([][]string, len(recs))
	for i, r := range recs {
		rows[i] = []string{domain.DoseName(r.Code, r.Custom), r.Date, r.BatchNo, r.Site, r.FacilityName}
	}
	w.Table([]pdf.Col{{Title: "Vaksin", Width: 130}, {Title: "Tanggal", Width: 62}, {Title: "No. batch", Width: 70}, {Title: "Lokasi", Width: 80}, {Title: "Fasilitas", Width: 85}}, rows)
	return pdf.File{Name: pdf.FileName("kartu-imunisasi", m.Name), Data: doc.Bytes()}, nil
}
