package service

import (
	"context"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// GetSettings returns the facility's pharmacy settings (the defaults before the first save).
func (s *Service) GetSettings(ctx context.Context, who authctx.Principal) (domain.Settings, error) {
	if err := allow(who, AD, PH, ST, FI, DR, NU); err != nil {
		return domain.Settings{}, err
	}
	kind, err := s.enabled(ctx, who)
	if err != nil {
		return domain.Settings{}, err
	}
	billing, required, at, found, err := s.store.GetSettings(ctx, who.FacilityID)
	if err != nil {
		return domain.Settings{}, err
	}
	out := domain.Settings{FacilityID: who.FacilityID, Mode: mode(kind), Billing: domain.BillingSeparate}
	if found {
		out.Billing, out.PharmacistRequired, out.UpdatedAt = billing, required, at
	}
	return out, nil
}

func mode(kind string) string {
	if kind == domain.KindPharmacy {
		return domain.ModeStandalone
	}
	return domain.ModeInClinic
}

// SettingsInput is PUT /pharmacy/settings; nil fields keep their value.
type SettingsInput struct {
	Billing            *string
	PharmacistRequired *bool
}

// UpdateSettings changes the settings (admin) and audits it.
func (s *Service) UpdateSettings(ctx context.Context, who authctx.Principal, in SettingsInput) (domain.Settings, error) {
	if err := allow(who, AD); err != nil {
		return domain.Settings{}, err
	}
	kind, err := s.enabled(ctx, who)
	if err != nil {
		return domain.Settings{}, err
	}
	if in.Billing != nil && *in.Billing != domain.BillingSeparate && *in.Billing != domain.BillingCombined {
		return domain.Settings{}, &domain.ValidationError{Fields: map[string]string{"pharmacy_billing": "harus separate atau combined"}}
	}
	cur, err := s.GetSettings(ctx, who)
	if err != nil {
		return domain.Settings{}, err
	}
	if in.Billing != nil {
		cur.Billing = *in.Billing
	}
	if in.PharmacistRequired != nil {
		cur.PharmacistRequired = *in.PharmacistRequired
	}
	if kind == domain.KindPharmacy {
		cur.PharmacistRequired = false // a standalone pharmacy always needs the pharmacist for prescriptions
	}
	at, err := s.store.SaveSettings(ctx, who.FacilityID, who.UserID, cur.Billing, cur.PharmacistRequired)
	if err != nil {
		return domain.Settings{}, err
	}
	cur.UpdatedAt = at
	if err := s.rec(ctx, who, "pharmacy.settings.update", "pharmacy_settings", who.FacilityID, map[string]any{"pharmacy_billing": cur.Billing, "pharmacist_required": cur.PharmacistRequired}); err != nil {
		return domain.Settings{}, err
	}
	return cur, nil
}
