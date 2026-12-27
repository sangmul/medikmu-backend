package service

import (
	"context"
	"time"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

// The methods below are the pharmacy's inventory interface for accounting (internal/accounting/domain.Inventory, adapted in cmd/api).
// They carry no principal: accounting has already authorized the caller, and the facility id comes from that principal.

// BooksStockValue values the facility's live stock at cost; a facility without stock gets zeros.
func (s *Service) BooksStockValue(ctx context.Context, facilityID string, asOf time.Time) (domain.StockValuation, error) {
	return s.store.StockValuation(ctx, facilityID, asOf.In(s.zone).Format("2006-01-02"), domain.ExpiryWarnDays)
}

// CountMovements lists the stock count differences and write-offs dated in [from, to).
func (s *Service) CountMovements(ctx context.Context, facilityID string, from, to time.Time) ([]domain.CountMove, error) {
	return s.store.CountMovements(ctx, facilityID, from, to)
}

// ControlledBook reports whether the facility keeps controlled drugs and when its latest witnessed count in [from, to) was made.
func (s *Service) ControlledBook(ctx context.Context, facilityID string, from, to time.Time) (bool, *time.Time, error) {
	return s.store.ControlledBook(ctx, facilityID, from, to)
}
