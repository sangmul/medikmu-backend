package service

import (
	"context"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var medicineCodeRe = regexp.MustCompile(`^[A-Z0-9_]{1,40}$`)

// MaxProductLimit is the largest product page.
const MaxProductLimit = 200

// DefaultProductLimit is the default product page.
const DefaultProductLimit = 50

// ProductInput is the body of POST and PUT /pharmacy/products. Active is read on update only (nil keeps the current value).
type ProductInput struct {
	Name, Strength, Group, Unit string
	Price                       int64
	MinStock                    int
	RxOnly, Controlled          bool
	ControlledKind              string
	Emergency                   bool
	SupplierID, MedicineID      string
	Active                      *bool
}

// ProductList is GET /pharmacy/products.
type ProductList struct {
	Q, Group, Status, SupplierID  string
	Active                        *bool // nil means active only
	Controlled, Emergency, RxOnly *bool
	Limit                         int
	Cursor                        string
}

// ProductPage is a page; Next is "" on the last page.
type ProductPage struct {
	Products []domain.Product
	Next     string
}

// ProductDetail is a product with the batches on hand.
type ProductDetail struct {
	domain.Product
	Batches []domain.Batch
}

func (in ProductInput) validate() (domain.Product, error) {
	f := map[string]string{}
	name := strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(name); n < 2 || n > 120 {
		f["name"] = "wajib diisi, 2 sampai 120 karakter"
	}
	strength := strings.TrimSpace(in.Strength)
	if utf8.RuneCountInString(strength) > 80 {
		f["strength"] = "maksimal 80 karakter"
	}
	group := strings.TrimSpace(in.Group)
	if n := utf8.RuneCountInString(group); n < 1 || n > 60 {
		f["group"] = "wajib diisi, maksimal 60 karakter"
	}
	if !domain.Units[in.Unit] {
		f["unit"] = "satuan tidak dikenal"
	}
	if in.Price < 0 {
		f["price"] = "tidak boleh negatif"
	}
	if in.MinStock < 0 {
		f["min_stock"] = "tidak boleh negatif"
	}
	kind := in.ControlledKind
	switch {
	case in.Controlled && kind != domain.KindNarcotic && kind != domain.KindPsychotropic:
		f["controlled_kind"] = "wajib narcotic atau psychotropic untuk obat terkontrol"
	case !in.Controlled && kind != "":
		f["controlled_kind"] = "hanya untuk obat terkontrol"
	}
	if in.SupplierID != "" && !uuidRe.MatchString(in.SupplierID) {
		f["supplier_id"] = "tidak valid"
	}
	if in.MedicineID != "" && !medicineCodeRe.MatchString(in.MedicineID) {
		f["medicine_id"] = "tidak valid"
	}
	if len(f) > 0 {
		return domain.Product{}, &domain.ValidationError{Fields: f}
	}
	p := domain.Product{Name: name, Strength: strength, Group: group, Unit: in.Unit, Price: in.Price, MinStock: in.MinStock,
		RxOnly: in.RxOnly || in.Controlled, Controlled: in.Controlled, ControlledKind: kind, Emergency: in.Emergency,
		SupplierID: in.SupplierID, MedicineID: in.MedicineID, Active: true}
	if in.Active != nil {
		p.Active = *in.Active
	}
	return p, nil
}

var productReaders = []string{AD, PH, ST, FI, DR, NU}

// ListProducts returns a page of the catalogue.
func (s *Service) ListProducts(ctx context.Context, who authctx.Principal, in ProductList) (ProductPage, error) {
	if err := s.access(ctx, who, productReaders...); err != nil {
		return ProductPage{}, err
	}
	f := map[string]string{}
	if in.Limit < 0 || in.Limit > MaxProductLimit {
		f["limit"] = "antara 1 dan 200"
	}
	if in.Status != "" && in.Status != domain.StockOut && in.Status != domain.StockLow && in.Status != domain.StockOK {
		f["stock_status"] = "harus out, low, atau ok"
	}
	if in.SupplierID != "" && !uuidRe.MatchString(in.SupplierID) {
		f["supplier_id"] = "tidak valid"
	}
	if utf8.RuneCountInString(in.Q) > 80 {
		f["q"] = "maksimal 80 karakter"
	}
	cursor := ""
	if in.Cursor != "" {
		if parts, ok := decodeCursor(in.Cursor, 3); ok && uuidRe.MatchString(parts[2]) {
			cursor = strings.Join(parts, "\x00")
		} else {
			f["cursor"] = "tidak valid"
		}
	}
	if len(f) > 0 {
		return ProductPage{}, &domain.ValidationError{Fields: f}
	}
	limit := in.Limit
	if limit == 0 {
		limit = DefaultProductLimit
	}
	active := true
	if in.Active != nil {
		active = *in.Active
	}
	rows, err := s.store.ListProducts(ctx, who.FacilityID, domain.ProductQuery{Q: strings.TrimSpace(in.Q), Group: in.Group, Active: active, Controlled: in.Controlled,
		Emergency: in.Emergency, RxOnly: in.RxOnly, Status: in.Status, SupplierID: in.SupplierID, Limit: limit, Cursor: cursor, Today: s.today()})
	if err != nil {
		return ProductPage{}, err
	}
	page := ProductPage{Products: rows}
	if len(rows) > limit {
		page.Products = rows[:limit]
		last := rows[limit-1]
		page.Next = encodeCursor(strings.ToLower(last.Name), strings.ToLower(last.Strength), last.ID)
	}
	return page, nil
}

// GetProduct returns one product with the batches on hand.
func (s *Service) GetProduct(ctx context.Context, who authctx.Principal, id string) (ProductDetail, error) {
	if err := s.access(ctx, who, productReaders...); err != nil {
		return ProductDetail{}, err
	}
	if !uuidRe.MatchString(id) {
		return ProductDetail{}, domain.ErrProductNotFound
	}
	p, err := s.store.GetProduct(ctx, who.FacilityID, id, s.today())
	if err != nil {
		return ProductDetail{}, err
	}
	batches, err := s.store.ProductBatches(ctx, who.FacilityID, id, s.today())
	if err != nil {
		return ProductDetail{}, err
	}
	return ProductDetail{Product: p, Batches: batches}, nil
}

func (s *Service) checkProductInput(ctx context.Context, who authctx.Principal, in ProductInput) (domain.Product, error) {
	p, err := in.validate()
	if err != nil {
		return domain.Product{}, err
	}
	if p.Controlled && who.Role != PH && who.Role != AD {
		return domain.Product{}, domain.ErrForbidden
	}
	if p.SupplierID != "" {
		if _, err := s.store.GetSupplier(ctx, who.FacilityID, p.SupplierID); err != nil {
			return domain.Product{}, err
		}
	}
	return p, nil
}

// CreateProduct adds a product (admin, pharmacist) and audits it.
func (s *Service) CreateProduct(ctx context.Context, who authctx.Principal, in ProductInput) (domain.Product, error) {
	if err := s.access(ctx, who, AD, PH); err != nil {
		return domain.Product{}, err
	}
	p, err := s.checkProductInput(ctx, who, in)
	if err != nil {
		return domain.Product{}, err
	}
	p.Active = true
	out, err := s.store.CreateProduct(ctx, who.FacilityID, who.UserID, p)
	if err != nil {
		return domain.Product{}, err
	}
	if err := s.rec(ctx, who, "product.create", "product", out.ID, map[string]any{"controlled": out.Controlled}); err != nil {
		return domain.Product{}, err
	}
	return out, nil
}

// UpdateProduct replaces a product (admin, pharmacist); changing `controlled` or `active` is audited with the old and new value.
func (s *Service) UpdateProduct(ctx context.Context, who authctx.Principal, id string, in ProductInput) (domain.Product, error) {
	if err := s.access(ctx, who, AD, PH); err != nil {
		return domain.Product{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Product{}, domain.ErrProductNotFound
	}
	p, err := s.checkProductInput(ctx, who, in)
	if err != nil {
		return domain.Product{}, err
	}
	if in.Active == nil { // keep the current state
		cur, err := s.store.GetProduct(ctx, who.FacilityID, id, s.today())
		if err != nil {
			return domain.Product{}, err
		}
		p.Active = cur.Active
	}
	out, prev, err := s.store.UpdateProduct(ctx, who.FacilityID, id, s.today(), p)
	if err != nil {
		return domain.Product{}, err
	}
	action, meta := "product.update", map[string]any{}
	if prev.Controlled != out.Controlled {
		meta["controlled_from"], meta["controlled_to"] = prev.Controlled, out.Controlled
	}
	if prev.Active != out.Active {
		meta["active_from"], meta["active_to"] = prev.Active, out.Active
		if !out.Active {
			action = "product.deactivate"
		}
	}
	if err := s.rec(ctx, who, action, "product", out.ID, meta); err != nil {
		return domain.Product{}, err
	}
	return out, nil
}

// DeleteProduct removes a product nothing refers to (admin) and audits it.
func (s *Service) DeleteProduct(ctx context.Context, who authctx.Principal, id string) error {
	if err := s.access(ctx, who, AD); err != nil {
		return err
	}
	if !uuidRe.MatchString(id) {
		return domain.ErrProductNotFound
	}
	if err := s.store.DeleteProduct(ctx, who.FacilityID, id); err != nil {
		return err
	}
	return s.rec(ctx, who, "product.delete", "product", id, nil)
}
