// Package service implements the privacy use cases (#29). The patient endpoints need an account without an active
// facility that owns the family member; redeeming a code needs a facility role.
package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/privacy/domain"
)

var (
	uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// wib is the zone date filters of the access log are read in: the patient app is used in Indonesia.
var wib = time.FixedZone("WIB", 7*3600)

const treatingPrefix = "treating-"

var codePrefixes = map[string]string{domain.ScopeKIA: "KIA", domain.ScopeRecords: "REC", domain.ScopeAll: "ALL"}

// Service holds the privacy use cases.
type Service struct {
	store   domain.Store
	members domain.Members
	audit   audit.Recorder
	now     func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds a Service.
func New(st domain.Store, members domain.Members, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: st, members: members, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

func patientCaller(who authctx.Principal) bool { return who.UserID != "" && !who.HasFacility() }

func staffCaller(who authctx.Principal) bool {
	if !who.HasFacility() {
		return false
	}
	switch who.Role {
	case "admin", "doctor", "nurse", "staff":
		return true
	}
	return false
}

// LogQuery is GET /me/access-log.
type LogQuery struct {
	FamilyMemberID string
	From, To       string // YYYY-MM-DD, read in Asia/Jakarta
	Limit          int
	Cursor         string
}

// AccessLog lists who accessed the caller's family members' records, newest first. Errors: ErrForbidden,
// ErrFamilyMemberNotFound, *ValidationError.
func (s *Service) AccessLog(ctx context.Context, who authctx.Principal, q LogQuery) (domain.LogPage, error) {
	if !patientCaller(who) {
		return domain.LogPage{}, domain.ErrForbidden
	}
	fields := map[string]string{}
	limit := q.Limit
	if limit == 0 {
		limit = domain.DefaultLogSize
	}
	if limit < 1 || limit > domain.MaxLogLimit {
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxLogLimit)
	}
	day := func(name, v string, plus int) *time.Time {
		if v == "" {
			return nil
		}
		t, err := time.ParseInLocation(time.DateOnly, v, wib)
		if err != nil || !dateRe.MatchString(v) {
			fields[name] = "must be a date (YYYY-MM-DD)"
			return nil
		}
		t = t.AddDate(0, 0, plus)
		return &t
	}
	from, to := day("from", q.From, 0), day("to", q.To, 1) // `to` is inclusive of its day
	if from != nil && to != nil && !to.After(*from) {
		fields["to"] = "must not be before from"
	}
	cursor, ok := decodeCursor(q.Cursor)
	if !ok {
		fields["cursor"] = "invalid"
	}
	if q.FamilyMemberID != "" && !uuidRe.MatchString(q.FamilyMemberID) {
		return domain.LogPage{}, domain.ErrFamilyMemberNotFound
	}
	if len(fields) > 0 {
		return domain.LogPage{}, &domain.ValidationError{Fields: fields}
	}
	memberIDs := []string{q.FamilyMemberID}
	if q.FamilyMemberID == "" {
		var err error
		if memberIDs, err = s.members.MemberIDsOf(ctx, who.UserID); err != nil {
			return domain.LogPage{}, err
		}
	}
	patients := map[string]string{}
	for _, m := range memberIDs {
		ids, err := s.members.PatientIDs(ctx, who.UserID, m) // also the ownership check
		if err != nil {
			return domain.LogPage{}, err
		}
		for _, id := range ids {
			patients[id] = m
		}
	}
	return s.store.AccessLog(ctx, domain.LogFilter{PatientMembers: patients, MemberIDs: memberIDs, ExcludeActorID: who.UserID,
		From: from, To: to, Limit: limit, Cursor: cursor})
}

// Grants lists who may open the member's record: the treating facilities (always allowed, locked) and the other
// facilities the patient granted through a code.
func (s *Service) Grants(ctx context.Context, who authctx.Principal, memberID string) ([]domain.Grant, error) {
	if !patientCaller(who) {
		return nil, domain.ErrForbidden
	}
	if !uuidRe.MatchString(memberID) {
		return nil, domain.ErrFamilyMemberNotFound
	}
	links, err := s.members.Links(ctx, who.UserID, memberID)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Grant, 0, len(links))
	for _, l := range links {
		out = append(out, domain.Grant{ID: treatingPrefix + l.FacilityID, FacilityID: l.FacilityID, FacilityName: l.FacilityName, Scope: domain.ScopeAll,
			Access: domain.AccessTreating, Allowed: true, Locked: true, UpdatedAt: l.LinkedAt})
	}
	stored, err := s.store.Grants(ctx, memberID)
	if err != nil {
		return nil, err
	}
	return append(out, stored...), nil
}

// SetGrant allows or blocks a facility. The treating facility's own access cannot be turned off here, only by
// unlinking (ErrGrantLocked). Errors: ErrForbidden, ErrGrantNotFound, ErrGrantLocked.
func (s *Service) SetGrant(ctx context.Context, who authctx.Principal, grantID string, allowed bool) (domain.Grant, error) {
	if !patientCaller(who) {
		return domain.Grant{}, domain.ErrForbidden
	}
	if facility, ok := strings.CutPrefix(grantID, treatingPrefix); ok {
		if uuidRe.MatchString(facility) {
			if linked, err := s.store.HasLinkAt(ctx, who.UserID, facility); err != nil {
				return domain.Grant{}, err
			} else if linked {
				return domain.Grant{}, domain.ErrGrantLocked
			}
		}
		return domain.Grant{}, domain.ErrGrantNotFound
	}
	if !uuidRe.MatchString(grantID) {
		return domain.Grant{}, domain.ErrGrantNotFound
	}
	g, memberID, err := s.store.UpdateGrant(ctx, who.UserID, grantID, allowed, s.now())
	if err != nil {
		return domain.Grant{}, err
	}
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: g.FacilityID, ActorID: who.UserID, ActorRole: "patient", Action: "sharing_grant.update",
		Resource: "sharing_grant", ResourceID: g.ID, Metadata: map[string]any{"family_member_id": memberID, "scope": g.Scope, "allowed": allowed}}); err != nil {
		return domain.Grant{}, fmt.Errorf("audit: %w", err)
	}
	return g, nil
}

// Code is a freshly created sharing code. It is shown once; only its hash is stored.
type Code struct {
	Code      string
	Scope     string
	ExpiresAt time.Time
}

// CreateCode creates the short-lived code behind "Show my book". A new code retires the member's older ones of the scope.
func (s *Service) CreateCode(ctx context.Context, who authctx.Principal, memberID, scope string) (Code, error) {
	if !patientCaller(who) {
		return Code{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(memberID) {
		return Code{}, domain.ErrFamilyMemberNotFound
	}
	if err := s.members.Owns(ctx, who.UserID, memberID); err != nil {
		return Code{}, err
	}
	prefix, ok := codePrefixes[scope]
	if !ok {
		return Code{}, &domain.ValidationError{Fields: map[string]string{"scope": "must be kia, records or all"}}
	}
	now := s.now()
	exp := now.Add(domain.CodeTTL)
	for attempt := 0; attempt < 5; attempt++ {
		n, err := rand.Int(rand.Reader, big.NewInt(100_000_000))
		if err != nil {
			return Code{}, fmt.Errorf("random code: %w", err)
		}
		digits := fmt.Sprintf("%08d", n.Int64())
		err = s.store.CreateCode(ctx, memberID, who.UserID, scope, hashOf(prefix+digits), exp, now)
		if errors.Is(err, domain.ErrDuplicateCode) {
			continue
		}
		if err != nil {
			return Code{}, err
		}
		if err := s.audit.Record(ctx, audit.Entry{ActorID: who.UserID, ActorRole: "patient", Action: "sharing_code.create", Resource: "family_member",
			ResourceID: memberID, Metadata: map[string]any{"scope": scope}}); err != nil {
			return Code{}, fmt.Errorf("audit: %w", err)
		}
		return Code{Code: prefix + "-" + digits[:4] + "-" + digits[4:], Scope: scope, ExpiresAt: exp}, nil
	}
	return Code{}, errors.New("could not draw an unused sharing code")
}

func hashOf(normalized string) []byte { h := sha256.Sum256([]byte(normalized)); return h[:] }

func normalize(c string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(c)))
}

// Redemption is what the redeeming facility gets: the person's name, birth date and sex, never an id.
type Redemption struct {
	FullName  string
	BirthDate time.Time
	Sex       string
	Scope     string
	Access    string
}

// Redeem consumes a code for the caller's facility: single use, 10 minutes, the same ErrCodeInvalid for a wrong,
// expired or used code. The facility gets an allowed grant the patient can turn off. Audited as `sharing_code.redeem`.
func (s *Service) Redeem(ctx context.Context, who authctx.Principal, code string) (Redemption, error) {
	if !staffCaller(who) {
		return Redemption{}, domain.ErrForbidden
	}
	c := normalize(code)
	valid := false
	for _, p := range codePrefixes {
		if len(c) == len(p)+8 && strings.HasPrefix(c, p) {
			valid = true
		}
	}
	if !valid {
		return Redemption{}, domain.ErrCodeInvalid
	}
	r, err := s.store.Redeem(ctx, hashOf(c), who.FacilityID, who.UserID, s.now())
	if err != nil {
		return Redemption{}, err
	}
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role, Action: "sharing_code.redeem",
		Resource: "family_member", ResourceID: r.MemberID, Metadata: map[string]any{"scope": r.Scope, "grant_id": r.GrantID}}); err != nil {
		return Redemption{}, fmt.Errorf("audit: %w", err)
	}
	return Redemption{FullName: r.FullName, BirthDate: r.BirthDate, Sex: r.Sex, Scope: r.Scope, Access: domain.AccessRead}, nil
}

// Allowed is the enforcement point other modules call before a facility reads a member's data: the treating facility
// always may; any other needs an allowed grant of the scope. A denied read is the caller's 404.
func (s *Service) Allowed(ctx context.Context, facilityID, memberID, scope string) (bool, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(memberID) {
		return false, nil
	}
	return s.store.Allowed(ctx, facilityID, memberID, scope, s.now())
}

// --- cursor ---

func encodeCursor(c *domain.LogCursor) string {
	if c == nil {
		return ""
	}
	return fmt.Sprintf("%d.%d", c.At.UnixMicro(), c.ID)
}

// EncodeCursor is the opaque cursor of the next page ("" on the last page).
func EncodeCursor(c *domain.LogCursor) string {
	return encodeBase64(encodeCursor(c))
}

func decodeCursor(s string) (*domain.LogCursor, bool) {
	if s == "" {
		return nil, true
	}
	raw, ok := decodeBase64(s)
	if !ok {
		return nil, false
	}
	var us, id int64
	if n, err := fmt.Sscanf(raw, "%d.%d", &us, &id); err != nil || n != 2 || id < 0 {
		return nil, false
	}
	return &domain.LogCursor{At: time.UnixMicro(us).UTC(), ID: id}, true
}
