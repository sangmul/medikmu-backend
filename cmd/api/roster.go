package main

import (
	"context"
	"time"

	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	rosterdomain "github.com/sangmul/medikmu-backend/internal/roster/domain"
	rosterservice "github.com/sangmul/medikmu-backend/internal/roster/service"
)

// rosterStaff looks up the members of a facility for the duty roster.
type rosterStaff struct{ svc *facilitiesservice.Service }

var _ rosterdomain.Staff = rosterStaff{}

func (s rosterStaff) Member(ctx context.Context, facilityID, userID string) (rosterdomain.Member, bool, error) {
	team, err := s.svc.Team(ctx, authctx.Principal{FacilityID: facilityID, Role: "admin"})
	if err != nil {
		return rosterdomain.Member{}, false, err
	}
	for _, m := range team {
		if m.UserID == userID {
			return rosterdomain.Member{ID: m.UserID, Name: m.FullName, Role: m.Role}, true, nil
		}
	}
	return rosterdomain.Member{}, false, nil
}

// inpatientDuty answers the admission rule "is a doctor on duty" from the roster.
type inpatientDuty struct{ svc *rosterservice.Service }

func (d inpatientDuty) OnDuty(ctx context.Context, facilityID string, at time.Time) (bool, error) {
	return d.svc.OnDutyDoctor(ctx, facilityID, at)
}
