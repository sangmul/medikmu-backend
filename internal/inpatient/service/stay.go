package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// The methods below are for other modules of the monolith (radiology, emergency). They do no role check and write no audit row: the
// calling module has checked its own roles and audits its own action. Every one filters by the facility.

// Stay reads an admission of the facility.
func (s *Service) Stay(ctx context.Context, facilityID, id string) (domain.Admission, error) {
	if s.adm == nil {
		return domain.Admission{}, errors.New("admissions are not configured")
	}
	if !validID(id) {
		return domain.Admission{}, domain.ErrAdmissionNotFound
	}
	return s.adm.Get(ctx, facilityID, id)
}

// ChargeStay adds one line to the bill of an admission. A line with the same source is added once. A paid bill answers ErrBillClosed.
func (s *Service) ChargeStay(ctx context.Context, a authctx.Principal, id string, line domain.ChargeLine) error {
	if s.billing == nil {
		return errors.New("billing is not configured")
	}
	adm, err := s.Stay(ctx, a.FacilityID, id)
	if err != nil {
		return err
	}
	if line.Ref == "" {
		line.Ref = adm.Number
	}
	if line.Date == "" {
		line.Date = s.today()
	}
	if _, _, err := s.billing.Charge(ctx, actorOf(a), adm, []domain.ChargeLine{line}); err != nil {
		return fmt.Errorf("charge stay: %w", err)
	}
	return nil
}

// NoteStay adds a line to the stay's timeline.
func (s *Service) NoteStay(ctx context.Context, facilityID, id, by, text string) error {
	if s.adm == nil {
		return errors.New("admissions are not configured")
	}
	_, err := s.adm.AddNote(ctx, facilityID, id, by, text, s.now())
	return err
}
