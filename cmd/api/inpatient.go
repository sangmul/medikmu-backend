package main

import (
	"context"

	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	inpatientdomain "github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// inpatientFacilities is the inpatient module's port to facilities: what kind the caller's facility is.
type inpatientFacilities struct{ svc *facilitiesservice.Service }

var _ inpatientdomain.Facilities = inpatientFacilities{}

func (f inpatientFacilities) Kind(ctx context.Context, facilityID string) (string, error) {
	fac, err := f.svc.Current(ctx, authctx.Principal{FacilityID: facilityID, Role: "admin"})
	if err != nil {
		return "", err
	}
	return fac.Kind, nil
}
