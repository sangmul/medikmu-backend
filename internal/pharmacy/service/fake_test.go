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
	usr  = "00000000-0000-4000-8000-0000000000u1"
)

// fakeStore is an in-memory domain.Store; embedding the interface leaves later features' methods nil (they panic if called).
type fakeStore struct {
	domain.Store
	kinds     map[string]string
	billing   map[string]string
	required  map[string]bool
	suppliers map[string]domain.Supplier // key: facility + "/" + id
	owner     map[string]string
	seq       int
	inUse     map[string]bool
}

func newFake() *fakeStore {
	return &fakeStore{kinds: map[string]string{facA: "clinic", facB: "pharmacy"}, billing: map[string]string{}, required: map[string]bool{},
		suppliers: map[string]domain.Supplier{}, owner: map[string]string{}, inUse: map[string]bool{}}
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
