// Package service implements the pharmacy use cases. Authorization (role and facility) is checked here, not only in the handler.
package service

import (
	"context"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
	"time"

	authdomain "github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Role shorthands from the pharmacy issues.
const (
	AD = authdomain.RoleAdmin
	PH = authdomain.RolePharmacist
	ST = authdomain.RoleStaff
	FI = authdomain.RoleFinance
	DR = authdomain.RoleDoctor
	NU = authdomain.RoleNurse
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Service holds the use cases.
type Service struct {
	store    domain.Store
	audit    audit.Recorder
	now      func() time.Time
	zone     *time.Location
	desk     domain.RxDesk
	billing  domain.VisitBilling
	identity domain.Identity
	// onInvoicePaid is the hook accounting uses to post a supplier payment.
	onInvoicePaid func(ctx context.Context, who authctx.Principal, inv domain.Invoice, method, reference string)
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithInvoicePaid sets the hook called after a supplier invoice is paid (accounting posts the payment there).
func WithInvoicePaid(fn func(ctx context.Context, who authctx.Principal, inv domain.Invoice, method, reference string)) Option {
	return func(s *Service) { s.onInvoicePaid = fn }
}

// New builds a Service.
func New(store domain.Store, rec audit.Recorder, opts ...Option) *Service {
	zone, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		zone = time.FixedZone("WIB", 7*3600)
	}
	s := &Service{store: store, audit: rec, now: time.Now, zone: zone}
	for _, o := range opts {
		o(s)
	}
	return s
}

// allow checks the caller has a facility and one of the roles.
func allow(who authctx.Principal, roles ...string) error {
	if !who.HasFacility() {
		return domain.ErrForbidden
	}
	for _, r := range roles {
		if who.Role == r {
			return nil
		}
	}
	return domain.ErrForbidden
}

// enabled reports the facility has a pharmacy (a solo doctor has none) and returns its kind.
func (s *Service) enabled(ctx context.Context, who authctx.Principal) (string, error) {
	kind, err := s.store.FacilityKind(ctx, who.FacilityID)
	if err != nil {
		return "", err
	}
	if kind == "" || kind == domain.KindSoloDoctor {
		return "", domain.ErrNotEnabled
	}
	return kind, nil
}

// access is allow plus enabled.
func (s *Service) access(ctx context.Context, who authctx.Principal, roles ...string) error {
	if err := allow(who, roles...); err != nil {
		return err
	}
	_, err := s.enabled(ctx, who)
	return err
}

func (s *Service) rec(ctx context.Context, who authctx.Principal, action, resource, id string, meta map[string]any) error {
	e := audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role, Action: action, Resource: resource, ResourceID: id, Metadata: meta}
	if err := s.audit.Record(ctx, e); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func encodeCursor(parts ...string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strings.Join(parts, "\x00")))
}

// decodeCursor returns the parts, or ok=false when the cursor is not one this service made.
func decodeCursor(c string, n int) ([]string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return nil, false
	}
	parts := strings.Split(string(raw), "\x00")
	return parts, len(parts) == n
}

// RequirePharmacist is the shared rule of the dispensing issues: with `pharmacist_required` on, only a pharmacist may hand over medicines.
func (s *Service) RequirePharmacist(ctx context.Context, who authctx.Principal) error {
	_, required, _, found, err := s.store.GetSettings(ctx, who.FacilityID)
	if err != nil {
		return err
	}
	if found && required && who.Role != PH {
		return domain.ErrPharmacistRequired
	}
	return nil
}

// today is the facility's calendar date (Asia/Jakarta), what "expired" is measured against.
func (s *Service) today() string { return s.now().In(s.zone).Format("2006-01-02") }
