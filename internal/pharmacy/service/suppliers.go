package service

import (
	"context"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var whatsappRe = regexp.MustCompile(`^[1-9][0-9]{7,14}$`)

// Limits of list endpoints.
const (
	DefaultLimit = 20
	MaxLimit     = 100
)

// SupplierInput is the body of POST and PUT /pharmacy/suppliers.
type SupplierInput struct {
	Name          string
	WhatsApp      string
	Contact       string
	CreditLimit   int64
	Verified      bool
	DiscountPct   float64
	DiscountAbove int64
}

// SupplierList is GET /pharmacy/suppliers.
type SupplierList struct {
	Q        string
	Verified *bool
	Limit    int
	Cursor   string
}

// SupplierPage is a page; Next is "" on the last page.
type SupplierPage struct {
	Suppliers []domain.Supplier
	Next      string
}

func (in SupplierInput) validate() (domain.Supplier, error) {
	f := map[string]string{}
	name := strings.TrimSpace(in.Name)
	if name == "" || utf8.RuneCountInString(name) > 120 {
		f["name"] = "wajib diisi, maksimal 120 karakter"
	}
	wa := strings.TrimSpace(in.WhatsApp)
	if wa != "" && !whatsappRe.MatchString(wa) {
		f["whatsapp"] = "hanya angka, format internasional tanpa +"
	}
	contact := strings.TrimSpace(in.Contact)
	if utf8.RuneCountInString(contact) > 120 {
		f["contact"] = "maksimal 120 karakter"
	}
	if in.CreditLimit < 0 {
		f["credit_limit"] = "tidak boleh negatif"
	}
	if in.DiscountPct < 0 || in.DiscountPct > 100 {
		f["discount.pct"] = "antara 0 dan 100"
	}
	if in.DiscountAbove < 0 {
		f["discount.above"] = "tidak boleh negatif"
	}
	if len(f) > 0 {
		return domain.Supplier{}, &domain.ValidationError{Fields: f}
	}
	return domain.Supplier{Name: name, WhatsApp: wa, Contact: contact, CreditLimit: in.CreditLimit, Verified: in.Verified, DiscountPct: in.DiscountPct, DiscountAbove: in.DiscountAbove}, nil
}

// ListSuppliers returns a page of the facility's suppliers.
func (s *Service) ListSuppliers(ctx context.Context, who authctx.Principal, in SupplierList) (SupplierPage, error) {
	if err := s.access(ctx, who, AD, PH, FI, ST); err != nil {
		return SupplierPage{}, err
	}
	f := map[string]string{}
	if in.Limit < 0 || in.Limit > MaxLimit {
		f["limit"] = "antara 1 dan 100"
	}
	q := strings.TrimSpace(in.Q)
	if utf8.RuneCountInString(q) > 80 {
		f["q"] = "maksimal 80 karakter"
	}
	cursor := ""
	if in.Cursor != "" {
		if parts, ok := decodeCursor(in.Cursor, 2); ok && uuidRe.MatchString(parts[1]) {
			cursor = parts[0] + "\x00" + parts[1]
		} else {
			f["cursor"] = "tidak valid"
		}
	}
	if len(f) > 0 {
		return SupplierPage{}, &domain.ValidationError{Fields: f}
	}
	limit := in.Limit
	if limit == 0 {
		limit = DefaultLimit
	}
	rows, err := s.store.ListSuppliers(ctx, who.FacilityID, domain.SupplierQuery{Q: q, Verified: in.Verified, Limit: limit, Cursor: cursor})
	if err != nil {
		return SupplierPage{}, err
	}
	page := SupplierPage{Suppliers: rows}
	if len(rows) > limit {
		page.Suppliers = rows[:limit]
		last := rows[limit-1]
		page.Next = encodeCursor(strings.ToLower(last.Name), last.ID)
	}
	return page, nil
}

// CreateSupplier adds a supplier (admin, pharmacist) and audits it.
func (s *Service) CreateSupplier(ctx context.Context, who authctx.Principal, in SupplierInput) (domain.Supplier, error) {
	if err := s.access(ctx, who, AD, PH); err != nil {
		return domain.Supplier{}, err
	}
	v, err := in.validate()
	if err != nil {
		return domain.Supplier{}, err
	}
	out, err := s.store.CreateSupplier(ctx, who.FacilityID, who.UserID, v)
	if err != nil {
		return domain.Supplier{}, err
	}
	if err := s.rec(ctx, who, "supplier.create", "supplier", out.ID, nil); err != nil {
		return domain.Supplier{}, err
	}
	return out, nil
}

// UpdateSupplier replaces a supplier (admin, pharmacist) and audits it.
func (s *Service) UpdateSupplier(ctx context.Context, who authctx.Principal, id string, in SupplierInput) (domain.Supplier, error) {
	if err := s.access(ctx, who, AD, PH); err != nil {
		return domain.Supplier{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Supplier{}, domain.ErrSupplierNotFound
	}
	v, err := in.validate()
	if err != nil {
		return domain.Supplier{}, err
	}
	out, err := s.store.UpdateSupplier(ctx, who.FacilityID, id, v)
	if err != nil {
		return domain.Supplier{}, err
	}
	if err := s.rec(ctx, who, "supplier.update", "supplier", out.ID, nil); err != nil {
		return domain.Supplier{}, err
	}
	return out, nil
}

// DeleteSupplier removes a supplier nothing refers to (admin) and audits it.
func (s *Service) DeleteSupplier(ctx context.Context, who authctx.Principal, id string) error {
	if err := s.access(ctx, who, AD); err != nil {
		return err
	}
	if !uuidRe.MatchString(id) {
		return domain.ErrSupplierNotFound
	}
	if err := s.store.DeleteSupplier(ctx, who.FacilityID, id); err != nil {
		return err
	}
	return s.rec(ctx, who, "supplier.delete", "supplier", id, nil)
}
