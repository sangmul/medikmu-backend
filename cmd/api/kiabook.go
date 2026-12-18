package main

import (
	"context"
	"errors"
	"fmt"

	familydomain "github.com/sangmul/medikmu-backend/internal/family/domain"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	growthdomain "github.com/sangmul/medikmu-backend/internal/growth/domain"
	growthservice "github.com/sangmul/medikmu-backend/internal/growth/service"
	immdomain "github.com/sangmul/medikmu-backend/internal/immunization/domain"
	immservice "github.com/sangmul/medikmu-backend/internal/immunization/service"
	kiadomain "github.com/sangmul/medikmu-backend/internal/kiabook/domain"
	linksservice "github.com/sangmul/medikmu-backend/internal/links/service"
	matdomain "github.com/sangmul/medikmu-backend/internal/maternal/domain"
	matservice "github.com/sangmul/medikmu-backend/internal/maternal/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	privacyservice "github.com/sangmul/medikmu-backend/internal/privacy/service"
)

// kiaMembers is the access rule of the digital Buku KIA: the family member must be the caller's.
type kiaMembers struct {
	links  *linksservice.Service
	family *familyservice.Service
}

var _ kiadomain.Members = kiaMembers{}

func (g kiaMembers) Member(ctx context.Context, userID, memberID string) (kiadomain.Member, error) {
	who := authctx.Principal{UserID: userID}
	m, err := g.family.Get(ctx, who, memberID)
	if errors.Is(err, familydomain.ErrNotFound) {
		return kiadomain.Member{}, kiadomain.ErrFamilyMemberNotFound
	}
	if err != nil {
		return kiadomain.Member{}, err
	}
	views, err := g.links.List(ctx, who, m.ID)
	if err != nil {
		return kiadomain.Member{}, err
	}
	out := kiadomain.Member{ID: m.ID, Name: m.FullName, Sex: m.Sex, BirthDate: m.BirthDate, BPJSNumber: m.BPJSNumber, Links: make([]kiadomain.Link, len(views))}
	for i, v := range views {
		out.Links[i] = kiadomain.Link{PatientID: v.PatientID, FacilityID: v.FacilityID}
	}
	return out, nil
}

// kiaPregnancies reads the active pregnancy through the maternal module, so the same access rule and audit apply.
type kiaPregnancies struct{ mat *matservice.Service }

var _ kiadomain.Pregnancies = kiaPregnancies{}

func (g kiaPregnancies) Active(ctx context.Context, userID, memberID string) (string, bool, error) {
	p, err := g.mat.Antenatal(ctx, authctx.Principal{UserID: userID}, memberID)
	if err != nil || p == nil {
		return "", false, err
	}
	return p.DueDate, true, nil
}

// kiaGrants lists the privacy grants that cover the book (scope kia, and the treating facilities' scope all).
type kiaGrants struct{ privacy *privacyservice.Service }

var _ kiadomain.Grants = kiaGrants{}

func (g kiaGrants) KIAGrants(ctx context.Context, userID, memberID string) ([]kiadomain.Grant, error) {
	gs, err := g.privacy.Grants(ctx, authctx.Principal{UserID: userID}, memberID)
	if err != nil {
		return nil, err
	}
	out := []kiadomain.Grant{}
	for _, x := range gs {
		if x.Scope == "kia" || x.Scope == "all" {
			out = append(out, kiadomain.Grant{ID: x.ID, FacilityID: x.FacilityID, FacilityName: x.FacilityName, Scope: x.Scope, Access: x.Access, Allowed: x.Allowed, Locked: x.Locked, UpdatedAt: x.UpdatedAt})
		}
	}
	return out, nil
}

// kiaBook gathers the book from the maternal, immunization and growth modules. Each of them only reads the member's active
// links, so the book never holds data from an unlinked record.
type kiaBook struct {
	mat    *matservice.Service
	imm    *immservice.Service
	growth *growthservice.Service
}

var _ kiadomain.Book = kiaBook{}

func num(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%g", *v)
}

func (b kiaBook) Mother(ctx context.Context, userID string, m kiadomain.Member) ([]kiadomain.Section, error) {
	who := authctx.Principal{UserID: userID}
	var out []kiadomain.Section
	preg, err := b.mat.Antenatal(ctx, who, m.ID)
	if err != nil {
		return nil, err
	}
	if preg != nil {
		out = append(out, kiadomain.Section{Title: "Pregnancy", Lines: []string{
			fmt.Sprintf("Due date: %s (week %d, trimester %d)", preg.DueDate, preg.Week, preg.Trimester),
			fmt.Sprintf("Gravida %d, para %d. Visits: %d of %d", preg.Gravida, preg.Para, preg.VisitsDone, preg.VisitsTotal),
		}})
		visits, err := b.mat.AntenatalVisits(ctx, who, m.ID, "")
		if err != nil {
			return nil, err
		}
		rows := make([][]string, len(visits))
		for i, v := range visits {
			bp := "-"
			if v.BPSys != nil && v.BPDia != nil {
				bp = fmt.Sprintf("%d/%d", *v.BPSys, *v.BPDia)
			}
			rows[i] = []string{v.Date, fmt.Sprint(v.Weeks), num(v.WeightKg), bp, num(v.Hb), v.FacilityName}
		}
		out = append(out, kiadomain.Section{Title: "Antenatal visits", Cols: []string{"Date", "Week", "Weight (kg)", "BP", "Hb", "Facility"}, Rows: rows})
	}
	pn, err := b.mat.Postnatal(ctx, who, m.ID)
	if err != nil {
		return nil, err
	}
	if len(pn.KF) > 0 {
		rows := make([][]string, len(pn.KF))
		for i, w := range pn.KF {
			rows[i] = []string{w.Code, w.Label, w.Badge}
		}
		out = append(out, kiadomain.Section{Title: "Visits after birth", Cols: []string{"Visit", "When", "Status"}, Rows: rows})
	}
	return out, nil
}

func (b kiaBook) Child(ctx context.Context, userID string, m kiadomain.Member) ([]kiadomain.Section, error) {
	who := authctx.Principal{UserID: userID}
	var out []kiadomain.Section
	imm, err := b.imm.Immunizations(ctx, who, m.ID)
	switch {
	case errors.Is(err, immdomain.ErrBirthDateMissing):
	case err != nil:
		return nil, err
	default:
		var rows [][]string
		for _, d := range imm.Doses {
			if d.Record != nil {
				rows = append(rows, []string{d.Vaccine + ", " + d.Dose, d.Record.Date, d.Record.BatchNo, d.Record.FacilityName})
			}
		}
		for _, c := range imm.Custom {
			rows = append(rows, []string{c.Custom, c.Date, c.BatchNo, c.FacilityName})
		}
		if len(rows) > 0 {
			out = append(out, kiadomain.Section{Title: "Vaccines", Cols: []string{"Vaccine", "Date", "Batch", "Facility"}, Rows: rows})
		}
	}
	ms, err := b.growth.Measurements(ctx, who, m.ID, "", "")
	switch {
	case errors.Is(err, growthdomain.ErrBirthDateMissing):
	case err != nil:
		return nil, err
	default:
		rows := make([][]string, len(ms))
		for i, r := range ms {
			status := "-"
			for _, res := range r.Results {
				if res.Indicator == "wfa" {
					status = res.Category.Label
				}
			}
			rows[i] = []string{r.Date, num(r.WeightKg), num(r.LengthCm), num(r.HeadCm), status}
		}
		if len(rows) > 0 {
			out = append(out, kiadomain.Section{Title: "Growth", Cols: []string{"Date", "Weight (kg)", "Length (cm)", "Head (cm)", "Weight for age"}, Rows: rows})
		}
	}
	return out, nil
}

// LastUpdated is the newest clinic entry among the member's visits, doses and measurements.
func (b kiaBook) LastUpdated(ctx context.Context, userID string, m kiadomain.Member) (*kiadomain.Update, error) {
	who := authctx.Principal{UserID: userID}
	var best *kiadomain.Update
	consider := func(date, by string) {
		if date != "" && (best == nil || date > best.Date) {
			best = &kiadomain.Update{Date: date, By: by}
		}
	}
	if m.Sex == "F" {
		visits, err := b.mat.AntenatalVisits(ctx, who, m.ID, "")
		if err != nil && !errors.Is(err, matdomain.ErrMemberSexNotFemale) {
			return nil, err
		}
		for _, v := range visits {
			consider(v.Date, v.FacilityName)
		}
	}
	imm, err := b.imm.Immunizations(ctx, who, m.ID)
	if err != nil && !errors.Is(err, immdomain.ErrBirthDateMissing) {
		return nil, err
	}
	for _, d := range imm.Doses {
		if d.Record != nil {
			consider(d.Record.Date, d.Record.FacilityName)
		}
	}
	ms, err := b.growth.Measurements(ctx, who, m.ID, "", "")
	if err != nil && !errors.Is(err, growthdomain.ErrBirthDateMissing) {
		return nil, err
	}
	for _, r := range ms {
		consider(r.Date, r.FacilityName)
	}
	return best, nil
}
