package main

import (
	"context"
	"errors"

	familydomain "github.com/sangmul/medikmu-backend/internal/family/domain"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	growthdomain "github.com/sangmul/medikmu-backend/internal/growth/domain"
	immdomain "github.com/sangmul/medikmu-backend/internal/immunization/domain"
	linksservice "github.com/sangmul/medikmu-backend/internal/links/service"
	matdomain "github.com/sangmul/medikmu-backend/internal/maternal/domain"
	patientsdomain "github.com/sangmul/medikmu-backend/internal/patients/domain"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// growthPatients answers the growth module's Patients port from the patients service (no audit: growth audits its own reads).
type growthPatients struct{ svc *patientsservice.Service }

var _ growthdomain.Patients = growthPatients{}

func (g growthPatients) Subject(ctx context.Context, facilityID, patientID string) (growthdomain.Subject, error) {
	p, err := g.svc.Profile(ctx, facilityID, patientID)
	if errors.Is(err, patientsdomain.ErrNotFound) {
		return growthdomain.Subject{}, growthdomain.ErrPatientNotFound
	}
	if err != nil {
		return growthdomain.Subject{}, err
	}
	sub := growthdomain.Subject{ID: p.ID, Sex: p.Sex}
	if !p.BirthDate.IsZero() {
		sub.BirthDate = p.BirthDate.Format("2006-01-02")
	}
	return sub, nil
}

// growthMembers is the access rule for the patient app: a family member of the caller and their active links.
type growthMembers struct {
	links  *linksservice.Service
	family *familyservice.Service
}

var _ growthdomain.Members = growthMembers{}

func (g growthMembers) Member(ctx context.Context, userID, memberID string) (growthdomain.Member, error) {
	who := authctx.Principal{UserID: userID}
	m, err := g.family.Get(ctx, who, memberID)
	if errors.Is(err, familydomain.ErrNotFound) {
		return growthdomain.Member{}, growthdomain.ErrFamilyMemberNotFound
	}
	if err != nil {
		return growthdomain.Member{}, err
	}
	views, err := g.links.List(ctx, who, m.ID)
	if err != nil {
		return growthdomain.Member{}, err
	}
	out := growthdomain.Member{ID: m.ID, Sex: m.Sex, Links: make([]growthdomain.Link, len(views))}
	if !m.BirthDate.IsZero() {
		out.BirthDate = m.BirthDate.Format("2006-01-02")
	}
	for i, v := range views {
		out.Links[i] = growthdomain.Link{PatientID: v.PatientID, FacilityID: v.FacilityID, FacilityName: v.FacilityName}
	}
	return out, nil
}

// immunizationPatients answers the immunization module's Patients port from the patients service.
type immunizationPatients struct{ svc *patientsservice.Service }

var _ immdomain.Patients = immunizationPatients{}

func (g immunizationPatients) Subject(ctx context.Context, facilityID, patientID string) (immdomain.Subject, error) {
	p, err := g.svc.Profile(ctx, facilityID, patientID)
	if errors.Is(err, patientsdomain.ErrNotFound) {
		return immdomain.Subject{}, immdomain.ErrPatientNotFound
	}
	if err != nil {
		return immdomain.Subject{}, err
	}
	return immdomain.Subject{ID: p.ID, Name: p.FullName, BirthDate: p.BirthDate.Format("2006-01-02")}, nil
}

// immunizationMembers is the access rule for the patient app.
type immunizationMembers struct {
	links  *linksservice.Service
	family *familyservice.Service
}

var _ immdomain.Members = immunizationMembers{}

func (g immunizationMembers) build(ctx context.Context, who authctx.Principal, m familydomain.Member) (immdomain.Member, error) {
	views, err := g.links.List(ctx, who, m.ID)
	if err != nil {
		return immdomain.Member{}, err
	}
	out := immdomain.Member{ID: m.ID, Name: m.FullName, Links: make([]immdomain.Link, len(views))}
	if !m.BirthDate.IsZero() {
		out.BirthDate = m.BirthDate.Format("2006-01-02")
	}
	for i, v := range views {
		out.Links[i] = immdomain.Link{PatientID: v.PatientID, FacilityID: v.FacilityID, FacilityName: v.FacilityName}
	}
	return out, nil
}

func (g immunizationMembers) Member(ctx context.Context, userID, memberID string) (immdomain.Member, error) {
	who := authctx.Principal{UserID: userID}
	m, err := g.family.Get(ctx, who, memberID)
	if errors.Is(err, familydomain.ErrNotFound) {
		return immdomain.Member{}, immdomain.ErrFamilyMemberNotFound
	}
	if err != nil {
		return immdomain.Member{}, err
	}
	return g.build(ctx, who, m)
}

func (g immunizationMembers) All(ctx context.Context, userID string) ([]immdomain.Member, error) {
	who := authctx.Principal{UserID: userID}
	ms, err := g.family.List(ctx, who)
	if err != nil {
		return nil, err
	}
	out := make([]immdomain.Member, 0, len(ms))
	for _, m := range ms {
		im, err := g.build(ctx, who, m)
		if err != nil {
			return nil, err
		}
		out = append(out, im)
	}
	return out, nil
}

// maternalPatients answers the maternal module's Patients port from the patients service.
type maternalPatients struct{ svc *patientsservice.Service }

var _ matdomain.Patients = maternalPatients{}

func (g maternalPatients) Subject(ctx context.Context, facilityID, patientID string) (matdomain.Subject, error) {
	p, err := g.svc.Profile(ctx, facilityID, patientID)
	if errors.Is(err, patientsdomain.ErrNotFound) {
		return matdomain.Subject{}, matdomain.ErrPatientNotFound
	}
	if err != nil {
		return matdomain.Subject{}, err
	}
	return matdomain.Subject{ID: p.ID, Name: p.FullName}, nil
}

// maternalMembers is the access rule for the patient app.
type maternalMembers struct {
	links  *linksservice.Service
	family *familyservice.Service
}

var _ matdomain.Members = maternalMembers{}

func (g maternalMembers) Member(ctx context.Context, userID, memberID string) (matdomain.Member, error) {
	who := authctx.Principal{UserID: userID}
	m, err := g.family.Get(ctx, who, memberID)
	if errors.Is(err, familydomain.ErrNotFound) {
		return matdomain.Member{}, matdomain.ErrFamilyMemberNotFound
	}
	if err != nil {
		return matdomain.Member{}, err
	}
	views, err := g.links.List(ctx, who, m.ID)
	if err != nil {
		return matdomain.Member{}, err
	}
	out := matdomain.Member{ID: m.ID, Name: m.FullName, Sex: m.Sex, Links: make([]matdomain.Link, len(views))}
	for i, v := range views {
		out.Links[i] = matdomain.Link{PatientID: v.PatientID, FacilityID: v.FacilityID, FacilityName: v.FacilityName}
	}
	return out, nil
}
