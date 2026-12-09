package service

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// SearchIcd10 searches the global ICD-10 catalog. It is public reference data: any staff role, no audit row. lang
// ("en" default, or "id") picks the name that is searched; both names are always returned.
func (s *Service) SearchIcd10(ctx context.Context, who authctx.Principal, q, lang string, limit int) ([]domain.Icd10, error) {
	if !who.HasFacility() || !domain.CanSearchCatalog(who.Role) {
		return nil, domain.ErrForbidden
	}
	q = strings.TrimSpace(q)
	fields := map[string]string{}
	switch n := utf8.RuneCountInString(q); {
	case n < domain.MinIcd10Query:
		fields["q"] = fmt.Sprintf("at least %d characters", domain.MinIcd10Query)
	case n > domain.MaxQueryRunes:
		fields["q"] = fmt.Sprintf("at most %d characters", domain.MaxQueryRunes)
	}
	if lang == "" {
		lang = "en"
	}
	if lang != "en" && lang != "id" {
		fields["lang"] = "must be en or id"
	}
	limit, err := pageLimit(limit, domain.DefaultIcd10Limit, domain.MaxIcd10Limit)
	if err != nil {
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxIcd10Limit)
	}
	if len(fields) > 0 {
		return nil, invalid(fields)
	}
	return s.store.SearchIcd10(ctx, q, lang, limit)
}

// GetIcd10 returns one catalog entry (a typed code may omit the dot and use any case), or ErrNotFound.
func (s *Service) GetIcd10(ctx context.Context, who authctx.Principal, code string) (domain.Icd10, error) {
	if !who.HasFacility() || !domain.CanSearchCatalog(who.Role) {
		return domain.Icd10{}, domain.ErrForbidden
	}
	c := domain.NormalizeCode(code)
	if !domain.ValidCode(c) {
		return domain.Icd10{}, domain.ErrNotFound
	}
	return s.store.GetIcd10(ctx, c)
}
