// Package service holds MyTax's use cases: a practitioner's own tax-return worksheet. It never takes a user id from a request: every
// call acts on the caller, and the store filters by that id alone.
package service

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/mytax/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Service is the MyTax service.
type Service struct {
	store domain.Store
	dir   domain.Directory
	books domain.Books
	audit audit.Recorder
	key   []byte
	now   func() time.Time
}

// Option configures a Service.
type Option func(*Service)

// WithKey sets the 32-byte key that seals worksheets. Without it nothing can be saved or read.
func WithKey(key []byte) Option { return func(s *Service) { s.key = key } }

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New returns a Service.
func New(store domain.Store, dir domain.Directory, books domain.Books, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, dir: dir, books: books, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

// The personal date is the Western Indonesian date: a doctor's own return is not tied to one facility's zone.
var wib = time.FixedZone("WIB", 7*3600)

func (s *Service) today() time.Time { return s.now().In(wib) }

// practitioner reports whether the caller practises: a doctor, or the admin of a solo-doctor facility.
func (s *Service) practitioner(ctx context.Context, a authctx.Principal) error {
	if !a.HasFacility() {
		return domain.ErrForbidden
	}
	switch a.Role {
	case domain.RoleDoctor:
		return nil
	case domain.RoleAdmin:
		ms, err := s.dir.Memberships(ctx, a.UserID)
		if err != nil {
			return fmt.Errorf("memberships: %w", err)
		}
		for _, m := range ms {
			if m.FacilityID == a.FacilityID && m.Kind == domain.KindSoloDoctor {
				return nil
			}
		}
	}
	return domain.ErrForbidden
}

func (s *Service) year(y int) (int, error) {
	cur := s.today().Year()
	if y == 0 {
		return cur, nil
	}
	if y < 2000 || y > cur+1 {
		return 0, &domain.ValidationError{Fields: map[string]string{"year": "a year from 2000 to next year"}}
	}
	return y, nil
}

func (s *Service) record(ctx context.Context, a authctx.Principal, action string, meta map[string]any) error {
	return s.audit.Record(ctx, audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, Action: action, Resource: "mytax_return", Metadata: meta})
}

// ---- sealing ----

func (s *Service) gcm() (cipher.AEAD, error) {
	if len(s.key) != 32 {
		return nil, domain.ErrNoEncryptionKey
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return nil, fmt.Errorf("mytax cipher: %w", err)
	}
	return cipher.NewGCM(block)
}

func aad(userID string, year int) []byte { return []byte("mytax|" + userID + "|" + strconv.Itoa(year)) }

func (s *Service) seal(userID string, year int, ws domain.Worksheet) ([]byte, error) {
	g, err := s.gcm()
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(ws)
	if err != nil {
		return nil, fmt.Errorf("mytax marshal: %w", err)
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("mytax nonce: %w", err)
	}
	return g.Seal(nonce, nonce, raw, aad(userID, year)), nil
}

func (s *Service) open(userID string, year int, sealed []byte) (domain.Worksheet, error) {
	g, err := s.gcm()
	if err != nil {
		return domain.Worksheet{}, err
	}
	if len(sealed) < g.NonceSize() {
		return domain.Worksheet{}, fmt.Errorf("mytax: short ciphertext")
	}
	raw, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], aad(userID, year))
	if err != nil {
		return domain.Worksheet{}, fmt.Errorf("mytax open: %w", err)
	}
	var ws domain.Worksheet
	if err := json.Unmarshal(raw, &ws); err != nil {
		return domain.Worksheet{}, fmt.Errorf("mytax unmarshal: %w", err)
	}
	return ws, nil
}

// ---- the worksheet ----

// Empty is the worksheet of someone who has not started: nothing entered, single, the sample rules without a source.
func Empty() domain.Worksheet {
	ws := domain.Worksheet{
		Income: []domain.IncomeItem{}, Assets: []domain.AssetItem{}, Debts: []domain.DebtItem{},
		Family:    domain.Family{Marital: "single", SpouseReturn: "separate", Dependants: []domain.Dependant{}},
		Documents: map[string]string{}, Done: map[string]bool{}, Rules: DefaultRules(),
	}
	return ws
}

// View is a worksheet as read.
type View struct {
	Year         int
	Version      int
	Worksheet    domain.Worksheet
	HandedOverAt *string
	UpdatedAt    *time.Time
}

func (s *Service) load(ctx context.Context, a authctx.Principal, year int) (View, error) {
	rec, ok, err := s.store.Get(ctx, a.UserID, year)
	if err != nil {
		return View{}, err
	}
	v := View{Year: year, Worksheet: Empty()}
	if ok {
		ws, err := s.open(a.UserID, year, rec.Sealed)
		if err != nil {
			return View{}, err
		}
		v.Worksheet, v.Version = ws, rec.Version
		t := rec.UpdatedAt.UTC()
		v.UpdatedAt = &t
		if rec.HandedOverAt != nil {
			d := rec.HandedOverAt.Format(domain.DateLayout)
			v.HandedOverAt = &d
		}
	}
	// The tax ID the doctor keeps with accounting is offered when the worksheet has none; it is not copied into the worksheet.
	if v.Worksheet.Family.TaxID == "" {
		if id, err := s.dir.TaxID(ctx, a.UserID); err == nil {
			v.Worksheet.Family.TaxID = id
		}
	}
	return v, nil
}

// Get returns the caller's worksheet for a year (year 0 is the current one).
func (s *Service) Get(ctx context.Context, a authctx.Principal, year int) (View, error) {
	if err := s.practitioner(ctx, a); err != nil {
		return View{}, err
	}
	y, err := s.year(year)
	if err != nil {
		return View{}, err
	}
	return s.load(ctx, a, y)
}

// Put stores the whole worksheet when version is the one last read (0 for a first save). The audit row says that it changed, never what.
func (s *Service) Put(ctx context.Context, a authctx.Principal, year, version int, ws domain.Worksheet) (View, error) {
	if err := s.practitioner(ctx, a); err != nil {
		return View{}, err
	}
	y, err := s.year(year)
	if err != nil {
		return View{}, err
	}
	if version < 0 {
		return View{}, &domain.ValidationError{Fields: map[string]string{"version": "the version you last read"}}
	}
	clean, verr := Normalize(ws)
	if verr != nil {
		return View{}, verr
	}
	sealed, err := s.seal(a.UserID, y, clean)
	if err != nil {
		return View{}, err
	}
	if _, err := s.store.Save(ctx, a.UserID, y, version, sealed, s.now().UTC()); err != nil {
		return View{}, err
	}
	if err := s.record(ctx, a, "mytax.update", map[string]any{"year": y, "version": version + 1}); err != nil {
		return View{}, err
	}
	return s.load(ctx, a, y)
}

// ---- the figures ----

// Result is the worksheet with the clinic's fees and the tax worked out.
type Result struct {
	Year        int
	Honor       HonorTotals
	Untaxed     Untaxed
	Calculation Calculation
	Review      []Check
	Missing     []MissingDoc
	Verified    map[string]bool
	Worksheet   domain.Worksheet
}

func (s *Service) honor(ctx context.Context, a authctx.Principal, year int) (HonorTotals, error) {
	today := s.today()
	last, to := 12, fmt.Sprintf("%04d-12-31", year)
	if year == today.Year() {
		last, to = int(today.Month()), today.Format(domain.DateLayout)
	}
	ms, err := s.dir.Memberships(ctx, a.UserID)
	if err != nil {
		return HonorTotals{}, fmt.Errorf("memberships: %w", err)
	}
	out := HonorTotals{To: to}
	seen := map[string]bool{}
	var firstRate int
	var haveRate bool
	var fee, held int64
	for _, m := range ms {
		if seen[m.FacilityID] || !(m.Role == domain.RoleDoctor || (m.Role == domain.RoleAdmin && m.Kind == domain.KindSoloDoctor)) {
			continue
		}
		seen[m.FacilityID] = true
		h, err := s.books.Honor(ctx, m.FacilityID, a.UserID, year, last)
		if err != nil {
			return HonorTotals{}, err
		}
		fee += h.Fee
		held += h.Held
		if !haveRate {
			firstRate, haveRate = h.RateBP, true
		}
	}
	out.Fee, out.Held = fee, held
	bp := int64(firstRate)
	if fee > 0 {
		bp = (held*10000 + fee/2) / fee // the effective rate across facilities
	}
	out.Rate = float64(bp) / 100
	return out, nil
}

// Calculation returns the figures for the caller's stored worksheet: the clinic's fees are added from the books here, so they cannot be
// forged by the client.
func (s *Service) Calculation(ctx context.Context, a authctx.Principal, year int) (Result, error) {
	if err := s.practitioner(ctx, a); err != nil {
		return Result{}, err
	}
	y, err := s.year(year)
	if err != nil {
		return Result{}, err
	}
	v, err := s.load(ctx, a, y)
	if err != nil {
		return Result{}, err
	}
	return s.result(ctx, a, v)
}

func (s *Service) result(ctx context.Context, a authctx.Principal, v View) (Result, error) {
	h, err := s.honor(ctx, a, v.Year)
	if err != nil {
		return Result{}, err
	}
	ws := v.Worksheet
	income := h.Fee
	for _, i := range ws.Income {
		if i.Counted {
			income += i.Amount
		}
	}
	calc := Calculate(income, ws, h.Held)
	return Result{Year: v.Year, Honor: h, Untaxed: UntaxedFor(ws.Family, ws.Rules), Calculation: calc, Review: ReviewChecks(ws, h, calc, v.Year),
		Missing: MissingDocs(ws), Verified: Verified(ws.Rules), Worksheet: ws}, nil
}

// Handover marks the worksheet as handed to the accountant. Nothing is sent by the server: the doctor sends the files themself.
// The method "worksheet" only records that the doctor took the worksheet; it leaves the date alone.
func (s *Service) Handover(ctx context.Context, a authctx.Principal, year int, method string) (*string, error) {
	if err := s.practitioner(ctx, a); err != nil {
		return nil, err
	}
	y, err := s.year(year)
	if err != nil {
		return nil, err
	}
	if method != "accountant" && method != "worksheet" {
		return nil, &domain.ValidationError{Fields: map[string]string{"method": "accountant or worksheet"}}
	}
	rec, ok, err := s.store.Get(ctx, a.UserID, y)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, domain.ErrNotFound
	}
	var at *string
	if rec.HandedOverAt != nil {
		d := rec.HandedOverAt.Format(domain.DateLayout)
		at = &d
	}
	if method == "accountant" {
		on := s.today()
		if err := s.store.Handover(ctx, a.UserID, y, time.Date(on.Year(), on.Month(), on.Day(), 0, 0, 0, 0, time.UTC)); err != nil {
			return nil, err
		}
		d := on.Format(domain.DateLayout)
		at = &d
	}
	if err := s.record(ctx, a, "mytax.handover", map[string]any{"year": y, "method": method}); err != nil {
		return nil, err
	}
	return at, nil
}
