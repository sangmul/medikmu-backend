package main

import (
	"context"

	accountingservice "github.com/sangmul/medikmu-backend/internal/accounting/service"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	mytaxdomain "github.com/sangmul/medikmu-backend/internal/mytax/domain"
	mytaxhttp "github.com/sangmul/medikmu-backend/internal/mytax/http"
	mytaxservice "github.com/sangmul/medikmu-backend/internal/mytax/service"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// mytaxDirectory tells MyTax who the caller is (through the auth service) and hands it the tax ID the caller keeps with accounting.
type mytaxDirectory struct {
	auth       *authservice.Service
	accounting *accountingservice.Service
}

var _ mytaxdomain.Directory = mytaxDirectory{}

func (d mytaxDirectory) Memberships(ctx context.Context, userID string) ([]mytaxdomain.Membership, error) {
	me, err := d.auth.Me(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]mytaxdomain.Membership, 0, len(me.Memberships))
	for _, m := range me.Memberships {
		out = append(out, mytaxdomain.Membership{FacilityID: m.FacilityID, Role: m.Role, Kind: m.FacilityKind})
	}
	return out, nil
}

func (d mytaxDirectory) Name(ctx context.Context, userID string) (string, error) {
	me, err := d.auth.Me(ctx, userID)
	if err != nil {
		return "", err
	}
	return me.User.FullName, nil
}

func (d mytaxDirectory) TaxID(ctx context.Context, userID string) (string, error) {
	return d.accounting.OwnTaxID(ctx, userID)
}

// mytaxBooks reads the practitioner's fees from a facility's books through the accounting service.
type mytaxBooks struct{ accounting *accountingservice.Service }

var _ mytaxdomain.Books = mytaxBooks{}

func (b mytaxBooks) Honor(ctx context.Context, facilityID, userID string, year, throughMonth int) (mytaxdomain.Honor, error) {
	h, err := b.accounting.HonorFor(ctx, facilityID, userID, year, throughMonth)
	return mytaxdomain.Honor{Fee: h.Fee, Held: h.Held, RateBP: h.RateBP}, err
}

func mytaxMount(svc *mytaxservice.Service, verify httpx.TokenVerifier) httpx.Mount {
	return mytaxhttp.New(svc, verify).Mount
}
