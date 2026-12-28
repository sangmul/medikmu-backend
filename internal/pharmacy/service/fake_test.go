package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

const (
	facA = "00000000-0000-4000-8000-00000000000a"
	facB = "00000000-0000-4000-8000-00000000000b"
	usr  = "00000000-0000-4000-8000-0000000000a1"
)

// fakeStore is an in-memory domain.Store; embedding the interface leaves later features' methods nil (they panic if called).
type fakeStore struct {
	domain.Store
	kinds             map[string]string
	billing           map[string]string
	required          map[string]bool
	suppliers         map[string]domain.Supplier // key: facility + "/" + id
	owner             map[string]string
	seq               int
	inUse             map[string]bool
	products          map[string]domain.Product
	pOwner            map[string]string
	stock             map[string]int
	roles             map[string]string // user id -> role in facility A
	controlledBatch   map[string]bool
	lastMovementQuery domain.MovementQuery
	received          []domain.ReceiveInput
	sales             map[string]domain.Sale
}

func newFake() *fakeStore {
	return &fakeStore{kinds: map[string]string{facA: "clinic", facB: "pharmacy"}, billing: map[string]string{}, required: map[string]bool{},
		suppliers: map[string]domain.Supplier{}, owner: map[string]string{}, inUse: map[string]bool{}, products: map[string]domain.Product{}, pOwner: map[string]string{}, stock: map[string]int{}, roles: map[string]string{}, controlledBatch: map[string]bool{}}
}

func (f *fakeStore) FacilityKind(_ context.Context, id string) (string, error) {
	return f.kinds[id], nil
}
func (f *fakeStore) GetSettings(_ context.Context, id string) (string, bool, time.Time, bool, error) {
	b, ok := f.billing[id]
	return b, f.required[id], time.Unix(1, 0), ok, nil
}
func (f *fakeStore) SaveSettings(_ context.Context, id, _, b string, r bool) (time.Time, error) {
	f.billing[id], f.required[id] = b, r
	return time.Unix(2, 0), nil
}
func (f *fakeStore) ListSuppliers(_ context.Context, fac string, q domain.SupplierQuery) ([]domain.Supplier, error) {
	var out []domain.Supplier
	for _, s := range f.suppliers {
		if f.owner[s.ID] == fac && strings.Contains(strings.ToLower(s.Name), strings.ToLower(q.Q)) {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if q.Cursor != "" {
		name, _, _ := strings.Cut(q.Cursor, "\x00")
		for len(out) > 0 && strings.ToLower(out[0].Name) <= name {
			out = out[1:]
		}
	}
	if len(out) > q.Limit+1 {
		out = out[:q.Limit+1]
	}
	return out, nil
}
func (f *fakeStore) GetSupplier(_ context.Context, fac, id string) (domain.Supplier, error) {
	if f.owner[id] != fac {
		return domain.Supplier{}, domain.ErrSupplierNotFound
	}
	return f.suppliers[id], nil
}
func (f *fakeStore) CreateSupplier(_ context.Context, fac, _ string, s domain.Supplier) (domain.Supplier, error) {
	for id, o := range f.suppliers {
		if f.owner[id] == fac && strings.EqualFold(o.Name, s.Name) {
			return domain.Supplier{}, domain.ErrSupplierExists
		}
	}
	f.seq++
	s.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", f.seq)
	f.suppliers[s.ID], f.owner[s.ID] = s, fac
	return s, nil
}
func (f *fakeStore) UpdateSupplier(_ context.Context, fac, id string, s domain.Supplier) (domain.Supplier, error) {
	if f.owner[id] != fac {
		return domain.Supplier{}, domain.ErrSupplierNotFound
	}
	s.ID = id
	f.suppliers[id] = s
	return s, nil
}
func (f *fakeStore) DeleteSupplier(_ context.Context, fac, id string) error {
	if f.owner[id] != fac {
		return domain.ErrSupplierNotFound
	}
	if f.inUse[id] {
		return domain.ErrSupplierInUse
	}
	delete(f.suppliers, id)
	return nil
}

func who(fac, role string) authctx.Principal {
	return authctx.Principal{UserID: usr, FacilityID: fac, Role: role}
}

func newSvc() (*Service, *fakeStore, *audit.Memory) {
	f, a := newFake(), &audit.Memory{}
	return New(f, a), f, a
}

func (f *fakeStore) ListProducts(_ context.Context, fac string, q domain.ProductQuery) ([]domain.Product, error) {
	var out []domain.Product
	for _, p := range f.products {
		if f.pOwner[p.ID] == fac && p.Active == q.Active {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if len(out) > q.Limit+1 {
		out = out[:q.Limit+1]
	}
	return out, nil
}
func (f *fakeStore) GetProduct(_ context.Context, fac, id, _ string) (domain.Product, error) {
	if f.pOwner[id] != fac {
		return domain.Product{}, domain.ErrProductNotFound
	}
	return f.products[id], nil
}
func (f *fakeStore) ProductBatches(context.Context, string, string, string) ([]domain.Batch, error) {
	return nil, nil
}
func (f *fakeStore) CreateProduct(_ context.Context, fac, _ string, p domain.Product) (domain.Product, error) {
	for id, o := range f.products {
		if f.pOwner[id] == fac && strings.EqualFold(o.Name, p.Name) && strings.EqualFold(o.Strength, p.Strength) {
			return domain.Product{}, domain.ErrProductExists
		}
	}
	f.seq++
	p.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", f.seq)
	f.products[p.ID], f.pOwner[p.ID] = p, fac
	return p, nil
}
func (f *fakeStore) UpdateProduct(_ context.Context, fac, id, _ string, p domain.Product) (domain.Product, domain.Product, error) {
	prev, ok := f.products[id]
	if !ok || f.pOwner[id] != fac {
		return domain.Product{}, domain.Product{}, domain.ErrProductNotFound
	}
	if prev.Controlled != p.Controlled && f.stock[id] > 0 {
		return domain.Product{}, domain.Product{}, domain.ErrControlledHasStock
	}
	p.ID = id
	f.products[id] = p
	return p, prev, nil
}
func (f *fakeStore) DeleteProduct(_ context.Context, fac, id string) error {
	if f.pOwner[id] != fac {
		return domain.ErrProductNotFound
	}
	if f.stock[id] > 0 {
		return domain.ErrProductInUse
	}
	delete(f.products, id)
	return nil
}

func (f *fakeStore) MemberRole(_ context.Context, _, user string) (string, error) {
	return f.roles[user], nil
}
func (f *fakeStore) Witnesses(_ context.Context, _, except string) ([]domain.Witness, error) {
	var out []domain.Witness
	for id, role := range f.roles {
		if id != except && (role == "pharmacist" || role == "nurse" || role == "doctor") {
			out = append(out, domain.Witness{ID: id, Name: id, Role: role})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
func (f *fakeStore) GetBatch(_ context.Context, fac, id, _ string) (domain.Batch, bool, error) {
	if fac != facA || id != batchID {
		return domain.Batch{}, false, domain.ErrBatchNotFound
	}
	return domain.Batch{ID: id, ProductID: "p1"}, f.controlledBatch[id], nil
}
func (f *fakeStore) Receive(_ context.Context, _, _, _ string, in domain.ReceiveInput) (domain.Batch, domain.Movement, error) {
	f.received = append(f.received, in)
	return domain.Batch{ID: batchID, ProductID: in.ProductID, Qty: in.Qty}, domain.Movement{Type: "receive", Qty: in.Qty}, nil
}
func (f *fakeStore) Adjust(_ context.Context, _, _, id, _ string, counted int, _, _ string) (domain.Batch, domain.Movement, error) {
	return domain.Batch{ID: id, Qty: counted}, domain.Movement{Type: "adjust", Qty: counted - 4}, nil
}
func (f *fakeStore) WriteOff(_ context.Context, _, _, id, _, _, _ string) (domain.Batch, domain.Movement, error) {
	return domain.Batch{ID: id}, domain.Movement{Type: "writeoff", Qty: -4}, nil
}
func (f *fakeStore) Hold(_ context.Context, _, _, id, _, _ string) (domain.Batch, error) {
	return domain.Batch{ID: id}, nil
}
func (f *fakeStore) Release(_ context.Context, _, _, id, _ string) (domain.Batch, error) {
	return domain.Batch{ID: id}, nil
}
func (f *fakeStore) ListBatches(context.Context, string, domain.BatchQuery) ([]domain.Batch, error) {
	return nil, nil
}
func (f *fakeStore) ListMovements(_ context.Context, _ string, q domain.MovementQuery) ([]domain.Movement, error) {
	f.lastMovementQuery = q
	return nil, nil
}
func (f *fakeStore) StockSummary(context.Context, string, string, int) (domain.StockSummary, error) {
	return domain.StockSummary{Products: 1}, nil
}

func (f *fakeStore) StockValuation(context.Context, string, string, int) (domain.StockValuation, error) {
	return domain.StockValuation{}, nil
}
func (f *fakeStore) CountMovements(context.Context, string, time.Time, time.Time) ([]domain.CountMove, error) {
	return nil, nil
}
func (f *fakeStore) ControlledBook(context.Context, string, time.Time, time.Time) (bool, *time.Time, error) {
	return false, nil, nil
}

const batchID = "00000000-0000-4000-8000-0000000000b1"
const witnessUser = "00000000-0000-4000-8000-0000000000f1"

// sales is read by SaleReceipt; set it to a sale to return.
func (f *fakeStore) GetSale(_ context.Context, fac, id string) (domain.Sale, error) {
	if s, ok := f.sales[id]; ok && fac != "" {
		return s, nil
	}
	return domain.Sale{}, domain.ErrSaleNotFound
}
