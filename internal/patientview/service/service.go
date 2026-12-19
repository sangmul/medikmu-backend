// Package service implements the patient app's read-only views (#30). Every method needs a patient context (an account
// without an active facility); the family member must belong to the caller, and each facility is read only through the
// link that points at it. A read is audited per facility before the data is returned: no audit, no data.
package service

import (
	"context"
	"encoding/base64"
	"fmt"
	"hash/fnv"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/patientview/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var (
	uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// Service holds the patient views.
type Service struct {
	members  domain.Members
	chart    domain.Chart
	labs     domain.Labs
	views    domain.Views
	rx       domain.Prescriptions
	meds     domain.Meds
	invoices domain.Invoices
	audit    audit.Recorder
	now      func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithMedicines connects the prescriptions and the patient's medicine data (#31). Without them those endpoints answer
// nothing.
func WithMedicines(rx domain.Prescriptions, meds domain.Meds) Option {
	return func(s *Service) { s.rx, s.meds = rx, meds }
}

// New builds a Service.
func New(members domain.Members, chart domain.Chart, labs domain.Labs, views domain.Views, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{members: members, chart: chart, labs: labs, views: views, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

func patientCaller(who authctx.Principal) bool { return who.UserID != "" && !who.HasFacility() }

// member resolves the caller's family member.
func (s *Service) member(ctx context.Context, who authctx.Principal, memberID string) (domain.Member, error) {
	if !patientCaller(who) {
		return domain.Member{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(memberID) {
		return domain.Member{}, domain.ErrFamilyMemberNotFound
	}
	return s.members.Member(ctx, who.UserID, memberID)
}

// read writes the audit row of one facility read; callers return the data only if it succeeded.
func (s *Service) read(ctx context.Context, who authctx.Principal, l domain.Link, action, resource, resourceID string) error {
	err := s.audit.Record(ctx, audit.Entry{FacilityID: l.FacilityID, ActorID: who.UserID, ActorRole: "patient", Action: action,
		Resource: resource, ResourceID: resourceID, PatientID: l.PatientID})
	if err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func location(l domain.Link) *time.Location {
	if loc, err := time.LoadLocation(l.Timezone); err == nil && l.Timezone != "" {
		return loc
	}
	return time.FixedZone("WIB", 7*3600)
}

func day(t time.Time, l domain.Link) string { return t.In(location(l)).Format(time.DateOnly) }

// --- paging ---

func encodeOffset(n int) string {
	return base64.RawURLEncoding.EncodeToString([]byte("o" + strconv.Itoa(n)))
}

func decodeOffset(c string) (int, bool) {
	if c == "" {
		return 0, true
	}
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil || len(raw) < 2 || raw[0] != 'o' {
		return 0, false
	}
	n, err := strconv.Atoi(string(raw[1:]))
	return n, err == nil && n >= 0 && n <= domain.FeedCap
}

// paging validates limit and cursor and returns how many rows each facility must supply.
func paging(fields map[string]string, limit, def int, cursor string) (lim, offset int) {
	lim = limit
	if lim == 0 {
		lim = def
	}
	if lim < 1 || lim > domain.MaxLimit {
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxLimit)
	}
	var ok bool
	if offset, ok = decodeOffset(cursor); !ok {
		fields["cursor"] = "invalid"
	}
	return lim, offset
}

func dateField(fields map[string]string, name, v string) {
	if v == "" {
		return
	}
	if _, err := time.Parse(time.DateOnly, v); err != nil || !dateRe.MatchString(v) {
		fields[name] = "must be a date (YYYY-MM-DD)"
	}
}

func invalid(fields map[string]string) error {
	if len(fields) == 0 {
		return nil
	}
	return &domain.ValidationError{Fields: fields}
}

// window returns the page [offset, offset+limit) of a merged list and the cursor of the next page ("" at the end).
func window[T any](all []T, offset, limit int) ([]T, string) {
	if offset >= len(all) {
		return []T{}, ""
	}
	end := min(offset+limit, len(all))
	next := ""
	if end < len(all) {
		next = encodeOffset(end)
	}
	return all[offset:end], next
}

// --- tones ---

var tones = [...]string{"teal", "indigo", "coral", "amber"}

const toneCount uint32 = 4

func toneOf(id string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return tones[h.Sum32()%toneCount]
}

// --- flags ---

// Flag classifies a value against its reference range: below the minimum is low, above the maximum is high, and the
// limits themselves are normal.
func Flag(value, refMin, refMax float64) string {
	switch {
	case value < refMin:
		return "low"
	case value > refMax:
		return "high"
	default:
		return "normal"
	}
}

func abnormalCount(items []domain.LabItem) int {
	n := 0
	for _, it := range items {
		if Flag(it.Value, it.RefMin, it.RefMax) != "normal" {
			n++
		}
	}
	return n
}

// meaning is the plain-language line of a reviewed result, generated from a template.
func meaning(items []domain.LabItem) string {
	switch n := abnormalCount(items); {
	case len(items) == 0:
		return "Dokter sudah meninjau hasil ini."
	case n == 0:
		return "Semua nilai dalam rentang normal. Dokter sudah meninjau hasil ini. Tidak perlu tindakan."
	default:
		return fmt.Sprintf("%d nilai di luar rentang normal. Dokter sudah meninjau hasil ini. Ikuti saran dokter.", n)
	}
}

func sortedBy[T any](rows []T, less func(a, b T) bool) {
	sort.SliceStable(rows, func(i, j int) bool { return less(rows[i], rows[j]) })
}
